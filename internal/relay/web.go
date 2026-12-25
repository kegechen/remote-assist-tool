package relay

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/remote-assist/tool/internal/gui/assets"
	"github.com/remote-assist/tool/internal/relay/blocklist"
)

const (
	// webPeekTimeout 同端口识别 HTTP/JSON 前缀时的读超时。
	webPeekTimeout = 10 * time.Second
	// webHTTPReadHeaderTimeout 独立/同端口 HTTP 服务器的读头超时（防 slowloris）。
	webHTTPReadHeaderTimeout = 15 * time.Second
	// webHTTPIdleTimeout HTTP keep-alive 空闲超时。
	webHTTPIdleTimeout = 30 * time.Second
	// webAssetWriteTimeout 静态页与资产响应写超时（不影响已 Hijack 的 /ws 长连接）。
	webAssetWriteTimeout = 30 * time.Second
	// webMaxAssetBytes 单个外部资产或解压后资产的体积上限（防 OOM / gzip 炸弹）。
	webMaxAssetBytes = 32 << 20
	// webAssetCacheMaxEntries 外部磁盘资产内存缓存条目上限。
	webAssetCacheMaxEntries = 16
)

type cachedDiskAsset struct {
	modTime time.Time
	size    int64
	data    []byte
}

var (
	diskAssetCacheMu sync.RWMutex
	diskAssetCache   = make(map[string]cachedDiskAsset)
)

// WebAddr 返回独立应急 Web/WSS 监听地址（未开启 --web-listen 时为 nil）。
func (s *Server) WebAddr() net.Addr {
	if a, ok := s.webAddr.Load().(net.Addr); ok {
		return a
	}
	return nil
}

// webIndexHTML 在现有 WebUI IndexHTML 的 <head> 顶部注入 web_shim.js，
// 使纯浏览器模式在不改动原前端业务代码的情况下通过 Web Worker + Go WASM 接入 WSS。
var (
	webIndexOnce sync.Once
	webIndexData []byte
)

func buildWebIndexHTML() []byte {
	webIndexOnce.Do(func() {
		raw := assets.IndexHTML
		inject := []byte(`<script src="/assets/web/web_i18n.js"></script>` + "\n" + `<script src="/assets/web/web_shim.js"></script>` + "\n")
		marker := []byte("<head>")
		if idx := bytes.Index(raw, marker); idx >= 0 {
			pos := idx + len(marker)
			out := make([]byte, 0, len(raw)+len(inject)+1)
			out = append(out, raw[:pos]...)
			out = append(out, '\n')
			out = append(out, inject...)
			out = append(out, raw[pos:]...)
			webIndexData = out
			return
		}
		webIndexData = append(inject, raw...)
	})
	return webIndexData
}

// newWebHandler 构造应急 Web 入口的 HTTP 路由：
//   - GET / 或 /web/：返回注入 web_shim.js 后的前端页面；
//   - GET /assets/*：提供内嵌静态资源（xterm/pty/web_shim/web_worker/wasm_exec/remote_help.wasm）
//     并优先允许 config.WebAssetsDir 外部目录覆盖；
//   - GET /ws：RFC 6455 WebSocket 升级后直接接入 serveConn（复用 relay 全部会话/限流/审计逻辑）。
//
// 连接准入（blocklist + admitConn + connWG）均已在外层连接层完成（主端口由 handleConn，
// 独立 --web-listen 由 webAdmitListener），避免在此处重复扣减槽位或与 shutdown 竞态。
func (s *Server) newWebHandler(isTLS bool, onWSEnter func() func()) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		isShare := r.URL.Path == "/share" || r.URL.Path == "/share/"
		isHelp := r.URL.Path == "/" || r.URL.Path == "/web" || r.URL.Path == "/web/"
		if !isHelp && !isShare {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(webAssetWriteTimeout))
		s.writeWebSecurityHeaders(w)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		var html []byte
		if isShare {
			raw, err := fs.ReadFile(assets.StaticFS, "web/share.html")
			if err != nil {
				http.Error(w, "share page unavailable", http.StatusInternalServerError)
				return
			}
			html = raw
		} else {
			html = buildWebIndexHTML()
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(html)))
		if r.Method != http.MethodHead {
			_, _ = w.Write(html)
		}
	})
	mux.HandleFunc("/assets/", s.handleWebAssets)
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		s.handleWebSocket(w, r, isTLS, onWSEnter)
	})
	return mux
}

func (s *Server) writeWebSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}

func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request, isTLS bool, onWSEnter func() func()) {
	if onWSEnter != nil {
		defer onWSEnter()()
	}
	if ac, ok := r.Context().Value(admittedConnCtxKey{}).(*admittedConn); ok && ac != nil {
		ac.retain()
		defer ac.release()
	}
	clientIP := r.RemoteAddr
	host, _, err := net.SplitHostPort(clientIP)
	if err != nil {
		host = clientIP
	}

	wsConn, err := upgradeWebSocket(w, r, s.config.WebAllowedOrigins, isTLS)
	if err != nil {
		log.Printf("WebSocket upgrade failed from %s: %v", clientIP, err)
		return
	}
	s.serveConn(wsConn, clientIP, host)
}

func (s *Server) handleWebAssets(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(webAssetWriteTimeout))
	s.writeWebSecurityHeaders(w)
	name := strings.TrimPrefix(path.Clean("/"+strings.TrimPrefix(r.URL.Path, "/assets/")), "/")
	if !isSafeAssetRelPath(name) || strings.HasSuffix(strings.ToLower(name), ".gz") || name == "web/share.html" {
		http.NotFound(w, r)
		return
	}

	acceptGzip := webAcceptsGzip(r.Header.Values("Accept-Encoding"))
	data, isGzip, ok := s.readWebAsset(name, acceptGzip)
	if !ok {
		http.NotFound(w, r)
		return
	}

	ct := "application/octet-stream"
	switch {
	case strings.HasSuffix(name, ".js"):
		ct = "text/javascript; charset=utf-8"
	case strings.HasSuffix(name, ".css"):
		ct = "text/css; charset=utf-8"
	case strings.HasSuffix(name, ".wasm"):
		ct = "application/wasm"
	case strings.HasSuffix(name, ".txt"), strings.HasPrefix(path.Base(name), "LICENSE"):
		ct = "text/plain; charset=utf-8"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-cache")

	if isGzip {
		w.Header().Add("Vary", "Accept-Encoding")
		if acceptGzip {
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			if r.Method != http.MethodHead {
				_, _ = w.Write(data)
			}
			return
		}
		gr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			http.Error(w, "corrupted asset", http.StatusInternalServerError)
			return
		}
		defer gr.Close()
		plain, err := io.ReadAll(io.LimitReader(gr, webMaxAssetBytes+1))
		if err != nil {
			http.Error(w, "decompress asset failed", http.StatusInternalServerError)
			return
		}
		if len(plain) > webMaxAssetBytes {
			http.Error(w, "asset too large", http.StatusInternalServerError)
			return
		}
		data = plain
	}

	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func isSafeAssetRelPath(name string) bool {
	if name == "" || name == "." || strings.ContainsAny(name, "\\\x00") {
		return false
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "" || strings.HasPrefix(seg, ".") {
			return false
		}
	}
	return true
}

func isAllowedDiskAsset(rel string) bool {
	base := path.Base(rel)
	if strings.HasPrefix(base, "LICENSE") {
		return true
	}
	switch strings.ToLower(path.Ext(base)) {
	case ".wasm", ".js", ".css", ".txt":
		return true
	default:
		return false
	}
}

// readWebAsset 按「外部目录覆盖 → 嵌入式 StaticFS → 二进制同级目录查找 wasm」顺序读取资产。
func (s *Server) readWebAsset(name string, preferGzip bool) (data []byte, isGzip bool, ok bool) {
	// 1. 显式配置的外部目录（同时支持 <dir>/<name> 与 <dir>/<base>，方便直接指向 bin/ 或构建输出目录）
	if dir := strings.TrimSpace(s.config.WebAssetsDir); dir != "" {
		if b, gz, hit := readDiskAsset(dir, name, preferGzip); hit {
			return b, gz, true
		}
		if base := path.Base(name); base != name {
			if b, gz, hit := readDiskAsset(dir, base, preferGzip); hit {
				return b, gz, true
			}
		}
	}

	// 2. 内嵌 StaticFS（xterm / pty / web_shim.js / web_worker.js / 可选内嵌的 wasm 与 wasm_exec.js）
	if preferGzip {
		if b, err := fs.ReadFile(assets.StaticFS, name+".gz"); err == nil {
			return b, true, true
		}
		if b, err := fs.ReadFile(assets.StaticFS, name); err == nil {
			return b, false, true
		}
	} else {
		if b, err := fs.ReadFile(assets.StaticFS, name); err == nil {
			return b, false, true
		}
		if b, err := fs.ReadFile(assets.StaticFS, name+".gz"); err == nil {
			return b, true, true
		}
	}

	// 3. 自动兜底查找可执行文件同目录下的 remote_help.wasm / wasm_exec.js
	base := path.Base(name)
	if base == "remote_help.wasm" || base == "wasm_exec.js" {
		for _, candidateDir := range autoWasmSearchDirs() {
			if b, gz, hit := readDiskAsset(candidateDir, base, preferGzip); hit {
				return b, gz, true
			}
		}
	}
	return nil, false, false
}

func resolveSafeRegularFile(resolvedDir, target string) (string, os.FileInfo, bool) {
	realPath, err := filepath.EvalSymlinks(target)
	if err != nil {
		return "", nil, false
	}
	rel, err := filepath.Rel(resolvedDir, realPath)
	if err != nil || rel == "." || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", nil, false
	}
	fi, err := os.Stat(realPath)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > webMaxAssetBytes {
		return "", nil, false
	}
	return realPath, fi, true
}

func readCachedDiskFile(realPath string, fi os.FileInfo) ([]byte, bool) {
	diskAssetCacheMu.RLock()
	entry, hit := diskAssetCache[realPath]
	diskAssetCacheMu.RUnlock()
	if hit && entry.size == fi.Size() && entry.modTime.Equal(fi.ModTime()) {
		return entry.data, true
	}

	b, err := os.ReadFile(realPath)
	if err != nil || len(b) > webMaxAssetBytes {
		return nil, false
	}

	diskAssetCacheMu.Lock()
	if len(diskAssetCache) >= webAssetCacheMaxEntries {
		clear(diskAssetCache)
	}
	diskAssetCache[realPath] = cachedDiskAsset{
		modTime: fi.ModTime(),
		size:    fi.Size(),
		data:    b,
	}
	diskAssetCacheMu.Unlock()
	return b, true
}

func readDiskAsset(dir, rel string, preferGzip bool) ([]byte, bool, bool) {
	cleanSlash := strings.TrimPrefix(path.Clean("/"+rel), "/")
	if !isSafeAssetRelPath(cleanSlash) || !isAllowedDiskAsset(cleanSlash) {
		return nil, false, false
	}
	resolvedDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, false, false
	}
	absDir, err := filepath.Abs(resolvedDir)
	if err != nil {
		return nil, false, false
	}
	full := filepath.Join(absDir, filepath.FromSlash(cleanSlash))

	plainPath, plainInfo, hasPlain := resolveSafeRegularFile(absDir, full)
	gzPath, gzInfo, hasGz := resolveSafeRegularFile(absDir, full+".gz")

	if preferGzip && hasGz && (!hasPlain || !plainInfo.ModTime().After(gzInfo.ModTime())) {
		if b, ok := readCachedDiskFile(gzPath, gzInfo); ok {
			return b, true, true
		}
	}
	if hasPlain {
		if b, ok := readCachedDiskFile(plainPath, plainInfo); ok {
			return b, false, true
		}
	}
	if hasGz {
		if b, ok := readCachedDiskFile(gzPath, gzInfo); ok {
			return b, true, true
		}
	}
	return nil, false, false
}

func autoWasmSearchDirs() []string {
	var dirs []string
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		dirs = append(dirs, exeDir, filepath.Join(exeDir, "web"), filepath.Join(exeDir, "bin"))
	}
	return dirs
}

func webAcceptsGzip(headers []string) bool {
	for _, h := range headers {
		for _, part := range strings.Split(h, ",") {
			segs := strings.Split(strings.TrimSpace(part), ";")
			if len(segs) == 0 || !strings.EqualFold(strings.TrimSpace(segs[0]), "gzip") {
				continue
			}
			allowed := true
			for _, p := range segs[1:] {
				kv := strings.SplitN(strings.TrimSpace(p), "=", 2)
				if len(kv) == 2 && strings.EqualFold(strings.TrimSpace(kv[0]), "q") {
					if q, err := strconv.ParseFloat(strings.TrimSpace(kv[1]), 64); err == nil && q <= 0 {
						allowed = false
					}
				}
			}
			if allowed {
				return true
			}
		}
	}
	return false
}

// isHTTPPrefix 检查连接首 4 字节是否是标准 HTTP 请求方法前缀（用于主端口同口复用分流）。
func isHTTPPrefix(b []byte) bool {
	if len(b) < 4 {
		return false
	}
	return bytes.Equal(b[:4], []byte("GET ")) ||
		bytes.Equal(b[:4], []byte("HEAD")) ||
		bytes.Equal(b[:4], []byte("POST")) ||
		bytes.Equal(b[:4], []byte("OPTI"))
}

// prefixedConn 把已 Peek 的缓冲字节无损归还给后续读写者。
type prefixedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *prefixedConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

func (c *prefixedConn) NetConn() net.Conn {
	return c.Conn
}

// singleConnListener 将单条已接受连接喂给标准 http.Server 处理。
type singleConnListener struct {
	addr     net.Addr
	ch       chan net.Conn
	once     sync.Once
	accepted atomic.Bool
}

func newSingleConnListener(conn net.Conn) *singleConnListener {
	l := &singleConnListener{
		addr: conn.LocalAddr(),
		ch:   make(chan net.Conn, 1),
	}
	l.ch <- conn
	return l
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	c, ok := <-l.ch
	if !ok {
		return nil, net.ErrClosed
	}
	l.accepted.Store(true)
	l.once.Do(func() { close(l.ch) })
	return c, nil
}

func (l *singleConnListener) Close() error {
	l.once.Do(func() { close(l.ch) })
	return nil
}

func (l *singleConnListener) Addr() net.Addr { return l.addr }

type admittedConnCtxKey struct{}

// admittedConn 以引用计数追踪独立 --web-listen 连接的协程生命周期：
//   - Accept 时计数为 1（归属 http.Server 的 c.serve 协程）；
//   - /ws 入口 retain (+1) 并 defer release (-1)；
//   - http.Server ConnState 进入 StateClosed/StateHijacked 时 release (-1)；
//   - 仅当所有协程（含 serveConn 完整退出）归零时才释放槽位与 connWG.Done()，
//     避免 closeAllClients() 关闭 socket 后过早放行 shutdown 排空。
type admittedConn struct {
	net.Conn
	active    atomic.Int32
	once      sync.Once
	onRelease func()
}

func (c *admittedConn) retain() {
	c.active.Add(1)
}

func (c *admittedConn) release() {
	if c.active.Add(-1) == 0 {
		c.once.Do(c.onRelease)
	}
}

func (c *admittedConn) NetConn() net.Conn {
	return c.Conn
}

func unwrapAdmittedConn(conn net.Conn) *admittedConn {
	for cur := conn; cur != nil; {
		if ac, ok := cur.(*admittedConn); ok {
			return ac
		}
		unwrapper, ok := cur.(interface{ NetConn() net.Conn })
		if !ok {
			return nil
		}
		next := unwrapper.NetConn()
		if next == cur {
			return nil
		}
		cur = next
	}
	return nil
}

// webAdmitListener 为独立的 --web-listen 端口在 TCP Accept 层统一执行 blocklist、
// 全局/单 IP 连接槽位与 connWG 计数，既防止静态资产绕过限流，也保证 shutdown 前
// 停止 Accept 后不再产生新的 connWG.Add。
type webAdmitListener struct {
	net.Listener
	srv *Server
}

func (l *webAdmitListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		clientIP := conn.RemoteAddr().String()
		host, _, splitErr := net.SplitHostPort(clientIP)
		if splitErr != nil {
			host = clientIP
		}
		if l.srv.blocklist != nil && !l.srv.blocklist.CheckAccept(host) {
			_ = conn.Close()
			continue
		}
		admittedHost, ok := l.srv.admitConn(clientIP)
		if !ok {
			_ = conn.Close()
			continue
		}
		l.srv.connWG.Add(1)
		ac := &admittedConn{
			Conn: conn,
			onRelease: func() {
				l.srv.releaseConnSlot(admittedHost)
				l.srv.connWG.Done()
			},
		}
		ac.active.Store(1)
		return ac, nil
	}
}

// handleConnWithWeb 启用 --web 同端口复用时的连接分流：
// TLS 握手完成后 Peek 前 4 字节：HTTP 请求进应急 Web/WSS 路由，其余原样进入 serveConn。
func (s *Server) handleConnWithWeb(conn net.Conn, clientIP, host string) {
	_, isTLS := conn.(*tls.Conn)
	if tlsConn, ok := conn.(*tls.Conn); ok {
		_ = tlsConn.SetDeadline(time.Now().Add(tlsHandshakeTimeout))
		if err := tlsConn.Handshake(); err != nil {
			kind, detail := classifyHandshakeErr(err)
			s.flagViolationIP(host, kind, detail)
			s.logSampled("TLS handshake failed from %s: %s/%s", clientIP, kind, detail)
			conn.Close()
			return
		}
		_ = tlsConn.SetDeadline(time.Time{})
	}

	br := bufio.NewReaderSize(conn, 4096)
	_ = conn.SetReadDeadline(time.Now().Add(webPeekTimeout))
	prefix, err := br.Peek(4)
	_ = conn.SetReadDeadline(time.Time{})
	if err != nil {
		if !errors.Is(err, io.EOF) {
			s.flagViolationIP(host, blocklist.KindProtoDecode, "peek_timeout")
		}
		conn.Close()
		return
	}

	pConn := &prefixedConn{Conn: conn, r: br}
	if isHTTPPrefix(prefix) {
		var wsWG sync.WaitGroup
		connDone := make(chan struct{})
		var doneOnce sync.Once
		markDone := func() { doneOnce.Do(func() { close(connDone) }) }

		onWSEnter := func() func() {
			wsWG.Add(1)
			return wsWG.Done
		}
		srv := &http.Server{
			Handler:           s.newWebHandler(isTLS, onWSEnter),
			ReadHeaderTimeout: webHTTPReadHeaderTimeout,
			IdleTimeout:       webHTTPIdleTimeout,
			ConnState: func(_ net.Conn, st http.ConnState) {
				if st == http.StateClosed || st == http.StateHijacked {
					markDone()
				}
			},
		}
		ln := newSingleConnListener(pConn)
		_ = srv.Serve(ln)
		if ln.accepted.Load() {
			// 等待连接进入 Closed 或 Hijacked（保证不会再有新的 onWSEnter），再等 /ws 结束。
			select {
			case <-connDone:
			case <-s.stopCh:
				_ = srv.Close()
				<-connDone
			}
		}
		wsWG.Wait()
		_ = pConn.Close()
		return
	}
	s.serveConn(pConn, clientIP, host)
}

// startWebListener 启动独立的 --web-listen 应急 Web/WSS 服务（不阻塞）。
func (s *Server) startWebListener(_ context.Context, tlsConfig *tls.Config) (func(), error) {
	rawLn, err := net.Listen("tcp", s.config.WebListenAddr)
	if err != nil {
		return nil, err
	}
	var ln net.Listener = &webAdmitListener{Listener: rawLn, srv: s}
	isTLS := !s.config.WebPlain && tlsConfig != nil
	if isTLS {
		ln = tls.NewListener(ln, tlsConfig)
	}
	s.webAddr.Store(rawLn.Addr())
	scheme := "http"
	if isTLS {
		scheme = "https"
	}
	log.Printf("Emergency Web/WSS listening on %s (%s)", rawLn.Addr(), scheme)

	srv := &http.Server{
		Handler:           s.newWebHandler(isTLS, nil),
		ReadHeaderTimeout: webHTTPReadHeaderTimeout,
		IdleTimeout:       webHTTPIdleTimeout,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			if ac := unwrapAdmittedConn(c); ac != nil {
				return context.WithValue(ctx, admittedConnCtxKey{}, ac)
			}
			return ctx
		},
		ConnState: func(c net.Conn, st http.ConnState) {
			if st == http.StateClosed || st == http.StateHijacked {
				if ac := unwrapAdmittedConn(c); ac != nil {
					ac.release()
				}
			}
		},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			log.Printf("Emergency Web/WSS server error: %v", err)
		}
	}()
	return func() {
		_ = srv.Close()
		<-done
	}, nil
}
