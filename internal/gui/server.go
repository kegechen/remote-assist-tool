package gui

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/remote-assist/tool/internal/gui/assets"
	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/version"
)

// connectTotalTimeout 一次连接（含最多一次降级重试）的总时限。
var connectTotalTimeout = 45 * time.Second // 变量仅为便于测试缩短

// Server 是 GUI 的后端：托管前端静态页 + 通过 JSON 把请求转发给 MCP 子进程。
type Server struct {
	binPath       string
	defaultServer string
	cliVersion    string // 本地 help cli 版本（优先读 buildinfo，启动时可由 SetCLIVersion 补充）
	token         string // 启动时随机生成，见 guard

	mu        sync.Mutex
	client    *MCPClient
	connected bool
	// connGen 每次用户主动改变连接意图（connect/disconnect）时自增。守护线程发起自动
	// 重连时捕获它，安装前若发现已变，说明用户在退避/连接期间自己接管了连接，这次过期
	// 重连必须放弃、绝不覆盖用户当前的 client。
	connGen    uint64
	serverArgs []string

	// 守护：缓存最近一次成功的连接参数，子进程意外退出时自动重连
	lastCode          string
	lastServer        string
	lastNoAuth        bool
	lastIgnoreDefault bool
	connectCancel     context.CancelFunc // 正在建立中的 /api/connect，被新连接/取消顶替时调用
	dropClient        *MCPClient         // 与 dropWhy 配对：哪条 client 是因何被 watchPeer 主动关闭的
	dropWhy           dropInfo
	reconnectFail     dropInfo // 最近一次重连失败的可归类原因
	reconnectFailOK   bool
	lastMinProto      string // 经降级/用户确认以 v1 连上时为 "1"；自动重连必须沿用，否则断线重连会退回默认值被拒
	protoVersion      string
	datagram          bool // 桌面流数据报是否协商成功（来自 connect 元数据）
	desktopReadOnly   bool // 对端明确通告不支持远程操控（无 "input" 能力）
	peerVersion       string
	helpVersion       string
	peerHost          string
	effectiveSrv      string
	sessionID         string
	p2p               bool
	p2pPath           string // direct / udp_relay，见 proto.P2PPath*
	connectedAt       time.Time
	guardStarted      bool
	upgradeMu         sync.Mutex
	upgrading         atomic.Bool
	previewCache      string
	previewMu         sync.Mutex
	previewLoads      map[string]*previewLoad

	// 远程桌面低延迟输入管线（严格保序 + 最多 6 路在途）
	inputMu       sync.Mutex
	inputSem      chan struct{}
	inputErrMu    sync.Mutex
	inputNotice   string    // 迟到失败的提示，只提示不判失败，取走即清
	inputNoticeAt time.Time // 提示产生的时刻，超过 TTL 丢弃
	inputClient   any       // 测试注入用的 DispatchTool 实现；生产恒为 nil

	// SSE 广播与日志中心（控制事件与高频日志分离队列，防止日志刷屏挤丢连接状态/升级事件）
	sseMu      sync.Mutex
	sseSubs    map[chan string]struct{}
	sseLogSubs map[chan string]struct{}
	logs       *logHub

	// 升级上传进度跟踪（解析 CLI stderr 的 [upload] 进度行推送给前端进度条）
	uploadTrackMu   sync.Mutex
	uploadTrackPath string
	uploadTrackName string
	uploadTrackSize int64

	// 一键升级配置（默认走官方 GitHub Releases，测试可覆盖）
	upgradeReleaseBase string
	upgradeCacheDir    string
	upgradeHTTPClient  *http.Client
}

type previewLoad struct {
	done chan struct{}
	err  error
}

// NewServer 创建一个 GUI 后端。binPath 为 remote 可执行文件路径；传空串时自动使用进程内嵌的
// Go HelpMCPBootstrap（无需外部 cli 二进制）。defaultServer 是 GUI 进程的 REMOTE_RELAY_SERVER，
// 只有空白时当作没设（同 CLI，spec 6.1）。
func NewServer(binPath, defaultServer string) *Server {
	binPath = strings.TrimSpace(binPath)
	cliVer := localCandidateVersion(binPath)
	if binPath == "" {
		cliVer = version.Info()
	}
	s := &Server{
		binPath:       binPath,
		defaultServer: strings.TrimSpace(defaultServer),
		cliVersion:    cliVer,
		token:         randomToken(),
		inputSem:      make(chan struct{}, 6),
		sseSubs:       make(map[chan string]struct{}),
		sseLogSubs:    make(map[chan string]struct{}),
		previewCache:  defaultPreviewCacheDir(),
		previewLoads:  make(map[string]*previewLoad),
	}
	s.logs = newLogHub(s.broadcastLog)
	return s
}

// CLIVersion 返回已知的本地 help CLI 版本号。
func (s *Server) CLIVersion() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.helpVersion != "" {
		return s.helpVersion
	}
	return s.cliVersion
}

// SetCLIVersion 由调用方（cmd/gui）设置本地 help CLI 的版本号（当 buildinfo 读不到时作为兜底）。
func (s *Server) SetCLIVersion(v string) {
	s.mu.Lock()
	s.cliVersion = strings.TrimSpace(v)
	s.mu.Unlock()
}

// Token 返回本次进程的访问令牌。调用方（cmd/gui）要把它拼进首页 URL 交给浏览器。
func (s *Server) Token() string { return s.token }

// randomToken 生成 32 字符十六进制令牌。取不到随机数就直接 panic：宁可起不来，
// 也不能悄悄退化成一个可预测（甚至空）的令牌——那等于没有鉴权。
func randomToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic("gui: 无法生成访问令牌: " + err.Error())
	}
	return hex.EncodeToString(b)
}

// Routes 注册所有 HTTP 路由，返回已套上 guard 的 handler。
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/api/connect", s.handleConnect)
	mux.HandleFunc("/api/call", s.handleCall)
	mux.HandleFunc("/api/exec/stream", s.handleExecStream)
	mux.HandleFunc("/api/desktop/stream", s.handleDesktopStream)
	mux.HandleFunc("/api/desktop/input", s.handleDesktopInput)
	mux.HandleFunc("/api/pty/open", s.handlePTYOpen)
	mux.HandleFunc("/api/pty/write", s.handlePTYWrite)
	mux.HandleFunc("/api/pty/resize", s.handlePTYResize)
	mux.HandleFunc("/api/pty/close", s.handlePTYClose)
	mux.HandleFunc("/assets/", s.handleAssets)
	mux.HandleFunc("/api/disconnect", s.handleDisconnect)
	mux.HandleFunc("/api/events", s.handleEvents)
	mux.HandleFunc("/api/download", s.handleDownload)
	mux.HandleFunc("/api/preview", s.handlePreview)
	mux.HandleFunc("/api/status", s.handleStatus)
	mux.HandleFunc("/api/logs", s.handleLogs)
	mux.HandleFunc("/api/upgrade", s.handleUpgrade)
	mux.HandleFunc("/api/upgrade/auto", s.handleUpgradeAuto)
	return s.guard(mux)
}

// guard 是所有请求的第一道关卡。
//
// 为什么必须有：这个 GUI 能在**远端机器上执行任意命令**，而「只监听 127.0.0.1」在浏览器
// 场景下**根本不是防护**：
//  1. 用户浏览的任意网页都能往 127.0.0.1 发跨站 POST。Content-Type: text/plain 属于 CORS
//     安全列表类型、不触发预检，浏览器会真投递；后端一解析就执行了。攻击者读不到响应，
//     但「远端已经执行了命令」这个副作用无法挽回。
//  2. DNS rebinding：攻击者把自己的域名重绑到 127.0.0.1，此后即为同源，连响应都能读走。
//
// 三道关：
//   - token：随机生成，只出现在启动时打印的 URL 里。跨站攻击者无从得知，因此发不出
//     合法请求。API 优先认自定义头 X-Auth-Token——**自定义头必然触发 CORS 预检**，
//     跨站请求会先死在预检上（我们不回 CORS 头）。
//   - Host 白名单：只认 loopback，挡 DNS rebinding（重绑过来的请求 Host 是攻击者域名）。
//   - Origin 白名单：带了 Origin 且不是本机来源，直接拒。
//
// 首页(/)不校验 token：token 要靠首页 URL 的 query 交给前端，前端拿到后才能带着它调 API。
// 首页 HTML 本身不含任何机密，被人拿到也无所谓。
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if !loopbackHost(r.Host) {
			http.Error(w, "forbidden: 只接受本机访问（防 DNS rebinding）。远程访问请用 ssh -L 端口转发。", http.StatusForbidden)
			return
		}
		if o := r.Header.Get("Origin"); o != "" && !loopbackOrigin(o) {
			http.Error(w, "forbidden: bad origin", http.StatusForbidden)
			return
		}
		if r.URL.Path != "/" && !isPublicAsset(r) && !s.tokenOK(r) {
			http.Error(w, "forbidden: 缺少或错误的访问令牌（请用启动时打印的带 token 的地址打开）", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// allowsQueryToken 仅对浏览器无法附带自定义请求头的只读端点（EventSource 与 <a>/<img>）放行
// ?token= 查询参数；所有写/执行 API 一律强制要求 X-Auth-Token 自定义头。
func allowsQueryToken(path string) bool {
	switch path {
	case "/api/events", "/api/download", "/api/preview":
		return true
	}
	return false
}

// tokenOK 校验令牌。优先自定义头；仅对允许 query 的只读端点退而求其次认 query 参数。
func (s *Server) tokenOK(r *http.Request) bool {
	got := r.Header.Get("X-Auth-Token")
	if got == "" && allowsQueryToken(r.URL.Path) {
		got = r.URL.Query().Get("token")
	}
	// 定长比较，避免按字节提前返回泄漏令牌前缀
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) == 1
}

// loopbackHost 判断 Host 头是否指向本机。只看主机名、不管端口（端口由监听方决定）。
func loopbackHost(host string) bool {
	h, _, err := net.SplitHostPort(host)
	if err != nil {
		h = host // 没带端口
	}
	return isLoopbackName(h)
}

func loopbackOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	return isLoopbackName(u.Hostname())
}

func isLoopbackName(h string) bool {
	h = strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// baseName 取路径最后一段。远端可能是 Windows 也可能是 Linux，而 filepath.Base 只认
// 本机的分隔符，所以这里两种都认。
func baseName(p string) string {
	if i := strings.LastIndexAny(p, `/\`); i >= 0 {
		return p[i+1:]
	}
	return p
}

func defaultPreviewCacheDir() string {
	base, err := os.UserCacheDir()
	if err != nil || base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "remote-assist-tool", "image-previews-v1")
}

var md5TextRE = regexp.MustCompile(`(?i)^[0-9a-f]{32}$`)
var md5InTextRE = regexp.MustCompile(`(?i)[0-9a-f]{32}`)

func normalizeMD5(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if md5TextRE.MatchString(value) {
		return value
	}
	return ""
}

func parseMD5Output(stdout string) string {
	for _, line := range strings.Split(strings.ReplaceAll(stdout, " ", ""), "\n") {
		if digest := normalizeMD5(strings.TrimSpace(line)); digest != "" {
			return digest
		}
		if digest := md5InTextRE.FindString(line); digest != "" {
			return strings.ToLower(digest)
		}
	}
	fields := strings.Fields(stdout)
	if len(fields) > 0 {
		return normalizeMD5(fields[0])
	}
	return ""
}

func remoteFileMD5(ctx context.Context, client *MCPClient, remotePath string) (string, error) {
	var result struct {
		MD5 string `json:"md5"`
	}
	toolErr := callRemoteJSON(ctx, client, "file_md5", map[string]any{"path": remotePath}, &result)
	if digest := normalizeMD5(result.MD5); toolErr == nil && digest != "" {
		return digest, nil
	}
	var lastErr = toolErr
	encodedPath := base64.StdEncoding.EncodeToString([]byte(remotePath))
	powerShellHash := fmt.Sprintf("$p=[Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('%s'));(Get-FileHash -LiteralPath $p -Algorithm MD5).Hash", encodedPath)
	commands := [][]string{
		{"md5sum", "--", remotePath},
		{"powershell.exe", "-NoProfile", "-NonInteractive", "-Command", powerShellHash},
		{"md5", "-q", remotePath},
		{"certutil.exe", "-hashfile", remotePath, "MD5"},
	}
	for _, argv := range commands {
		var execResult remoteExecResult
		err := callRemoteJSON(ctx, client, "exec", map[string]any{
			"argv": argv, "timeout_ms": 5 * 60 * 1000, "max_output_bytes": 65536,
		}, &execResult)
		if err == nil && execResult.ExitCode == 0 {
			if digest := parseMD5Output(execResult.Stdout); digest != "" {
				return digest, nil
			}
			err = errors.New("MD5 command returned no digest")
		}
		if err == nil {
			err = errors.New(strings.TrimSpace(execResult.Error + " " + execResult.Stderr))
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("remote MD5 is unavailable")
	}
	return "", lastErr
}

func fileMD5(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	hash := md5.New()
	if _, err := io.Copy(hash, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func cachePreviewDownload(cacheDir, digest string, download func(string) error) (string, error) {
	if err := os.MkdirAll(cacheDir, 0700); err != nil {
		return "", err
	}
	finalPath := filepath.Join(cacheDir, digest)
	if stat, err := os.Stat(finalPath); err == nil && stat.Mode().IsRegular() {
		return finalPath, nil
	}
	tmp, err := os.CreateTemp(cacheDir, ".preview-*.part")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return "", err
	}
	defer os.Remove(tmpPath)
	if err := download(tmpPath); err != nil {
		return "", fmt.Errorf("download preview: %w", err)
	}
	localDigest, err := fileMD5(tmpPath)
	if err != nil {
		return "", err
	}
	if localDigest != digest {
		return "", fmt.Errorf("preview MD5 mismatch: remote %s, downloaded %s", digest, localDigest)
	}
	_ = os.Chmod(tmpPath, 0600)
	if err := os.Rename(tmpPath, finalPath); err != nil {
		if stat, statErr := os.Stat(finalPath); statErr == nil && stat.Mode().IsRegular() {
			return finalPath, nil
		}
		return "", fmt.Errorf("commit preview cache: %w", err)
	}
	return finalPath, nil
}

func downloadAndCachePreview(ctx context.Context, client *MCPClient, cacheDir, remotePath, digest string) (string, error) {
	return cachePreviewDownload(cacheDir, digest, func(tmpPath string) error {
		_, err := client.CallTool(ctx, "download_file", map[string]any{"remote_path": remotePath, "local_path": tmpPath})
		return err
	})
}

func (s *Server) cachedPreview(ctx context.Context, client *MCPClient, remotePath, digest string) (string, bool, error) {
	cachePath := filepath.Join(s.previewCache, digest)
	if stat, err := os.Stat(cachePath); err == nil && stat.Mode().IsRegular() {
		return cachePath, true, nil
	}
	s.previewMu.Lock()
	if load := s.previewLoads[digest]; load != nil {
		s.previewMu.Unlock()
		select {
		case <-ctx.Done():
			return "", false, ctx.Err()
		case <-load.done:
			if load.err != nil {
				return "", false, load.err
			}
			return cachePath, true, nil
		}
	}
	load := &previewLoad{done: make(chan struct{})}
	s.previewLoads[digest] = load
	s.previewMu.Unlock()

	path, err := downloadAndCachePreview(ctx, client, s.previewCache, remotePath, digest)
	s.previewMu.Lock()
	load.err = err
	close(load.done)
	delete(s.previewLoads, digest)
	s.previewMu.Unlock()
	return path, false, err
}

// stageRemoteFile 通过裸 bridge 把远端文件分块拉到本地临时文件。下载和图片预览共用
// 这条路径，二进制、大文件以及传输重试/续传的行为保持一致。
func (s *Server) stageRemoteFile(w http.ResponseWriter, r *http.Request, remotePath string) (string, bool) {
	if s.rejectWhileUpgrading(w) {
		return "", false
	}
	s.mu.Lock()
	client := s.client
	connected := s.connected
	s.mu.Unlock()
	if !connected || client == nil {
		http.Error(w, "not connected", http.StatusBadRequest)
		return "", false
	}

	tmp, err := os.CreateTemp("", "ra-download-*")
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return "", false
	}
	tmpPath := tmp.Name()
	tmp.Close()

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
	defer cancel()
	if _, err := client.CallTool(ctx, "download_file", map[string]any{
		"remote_path": remotePath,
		"local_path":  tmpPath,
	}); err != nil {
		os.Remove(tmpPath)
		http.Error(w, "download failed: "+err.Error(), http.StatusBadGateway)
		return "", false
	}
	return tmpPath, true
}

// handleDownload 把远端文件作为附件下载给浏览器。
func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request) {
	remotePath := r.URL.Query().Get("path")
	if remotePath == "" {
		http.Error(w, "path required", http.StatusBadRequest)
		return
	}
	tmpPath, ok := s.stageRemoteFile(w, r, remotePath)
	if !ok {
		return
	}
	defer os.Remove(tmpPath)

	f, err := os.Open(tmpPath)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer f.Close()

	name := baseName(remotePath)
	w.Header().Set("Content-Type", "application/octet-stream")
	// filename* 用 RFC 5987 编码，中文名不会乱码
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(name))
	if st, err := f.Stat(); err == nil {
		w.Header().Set("Content-Length", strconv.FormatInt(st.Size(), 10))
	}
	io.Copy(w, f)
}

// previewImageContentType 只放行浏览器普遍支持的光栅图片。尤其不能把 SVG 当作同源内容
// 返回：SVG 可以包含脚本，若直接挂在本地 GUI 的 origin 下会扩大攻击面。
func previewImageContentType(header []byte) (string, bool) {
	contentType := http.DetectContentType(header)
	switch contentType {
	case "image/png", "image/jpeg", "image/gif", "image/webp", "image/bmp":
		return contentType, true
	default:
		return "", false
	}
}

// handlePreview 校验文件的实际内容类型后以内联图片返回。扩展名只供前端决定是否发起
// 预览，后端不信任扩展名，避免把改名后的 HTML/SVG 作为同源可执行内容送给浏览器。
func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request) {
	remotePath := r.URL.Query().Get("path")
	if remotePath == "" {
		http.Error(w, "path required", http.StatusBadRequest)
		return
	}
	if s.rejectWhileUpgrading(w) {
		return
	}
	s.mu.Lock()
	client := s.client
	connected := s.connected
	s.mu.Unlock()
	if !connected || client == nil {
		http.Error(w, "not connected", http.StatusBadRequest)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
	defer cancel()
	digest, hashErr := remoteFileMD5(ctx, client, remotePath)
	cacheStatus := "bypass"
	previewPath := ""
	removeAfter := false
	if hashErr == nil {
		etag := `"` + digest + `"`
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", "private, no-cache")
		if r.URL.Query().Get("download") == "" && r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		var cacheHit bool
		var err error
		previewPath, cacheHit, err = s.cachedPreview(ctx, client, remotePath, digest)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		if cacheHit {
			cacheStatus = "hit"
		} else {
			cacheStatus = "miss"
		}
	} else {
		var ok bool
		previewPath, ok = s.stageRemoteFile(w, r, remotePath)
		if !ok {
			return
		}
		removeAfter = true
		w.Header().Set("Cache-Control", "no-store")
	}
	if removeAfter {
		defer os.Remove(previewPath)
	}

	f, err := os.Open(previewPath)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	defer f.Close()

	header := make([]byte, 512)
	n, err := f.Read(header)
	if err != nil && err != io.EOF {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	contentType, ok := previewImageContentType(header[:n])
	if !ok {
		http.Error(w, "unsupported image format", http.StatusUnsupportedMediaType)
		return
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	name := baseName(remotePath)
	w.Header().Set("Content-Type", contentType)
	disposition := "inline"
	if r.URL.Query().Get("download") != "" {
		disposition = "attachment"
	}
	w.Header().Set("Content-Disposition", disposition+"; filename*=UTF-8''"+url.PathEscape(name))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Preview-Cache", cacheStatus)
	http.ServeContent(w, r, name, time.Time{}, f)
}

// handleStatus 返回当前连接的稳定元数据，并通过一次小型远端调用测量当前通道 RTT。
// 延迟探针优先用 stat（轻量），回退 process_list（旧 share 也有），因此连接 0.0.5 时仍能显示延迟。
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	client := s.client
	connected := s.connected
	cliVer := s.helpVersion
	if cliVer == "" {
		cliVer = s.cliVersion
	}
	result := map[string]any{
		"ok": connected, "connected": connected, "server": s.effectiveSrv, "default_server": s.defaultServer, "session_id": s.sessionID,
		"peer_host": s.peerHost, "peer_version": s.peerVersion, "help_version": s.helpVersion, "cli_version": cliVer,
		"webui_version": version.Info(), "p2p": s.p2p,
		"p2p_path":         s.p2pPath,
		"proto_version":    s.protoVersion,
		"datagram":         s.datagram,
		"desktop_readonly": s.desktopReadOnly,
	}
	if !s.connectedAt.IsZero() {
		result["connected_seconds"] = int64(time.Since(s.connectedAt).Seconds())
	}
	s.mu.Unlock()
	if !connected || client == nil || r.URL.Query().Get("probe") == "0" {
		writeJSON(w, http.StatusOK, result)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	started := time.Now()
	// 延迟探针用 stat：枚举进程在部分 Windows 机器上要 9~30 秒（安全软件拖慢），会把连接后的第一帧一起拖慢。
	// stat 是最基础的文件工具，各版本 share 都有；万一不可用再回退 process_list（旧 share 兼容）。
	_, err := client.CallTool(ctx, "stat", map[string]any{"path": "."})
	// share 带 --root 且工作目录不在 root 内时（如 Windows 服务 CWD），stat "." 会返回
	// path_outside_root。探针本身已经往返成功，不能据此回退 process_list（控制台会留下
	// 误导性的失败记录，延迟还会多算一次往返），按成功处理。
	if err != nil && ctx.Err() == nil && strings.Contains(err.Error(), "path_outside_root") {
		err = nil
	}
	if err != nil && ctx.Err() == nil {
		_, err = client.CallTool(ctx, "process_list", map[string]any{"max_count": 1})
	}
	if err == nil {
		latency := time.Since(started).Milliseconds()
		if latency < 1 {
			latency = 1
		}
		result["latency_ms"] = latency
	} else {
		result["latency_error"] = err.Error()
	}
	writeJSON(w, http.StatusOK, result)
}

// normalizeSSEEvent 保证 SSE 事件带 data 行。按规范，没有 data 的事件浏览器不会派发，
// 此前 connected/disconnected/reconnecting/lost 等只写 event 行，页面一直收不到。
// 不带冒号的行（如 "retry 1/3"）会被当作未知字段忽略，这里一并转成 data 行。
func normalizeSSEEvent(msg string) string {
	var event string
	var data []string
	for _, line := range strings.Split(strings.TrimRight(msg, "\n"), "\n") {
		switch {
		case strings.HasPrefix(line, "event:"):
			event = line
		case strings.HasPrefix(line, "data:"):
			data = append(data, line)
		case line != "":
			data = append(data, "data: "+line)
		}
	}
	if len(data) == 0 {
		data = []string{"data: "}
	}
	return event + "\n" + strings.Join(data, "\n") + "\n"
}

func (s *Server) broadcast(msg string) {
	msg = normalizeSSEEvent(msg)
	s.sseMu.Lock()
	defer s.sseMu.Unlock()
	for ch := range s.sseSubs {
		select {
		case ch <- msg:
		default:
		}
	}
}

func (s *Server) broadcastLogEvent(msg string) {
	msg = normalizeSSEEvent(msg)
	s.sseMu.Lock()
	defer s.sseMu.Unlock()
	for ch := range s.sseLogSubs {
		select {
		case ch <- msg:
		default:
		}
	}
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(assets.IndexHTML)
}

// handleConnect 建立到远端 share 的 MCP 隧道。
func (s *Server) handleConnect(w http.ResponseWriter, r *http.Request) {
	if s.rejectWhileUpgrading(w) {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req connectRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	// 允许在协助码框里直接粘贴「协助码@中转地址」，省去单独填 Relay。
	req.Code, req.Server = splitCodeServer(req.Code, req.Server)

	// 关掉旧的子进程（如果有的话），再起新的。同时自增 connGen：用户发起了新的连接意图，
	// 任何正在退避/连接中的过期自动重连都应就此作废，不得回头覆盖这次连接。
	// 同理上一次尚在建立中的 /api/connect 也要取消（重复点击不并发）。
	ctx, cancel := context.WithTimeout(r.Context(), connectTotalTimeout)
	defer cancel()
	s.mu.Lock()
	if s.upgrading.Load() {
		s.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "正在升级远端 share，请稍候完成"})
		return
	}
	if s.client != nil {
		s.client.Close()
		s.client = nil
		s.connected = false
	}
	if s.connectCancel != nil {
		s.connectCancel()
	}
	s.connGen++
	gen := s.connGen
	s.connectCancel = cancel
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		// 只清自己登记的那一份，不碰后来者的
		if s.connGen == gen {
			s.connectCancel = nil
		}
		s.mu.Unlock()
	}()

	effDefault := s.defaultServer
	if req.IgnoreDefaultServer {
		effDefault = ""
	}
	// bootstrap 模式：子进程进入等待 connect 工具的状态，不预先传 --code / --no-auth，
	// 否则会走 NewHelpModeMCP（无 connect 工具）。server/code/no_auth 全部通过 connect
	// 工具传入，支持动态连接与重连。
	mc, err := NewMCPClientWithStderr(s.binPath, helpSpawnArgs(req.Server, effDefault), helpSpawnEnvWith(req.IgnoreDefaultServer), s.handleCLILogLine)
	if err != nil {
		s.AppendLog("webui", "启动 CLI 子进程失败: "+err.Error())
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	// 取消/被新连接顶替：必须杀掉子进程，否则它还在后台把连接建起来，成为没人管的「幽灵连接」。
	// 注意区分：用户取消 / 被新连接顶替才算“已取消”；自己的总时限到点（DeadlineExceeded）是超时，
	// 要走失败分类给出“连接超时”，不能误报成取消。
	superseded := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return errors.Is(ctx.Err(), context.Canceled) || s.connGen != gen
	}
	if err := mc.Initialize(ctx); err != nil {
		mc.Close()
		// 总时限在初始化阶段就到点（负载很高/子进程迟迟不应答）：同样按超时/取消归类，不留无 code 的 500
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "initialize failed: " + err.Error(), "code": reasonTimeout, "reason": "连接超时"})
		case errors.Is(ctx.Err(), context.Canceled):
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "已取消", "code": reasonCanceled, "reason": "已取消"})
		default:
			writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "initialize failed: " + err.Error()})
		}
		return
	}

	// connect 工具建立隧道；对端是旧版时按策略自动降级重试一次
	policy := fallbackPolicy{
		MinProto:    req.MinProto,
		AllowLegacy: req.AllowLegacy,
		LAN:         isLANRelay(req.Server, effDefault),
	}
	call := func(c context.Context, minProto string) (json.RawMessage, error) {
		return mc.CallTool(c, "connect", connectToolArgs(req.Code, req.Server, req.NoAuth, minProto))
	}
	out, err := connectWithFallback(ctx, call, policy, func() { s.broadcast("event: connect-fallback\ndata: 1\n") })
	if err != nil || superseded() {
		if superseded() {
			mc.Close()
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "已取消", "code": reasonCanceled, "reason": "已取消"})
			return
		}
		// connect 失败：不杀子进程（MCP server 仍存活在 bootstrap 状态），
		// 用户修正参数后可再次点击连接（下次进来会先关掉这个旧进程再起新的）。
		s.mu.Lock()
		s.client = mc
		s.connected = false
		s.mu.Unlock()
		code, reason := classifyConnectError(err)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) && code != reasonPeerLegacy {
			// 总时限到点：无论底层错误怎么包装，都归为超时（保持不重试、不降级）
			code, reason = reasonTimeout, "连接超时"
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok": false, "error": "connect failed: " + err.Error(), "code": code, "reason": reason,
			"needs_confirm": out.NeedsAsk, "attempts": out.Attempts, "server": req.Server,
		})
		return
	}

	s.mu.Lock()
	s.client = mc
	s.connected = true
	s.lastIgnoreDefault = req.IgnoreDefaultServer
	// 缓存连接参数，供子进程意外退出时自动重连；降级后沿用 min_proto=1，避免每次重连先失败一次
	s.recordConnectMetadata(out.Raw, req.Code, req.Server, req.NoAuth, out.MinProto)
	logHost, logPeerVer, logHelpVer, logSrv := s.peerHost, s.peerVersion, s.helpVersion, s.effectiveSrv
	if !s.guardStarted {
		s.guardStarted = true
		go s.guardLoop()
	}
	s.mu.Unlock()
	go s.watchPeer(context.Background(), mc) // 对端静默消失时主动发现并触发重连

	s.AppendLog("webui", fmt.Sprintf("已连接对端 %s（share %s / help %s / relay %s）", logHost, logPeerVer, logHelpVer, logSrv))
	s.broadcast("event: connected\n")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": json.RawMessage(out.Raw), "fallback": out.FellBack})
}

func (s *Server) handleDisconnect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	if s.rejectWhileUpgrading(w) {
		return
	}
	s.mu.Lock()
	if s.upgrading.Load() {
		s.mu.Unlock()
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "正在升级远端 share，请稍候完成"})
		return
	}
	// 无条件自增：即便守护线程已把 client 清成 nil，用户"保持断开"的意图也必须让正在
	// 途中的自动重连作废，否则重连会把连接凭空恢复。
	s.connGen++
	if s.client != nil {
		s.client.Close()
		s.client = nil
		s.connected = false
		s.peerVersion = ""
		s.helpVersion = ""
		s.peerHost = ""
		s.effectiveSrv = ""
		s.sessionID = ""
		s.p2p = false
		s.p2pPath = ""
		s.protoVersion = ""
		s.datagram = false
		s.desktopReadOnly = false
		s.connectedAt = time.Time{}
	}
	s.mu.Unlock()
	s.AppendLog("webui", "已断开连接")
	s.broadcast("event: disconnected\n")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// guardLoop 守护 MCP 子进程：一旦它意外退出（远端断线、relay 抖动、OOM 等），
// 若此前已成功连接，则自动用缓存参数重建子进程并重连，避免整个后端"死掉"。
// 用户主动断开（connected=false）时不重连。
func (s *Server) guardLoop() {
	for {
		s.mu.Lock()
		client := s.client
		s.mu.Unlock()
		if client == nil {
			time.Sleep(time.Second)
			continue
		}
		<-client.Done()

		s.mu.Lock()
		// 这条已死的 client 可能早已被 handleConnect / tryReconnect 换成新的了。
		// 无条件清空会把刚建好的新连接误杀，所以只在它仍是当前 client 时才收拾。
		if s.client != client {
			s.mu.Unlock()
			continue
		}
		wasConnected := s.connected
		why := dropByCode(dropLocalExit) // 没人标注原因就是子进程自己退出
		if s.dropClient == client {
			why = s.dropWhy
		}
		s.dropClient, s.dropWhy = nil, dropInfo{}
		code, server, noAuth, minProto := s.lastCode, s.lastServer, s.lastNoAuth, s.lastMinProto
		gen := s.connGen
		s.connected = false
		s.client = nil
		s.mu.Unlock()
		// 必须回收：Done 只代表 readLoop 看到子进程 stdout 关了，cmd.Wait 还没跑过——
		// 不 Close 就每断一次线留一个僵尸进程 + 一对泄漏的管道 fd。Close 是幂等的。
		client.Close()

		if !wasConnected {
			s.broadcast("event: disconnected\n")
			continue
		}

		s.AppendLog("webui", fmt.Sprintf("连接中断（%s），正在尝试自动重连…", why.Text))
		s.broadcast(sseEventWithInfo("reconnecting", why, nil))
		outcome, why := s.autoReconnect(why, func() reconnectOutcome {
			return s.tryReconnect(gen, code, server, noAuth, minProto)
		})
		// reconnectSuperseded：用户在退避/连接期间自己接管了连接（主动断开或改连别的
		// share）。别再广播 lost 盖掉用户当前看到的状态；仅在重连确实彻底失败时才报 lost。
		if outcome == reconnectFailed {
			s.AppendLog("webui", fmt.Sprintf("自动重连失败（%s）：%s", why.Text, why.Hint))
			s.broadcast(sseEventWithInfo("lost", why, nil))
		}
	}
}

// reconnectBackoff 自动重连的轻量退避，最多 6 次（约 1+2+3+4+5+5 = 20s）。var 仅为测试可调。
var reconnectBackoff = []time.Duration{1 * time.Second, 2 * time.Second, 3 * time.Second, 4 * time.Second, 5 * time.Second, 5 * time.Second}

// autoReconnect 按 reconnectBackoff 退避调用 try，每次失败广播 reconnect-fail；返回最终结果
// 与最新的断线原因。被 relay 封禁时立即停止：重试只会继续被拒，不该再让用户看着它一次次失败。
func (s *Server) autoReconnect(why dropInfo, try func() reconnectOutcome) (reconnectOutcome, dropInfo) {
	outcome := reconnectFailed
	for attempt, d := range reconnectBackoff {
		time.Sleep(d)
		outcome = try()
		if outcome != reconnectFailed {
			break
		}
		// 重连时的拨号/握手错误比最初的断线原因更接近“现在为什么连不上”
		if info, ok := s.takeReconnectFailure(); ok {
			why = info
		}
		if why.Code == reasonBlocked {
			break
		}
		s.broadcast(sseEventWithInfo("reconnect-fail", why, map[string]any{"retry": attempt + 1, "max": len(reconnectBackoff)}))
	}
	return outcome, why
}

// reconnectOutcome 表示一次自动重连尝试的结果。
type reconnectOutcome int

const (
	reconnectFailed     reconnectOutcome = iota // 瞬时失败，可继续退避重试
	reconnectOK                                 // 已重连并安装为当前 client
	reconnectSuperseded                         // 用户已接管连接意图，放弃这次过期重连
)

// setDropReason 登记 client 被主动关闭的原因，供 guardLoop 在它退出后广播。
func (s *Server) setDropReason(c *MCPClient, why dropInfo) {
	s.mu.Lock()
	s.dropClient, s.dropWhy = c, why
	s.mu.Unlock()
}

// noteReconnectFailure 记录最近一次重连失败的可归类原因；无法归类则保持为空。
func (s *Server) noteReconnectFailure(err error) {
	info, ok := classifyReconnectError(err)
	s.mu.Lock()
	s.reconnectFail, s.reconnectFailOK = info, ok
	s.mu.Unlock()
}

// takeReconnectFailure 取走并清空 noteReconnectFailure 记录的原因。
func (s *Server) takeReconnectFailure() (dropInfo, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	info, ok := s.reconnectFail, s.reconnectFailOK
	s.reconnectFail, s.reconnectFailOK = dropInfo{}, false
	return info, ok
}

// tryReconnect 用缓存参数重建子进程并完成 connect。gen 是守护线程发起重连时捕获的连接
// 代次：建好连接后若 s.connGen 已变，说明用户在此期间主动断开或改连了别的 share，这条
// 过期连接必须丢弃、绝不覆盖用户当前的 s.client（否则后续命令会发错机器、还会泄漏用户
// 刚建的连接）。
func (s *Server) tryReconnect(gen uint64, code, server string, noAuth bool, minProto string) reconnectOutcome {
	s.mu.Lock()
	binPath := s.binPath
	defSrv := s.defaultServer
	ignoreDef := s.lastIgnoreDefault
	if ignoreDef {
		defSrv = ""
	}
	superseded := s.connGen != gen
	s.mu.Unlock()
	// 用户已接管：连子进程都不必建。
	if superseded {
		return reconnectSuperseded
	}

	client, err := NewMCPClientWithStderr(binPath, helpSpawnArgs(server, defSrv), helpSpawnEnvWith(ignoreDef), s.handleCLILogLine)
	if err != nil {
		return reconnectFailed
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := client.Initialize(ctx); err != nil {
		client.Close()
		return reconnectFailed
	}
	res, err := client.CallTool(ctx, "connect", connectToolArgs(code, server, noAuth, minProto))
	if err != nil {
		client.Close()
		s.noteReconnectFailure(err)
		return reconnectFailed
	}
	s.mu.Lock()
	// connect 可能耗时数秒，其间用户可能已接管——代次变了就丢弃这条连接、关掉子进程，
	// 绝不覆盖 s.client。
	if s.connGen != gen {
		s.mu.Unlock()
		client.Close()
		return reconnectSuperseded
	}
	s.client = client
	s.connected = true
	s.recordConnectMetadata(res, code, server, noAuth, minProto)
	s.mu.Unlock()
	go s.watchPeer(context.Background(), client)
	s.broadcast("event: connected\n")
	return reconnectOK
}

// handleCall 转发一次工具调用。body: {tool, args}
func (s *Server) handleCall(w http.ResponseWriter, r *http.Request) {
	if s.rejectWhileUpgrading(w) {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Tool string                 `json:"tool"`
		Args map[string]interface{} `json:"args"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}

	s.mu.Lock()
	client := s.client
	connected := s.connected
	s.mu.Unlock()
	if !connected || client == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "not connected; call /api/connect first"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	res, err := client.CallTool(ctx, req.Tool, req.Args)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": json.RawMessage(res)})
}

// handleExecStream 跑一条 exec，并把它的输出边跑边流回浏览器。
//
// 响应是 NDJSON（一行一个 JSON 对象）而不是 SSE：SSE 的 EventSource 只能发 GET，命令的
// argv 塞进 query string 既难编码又有长度上限；前端用 fetch + ReadableStream 读同样简单。
// 也不复用 /api/events——那是广播给所有页面的连接状态流，终端输出必须只回给发起的那次请求。
//
//	{"type":"chunk","stream":"stdout","data":"<base64>"}
//	{"type":"result","result":{...}}   // 收尾，带 exit_code
//	{"type":"error","error":"..."}
func (s *Server) handleExecStream(w http.ResponseWriter, r *http.Request) {
	if s.rejectWhileUpgrading(w) {
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Argv      []string `json:"argv"`
		Cwd       string   `json:"cwd"`
		TimeoutMs int      `json:"timeout_ms"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if len(req.Argv) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "argv required"})
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	s.mu.Lock()
	client := s.client
	connected := s.connected
	s.mu.Unlock()
	if !connected || client == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "not connected; call /api/connect first"})
		return
	}

	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Content-Type-Options", "nosniff") // 别让浏览器嗅探/缓冲，块要立刻可见
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	enc := json.NewEncoder(w)
	var wmu sync.Mutex
	send := func(v any) {
		wmu.Lock()
		enc.Encode(v)
		flusher.Flush()
		wmu.Unlock()
	}

	args := map[string]any{"argv": req.Argv, "stream": true}
	if req.Cwd != "" {
		args["cwd"] = req.Cwd
	}
	if req.TimeoutMs > 0 {
		args["timeout_ms"] = req.TimeoutMs
	}

	// 用 r.Context()：浏览器关页时它被取消 → callStream 发 notifications/cancelled 给子进程
	// → mcp.Server 按 requestId 取消那次调用 → bridge 发 MsgToolCancel → share 端杀掉命令。
	// 这条链**每一环都得有人接**：早先这里想当然写着「取消会一路传到 bridge」，但 callStream
	// 当时只是 return，通知从没发出去，远端命令关页后照跑不误。
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
	defer cancel()
	res, err := client.CallToolStream(ctx, "exec", args, func(stream string, data []byte) {
		send(map[string]any{"type": "chunk", "stream": stream, "data": data})
	})
	if err != nil {
		send(map[string]any{"type": "error", "error": err.Error()})
		return
	}
	send(map[string]any{"type": "result", "result": json.RawMessage(res)})
}

// handleEvents SSE 流，推送连接状态变化与子进程日志。
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	ch := make(chan string, 64)
	logCh := make(chan string, 128)
	s.sseMu.Lock()
	if s.sseSubs == nil {
		s.sseSubs = make(map[chan string]struct{})
	}
	if s.sseLogSubs == nil {
		s.sseLogSubs = make(map[chan string]struct{})
	}
	s.sseSubs[ch] = struct{}{}
	s.sseLogSubs[logCh] = struct{}{}
	s.sseMu.Unlock()

	defer func() {
		s.sseMu.Lock()
		delete(s.sseSubs, ch)
		delete(s.sseLogSubs, logCh)
		s.sseMu.Unlock()
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher.Flush()

	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		// 优先排空控制事件队列，避免大量日志刷屏延迟 connected/lost/upgrade-meter 等状态推送。
		select {
		case msg := <-ch:
			fmt.Fprintf(w, "%s\n", msg)
			flusher.Flush()
			continue
		default:
		}
		select {
		case <-r.Context().Done():
			return
		case msg := <-ch:
			fmt.Fprintf(w, "%s\n", msg) // msg 已以换行结尾，再补一个空行作为事件结束
			flusher.Flush()
		case msg := <-logCh:
			fmt.Fprintf(w, "%s\n", msg)
			flusher.Flush()
		case <-ticker.C:
			fmt.Fprintf(w, "event: ping\n\n")
			flusher.Flush()
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// frontendCapabilities 返回本 GUI 携带的页面所支持的流能力位。页面（assets.IndexHTML）与
// 本进程同属一个构建产物，所以这里声明什么，页面就一定懂什么——不会出现「新 cli + 旧页面」
// 的错配（那会让 share 发出旧页面不认识的 RATC 帧、被打黑屏）。cli 侧只在收到本声明时
// 才把对应能力并入 hello，见 cmd/remote frontendCapsEnv。
func frontendCapabilities() []string {
	return []string{proto.CapDeskCursor, proto.CapDeskCursorCache}
}

// frontendCapsEnv 是把页面能力传给 help 子进程的环境变量名。必须用环境变量而不是命令行
// 旗标：flag 包的 ExitOnError 遇到未注册的旗标会直接 os.Exit(2)，于是「新 GUI + 旧 cli」
// （自升级只替换 cli、不替换 GUI 资源，二者可各自更新）一旦带了新旗标，子进程每次启动即退出，
// 连接功能整体不可用——比黑屏更严重。环境变量则相反：旧 cli 不认识它，读不到就按空处理，
// 行为与改造前完全一致（与仓库「指令参数只加在新端、旧端忽略未知输入」的约定一致）。
const frontendCapsEnv = "REMOTE_FRONTEND_CAPS"

// helpSpawnEnv 返回追加到 help 子进程环境里的变量。页面能力由本进程声明，子进程不自己猜。
func helpSpawnEnv() []string {
	return helpSpawnEnvWith(false)
}

// helpSpawnEnvWith 同 helpSpawnEnv；当 ignoreDefaultServer 为真时清除子进程继承的
// REMOTE_RELAY_SERVER，确保在前端关闭「自定义中转」后子进程真正按自动模式连接。
func helpSpawnEnvWith(ignoreDefaultServer bool) []string {
	var env []string
	if caps := frontendCapabilities(); len(caps) > 0 {
		env = append(env, frontendCapsEnv+"="+strings.Join(caps, ","))
	}
	if ignoreDefaultServer {
		env = append(env, "REMOTE_RELAY_SERVER=")
	}
	return env
}

// helpSpawnArgs 是 help --mcp-stdio 子进程的额外参数。服务器栏填了地址（server）就带 --server；没填时 GUI 自己设了
// REMOTE_RELAY_SERVER（defaultServer）就带它。两者都没有时不带：子进程是自动模式，不带 server 的 connect 按协助码
// 找节点（spec 6.1）。页面能力不在这里给，走 helpSpawnEnv。
func helpSpawnArgs(server, defaultServer string) []string {
	switch {
	case server != "":
		return []string{"--server", server}
	case defaultServer != "":
		return []string{"--server", defaultServer}
	}
	return nil
}

// splitCodeServer 把「协助码@host:port」拆成协助码和中转地址。server 已显式给出时以它为准；
// 没有 @ 时原样返回。协助码本身不含 @，所以按最后一个 @ 切分是安全的。
func splitCodeServer(code, server string) (string, string) {
	code = strings.TrimSpace(code)
	i := strings.LastIndex(code, "@")
	if i < 0 {
		return code, server
	}
	if strings.TrimSpace(server) == "" {
		server = strings.TrimSpace(code[i+1:])
	}
	return strings.TrimSpace(code[:i]), server
}
