package relay

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/webclient"
)

func TestComputeWSAcceptRFC6455Vector(t *testing.T) {
	// RFC 6455 Section 1.3 官方测试向量
	if got := computeWSAccept("dGhlIHNhbXBsZSBub25jZQ=="); got != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" {
		t.Fatalf("computeWSAccept mismatch: got %q", got)
	}
}

func TestSameOriginWS(t *testing.T) {
	cases := []struct {
		name    string
		host    string
		origin  string
		isTLS   bool
		allowed []string
		want    bool
	}{
		{"empty_origin_allowed", "relay.example.com:8443", "", false, nil, true},
		{"exact_same_origin_tls", "relay.example.com:8443", "https://relay.example.com:8443", true, nil, true},
		{"tls_rejects_http_same_host", "relay.example.com:8443", "http://relay.example.com:8443", true, nil, false},
		{"default_https_port_normalized", "relay.example.com", "https://relay.example.com:443", true, nil, true},
		{"reverse_proxy_https_to_http", "relay.example.com", "https://relay.example.com", false, nil, true},
		{"plain_http_same_origin", "relay.example.com:8080", "http://relay.example.com:8080", false, nil, true},
		{"plain_http80_not_matched_to_443", "relay.example.com:443", "http://relay.example.com:80", false, nil, false},
		{"cross_origin_rejected", "relay.example.com:8443", "https://evil.example.com", true, nil, false},
		{"different_port_rejected", "relay.example.com:8443", "https://relay.example.com:9999", true, nil, false},
		{"bad_scheme_rejected", "relay.example.com:8443", "javascript://relay.example.com:8443", false, nil, false},
		{"allowlist_exact_match", "relay.example.com:8443", "https://remote.pages.dev", true, []string{"https://remote.pages.dev"}, true},
		{"allowlist_default_port_normalized", "relay.example.com:8443", "https://remote.pages.dev:443", true, []string{"https://remote.pages.dev"}, true},
		{"allowlist_scheme_mismatch_rejected", "relay.example.com:8443", "http://remote.pages.dev", true, []string{"https://remote.pages.dev"}, false},
		{"allowlist_other_host_rejected", "relay.example.com:8443", "https://evil.pages.dev", true, []string{"https://remote.pages.dev"}, false},
		{"allowlist_ipv6_default_port", "relay.example.com:8443", "https://[::1]:443", true, []string{"https://[::1]"}, true},
		{"same_origin_ipv6", "[::1]:8443", "https://[::1]:8443", true, nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://"+tc.host+"/ws", nil)
			req.Host = tc.host
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if got := sameOriginWS(req, tc.allowed, tc.isTLS); got != tc.want {
				t.Fatalf("sameOriginWS(%q, %q, isTLS=%v, %v) = %v, want %v", tc.host, tc.origin, tc.isTLS, tc.allowed, got, tc.want)
			}
		})
	}

	// 多值 Origin 头必须拒绝
	multiReq := httptest.NewRequest(http.MethodGet, "https://relay.example.com:8443/ws", nil)
	multiReq.Host = "relay.example.com:8443"
	multiReq.Header.Add("Origin", "https://relay.example.com:8443")
	multiReq.Header.Add("Origin", "https://evil.example.com")
	if sameOriginWS(multiReq, nil, true) {
		t.Fatal("expected multi-Origin header to be rejected")
	}

	// 空 Host 请求头不得匹配任何同源规则
	emptyHostReq := httptest.NewRequest(http.MethodGet, "https://relay.example.com/ws", nil)
	emptyHostReq.Host = ""
	emptyHostReq.Header.Set("Origin", "https://relay.example.com")
	if sameOriginWS(emptyHostReq, nil, true) {
		t.Fatal("expected empty r.Host to be rejected")
	}

	// Windows 反斜杠路径不得绕过 dotfile 过滤
	if isSafeAssetRelPath(`sub\.hidden.txt`) || isSafeAssetRelPath("a\x00b.js") {
		t.Fatal("expected backslash and NUL in asset path to be rejected")
	}
}

func TestValidateWebOrigins(t *testing.T) {
	got, err := ValidateWebOrigins([]string{
		"https://Remote.Pages.Dev:443",
		"https://remote.pages.dev",
		"http://localhost:8080",
	})
	if err != nil {
		t.Fatalf("ValidateWebOrigins valid failed: %v", err)
	}
	if len(got) != 2 || got[0] != "https://remote.pages.dev" || got[1] != "http://localhost:8080" {
		t.Fatalf("unexpected normalized origins: %v", got)
	}

	invalidCases := []string{
		"",
		"*",
		"https://*.pages.dev",
		"wss://remote.pages.dev",
		"https://remote.pages.dev/subpath",
		"https://remote.pages.dev?a=1",
		"https://user:pass@remote.pages.dev",
		"https://:443",
		"http://:80",
		"not-a-url",
	}
	for _, raw := range invalidCases {
		if _, err := ValidateWebOrigins([]string{raw}); err == nil {
			t.Fatalf("expected error for invalid origin %q", raw)
		}
	}
}

// writeMaskedClientFrame 构造客户端发往服务端的带掩码 RFC 6455 帧。
func writeMaskedClientFrame(w io.Writer, fin bool, opcode byte, payload []byte) error {
	var hdr [14]byte
	b0 := opcode & 0x0F
	if fin {
		b0 |= 0x80
	}
	hdr[0] = b0
	n := 2
	l := len(payload)
	switch {
	case l < 126:
		hdr[1] = 0x80 | byte(l)
	case l <= 0xFFFF:
		hdr[1] = 0x80 | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(l))
		n = 4
	default:
		hdr[1] = 0x80 | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(l))
		n = 10
	}
	mask := [4]byte{0x12, 0x34, 0x56, 0x78}
	copy(hdr[n:n+4], mask[:])
	n += 4
	if _, err := w.Write(hdr[:n]); err != nil {
		return err
	}
	masked := make([]byte, len(payload))
	for i, b := range payload {
		masked[i] = b ^ mask[i&3]
	}
	_, err := w.Write(masked)
	return err
}

// readServerFrame 读取服务端发回的无掩码 RFC 6455 帧。
func readServerFrame(r io.Reader) (opcode byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err = io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	opcode = hdr[0] & 0x0F
	plen := uint64(hdr[1] & 0x7F)
	switch plen {
	case 126:
		var ext [2]byte
		if _, err = io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		plen = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err = io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		plen = binary.BigEndian.Uint64(ext[:])
	}
	payload = make([]byte, int(plen))
	if plen > 0 {
		if _, err = io.ReadFull(r, payload); err != nil {
			return 0, nil, err
		}
	}
	return opcode, payload, nil
}

func TestWSNetConnFragmentPingAndRejectUnmasked(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	ws := &wsNetConn{conn: c1, br: bufio.NewReader(c1)}

	// 1. 分片 Text 帧中间穿插 Ping，验证自动回 Pong 且正确拼装并补 '\n'
	go func() {
		_ = writeMaskedClientFrame(c2, false, 0x1, []byte(`{"type":`))
		_ = writeMaskedClientFrame(c2, true, 0x9, []byte("ping-1"))
		_ = writeMaskedClientFrame(c2, true, 0x0, []byte(`"heartbeat"}`))
	}()

	// 客户端应收到 Pong
	pongDone := make(chan []byte, 1)
	go func() {
		op, pl, err := readServerFrame(c2)
		if err == nil && op == 0xA {
			pongDone <- pl
		}
	}()

	buf := make([]byte, 128)
	n, err := ws.Read(buf)
	if err != nil {
		t.Fatalf("ws.Read failed: %v", err)
	}
	if got := string(buf[:n]); got != "{\"type\":\"heartbeat\"}\n" {
		t.Fatalf("unexpected reassembled line: %q", got)
	}
	select {
	case p := <-pongDone:
		if string(p) != "ping-1" {
			t.Fatalf("unexpected pong payload: %q", p)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for pong")
	}

	// 2. Write 去掉尾部 '\n' 发送服务端 Text 帧
	go func() {
		_, _ = ws.Write([]byte("{\"ok\":true}\n"))
	}()
	op, pl, err := readServerFrame(c2)
	if err != nil || op != 0x1 || string(pl) != `{"ok":true}` {
		t.Fatalf("unexpected server text frame: op=%d pl=%q err=%v", op, pl, err)
	}

	// 3. 未带掩码的客户端帧必须被协议拒绝
	go func() {
		_, _ = c2.Write([]byte{0x81, 0x02, 'h', 'i'})
		// 消费服务端回发的 Close 帧避免 pipe 阻塞
		_, _, _ = readServerFrame(c2)
	}()
	if _, err := ws.Read(buf); err == nil {
		t.Fatal("expected protocol error for unmasked client frame")
	}
}

// testWSClientTransport 用纯 Go 连接到真实 Relay /ws，驱动 webclient.Client 跑端到端测试。
type testWSClientTransport struct {
	conn net.Conn
	br   *bufio.Reader
}

func dialTestWS(addr, hostHeader string) (*testWSClientTransport, error) {
	ws, _, err := dialTestWSWithOrigin(addr, hostHeader, "http://"+hostHeader)
	return ws, err
}

func dialTestWSWithOrigin(addr, hostHeader, origin string) (*testWSClientTransport, string, error) {
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return nil, "", err
	}
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
	req := "GET /ws HTTP/1.1\r\n" +
		"Host: " + hostHeader + "\r\n" +
		"Origin: " + origin + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: " + key + "\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		conn.Close()
		return nil, "", err
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil {
		conn.Close()
		return nil, "", err
	}
	if !strings.Contains(statusLine, "101") {
		conn.Close()
		return nil, strings.TrimSpace(statusLine), io.ErrUnexpectedEOF
	}
	expectedAccept := computeWSAccept(key)
	gotAccept := ""
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			conn.Close()
			return nil, statusLine, err
		}
		if line == "\r\n" || line == "\n" {
			break
		}
		if k, v, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(k), "Sec-WebSocket-Accept") {
			gotAccept = strings.TrimSpace(v)
		}
	}
	if gotAccept != expectedAccept {
		conn.Close()
		return nil, statusLine, errWSProtocol
	}
	return &testWSClientTransport{conn: conn, br: br}, strings.TrimSpace(statusLine), nil
}

func (c *testWSClientTransport) SendText(msg string) error {
	return writeMaskedClientFrame(c.conn, true, 0x1, []byte(msg))
}

func (c *testWSClientTransport) Close() error { return c.conn.Close() }

func TestRelaySharedPortWebAndWebSocketE2E(t *testing.T) {
	srv, err := NewServer(&Config{
		ListenAddr: "127.0.0.1:0",
		UseTLS:     false,
		EnableWeb:  true,
		CodeTTL:    5 * time.Minute,
		CodeLength: 10,
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.StartWithContextReady(ctx, func() { close(ready) })
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	<-ready

	addr := srv.listenAddr.Load().(net.Addr).String()

	// 1. 验证同端口 GET / 返回注入了 web_i18n.js（在 web_shim.js 之前）的应急 Web 页面
	resp, err := http.Get("http://" + addr + "/")
	if err != nil {
		t.Fatalf("GET / failed: %v", err)
	}
	htmlBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	i18nIdx := bytes.Index(htmlBody, []byte(`/assets/web/web_i18n.js`))
	shimIdx := bytes.Index(htmlBody, []byte(`/assets/web/web_shim.js`))
	if resp.StatusCode != http.StatusOK || i18nIdx < 0 || shimIdx < 0 || i18nIdx >= shimIdx {
		t.Fatalf("unexpected / response: status=%d i18n=%d shim=%d", resp.StatusCode, i18nIdx, shimIdx)
	}

	// 2. 验证 /assets/web/web_i18n.js, web_shim.js, web_worker.js, wasm_exec.js（透明解压 .gz）
	for _, p := range []string{"/assets/web/web_i18n.js", "/assets/web/web_shim.js", "/assets/web/web_worker.js", "/assets/web/wasm_exec.js"} {
		r, err := http.Get("http://" + addr + p)
		if err != nil {
			t.Fatalf("GET %s failed: %v", p, err)
		}
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if r.StatusCode != http.StatusOK || len(b) == 0 {
			t.Fatalf("GET %s bad response: status=%d len=%d", p, r.StatusCode, len(b))
		}
	}

	// 3. 普通 TCP share 注册拿到协助码，验证同端口 --web 不影响原有 NDJSON 客户端
	shareConn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial share tcp failed: %v", err)
	}
	defer shareConn.Close()
	shareEnc := json.NewEncoder(shareConn)
	shareDec := json.NewDecoder(shareConn)

	regPayload, _ := json.Marshal(proto.RegisterRequest{Version: "v1.6.0", Host: "share-host"})
	if err := shareEnc.Encode(proto.Message{Type: proto.MsgRegisterRequest, Payload: regPayload}); err != nil {
		t.Fatalf("send register failed: %v", err)
	}
	var regMsg proto.Message
	if err := shareDec.Decode(&regMsg); err != nil {
		t.Fatalf("read register resp failed: %v", err)
	}
	var regResp proto.RegisterResponse
	if err := proto.DecodePayload(&regMsg, &regResp); err != nil || regResp.Code == "" {
		t.Fatalf("bad register resp: %+v err=%v", regResp, err)
	}

	// share 后台协程：响应 ToolHello 和一次加密 stat 工具调用
	shareErrCh := make(chan error, 1)
	go func() {
		var sess proto.Session
		for {
			var m proto.Message
			if err := shareDec.Decode(&m); err != nil {
				return
			}
			switch m.Type {
			case proto.MsgSessionReady:
				continue
			case proto.MsgToolHello:
				var h proto.Hello
				_ = proto.DecodePayload(&m, &h)
				ver := proto.ToolProtocolVersionV3
				ack := proto.HelloAck{
					Version:      ver,
					Versions:     proto.SupportedToolVersions,
					Capabilities: proto.ToolCapabilitiesFor(false),
					NonceB64:     "share-nonce-1234",
					Accept:       true,
				}
				sess = proto.Session{
					Key:     proto.DeriveSessionKey(regResp.Code, ack.NonceB64, h.NonceB64, ver),
					Version: ver,
				}
				ap, _ := json.Marshal(ack)
				_ = shareEnc.Encode(proto.Message{Type: proto.MsgToolHelloAck, Payload: ap})
			case proto.MsgToolReq:
				var req proto.ToolReq
				_ = proto.DecodePayload(&m, &req)
				plainArgs, err := proto.AEADOpenJSON(&sess.Key, req.ArgsJSON, sess.ReqAAD(req.ID, req.Tool, req.DeadlineMs))
				if err != nil {
					shareErrCh <- err
					return
				}
				replyPlain, _ := json.Marshal(map[string]any{"echo_tool": req.Tool, "args": string(plainArgs)})
				ct, err := proto.AEADSealJSON(&sess.Key, replyPlain, sess.RespAAD(req.ID, true, "", ""))
				if err != nil {
					shareErrCh <- err
					return
				}
				rp, _ := json.Marshal(proto.ToolResp{ID: req.ID, OK: true, ResultJSON: ct})
				_ = shareEnc.Encode(proto.Message{Type: proto.MsgToolResp, Payload: rp})
			}
		}
	}()

	// 4. WebSocket 客户端连到同端口 /ws，由 webclient.Client 跑完整 Join + ToolHello + AEAD CallTool！
	wsTr, err := dialTestWS(addr, addr)
	if err != nil {
		t.Fatalf("dial /ws failed: %v", err)
	}
	defer wsTr.Close()

	wc := webclient.New(wsTr, nil)
	defer wc.Disconnect()

	go func() {
		for {
			op, pl, err := readServerFrame(wsTr.br)
			if err != nil {
				wc.OnTransportClosed(err.Error())
				return
			}
			if op == 0x1 || op == 0x2 {
				wc.Feed(pl)
			}
		}
	}()

	connCtx, connCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer connCancel()
	connRes, err := wc.Connect(connCtx, webclient.ConnectRequest{
		Code:   strings.ToLower(regResp.Code), // 同时顺便验证大小写不敏感规范码
		Server: addr,
	})
	if err != nil {
		t.Fatalf("webclient Connect over /ws failed: %v", err)
	}
	if connRes.ProtoVersion != proto.ToolProtocolVersionV3 || connRes.PeerHost != "share-host" {
		t.Fatalf("unexpected connect result: %+v", connRes)
	}

	toolRes, err := wc.CallTool(connCtx, "stat", json.RawMessage(`{"path":"."}`))
	if err != nil {
		t.Fatalf("CallTool over /ws failed: %v", err)
	}
	if !bytes.Contains(toolRes, []byte(`"echo_tool":"stat"`)) {
		t.Fatalf("unexpected tool result: %s", toolRes)
	}

	select {
	case serr := <-shareErrCh:
		t.Fatalf("share side error: %v", serr)
	default:
	}
}

func TestRelayCrossOriginWebSocketAllowlist(t *testing.T) {
	srv, err := NewServer(&Config{
		ListenAddr:        "127.0.0.1:0",
		UseTLS:            false,
		EnableWeb:         true,
		WebAllowedOrigins: []string{"https://remote.pages.dev"},
		CodeTTL:           5 * time.Minute,
		CodeLength:        10,
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.StartWithContextReady(ctx, func() { close(ready) })
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	<-ready

	addr := srv.listenAddr.Load().(net.Addr).String()

	// 1. 白名单内 Origin 放行 101
	ws, status, err := dialTestWSWithOrigin(addr, addr, "https://remote.pages.dev")
	if err != nil {
		t.Fatalf("allowed cross-origin ws failed: status=%q err=%v", status, err)
	}
	ws.Close()

	// 2. 非白名单 Origin 必须被 403 拒绝
	_, status, err = dialTestWSWithOrigin(addr, addr, "https://evil.example.com")
	if err == nil || !strings.Contains(status, "403") {
		t.Fatalf("expected 403 for disallowed origin, got status=%q err=%v", status, err)
	}
}

func TestWSNetConnCloseDoesNotDeadlockDuringBlockedWrite(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c2.Close()

	ws := &wsNetConn{conn: c1, br: bufio.NewReader(c1)}

	writeStarted := make(chan struct{})
	writeDone := make(chan error, 1)
	go func() {
		close(writeStarted)
		_, err := ws.Write([]byte("{\"blocking\":true}\n"))
		writeDone <- err
	}()
	<-writeStarted
	time.Sleep(20 * time.Millisecond)

	// c2 未读导致 ws.Write 阻塞在 writeMu 内；Close() 不得阻塞或死锁，且应打断 Write。
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- ws.Close()
	}()
	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("ws.Close() deadlocked while Write held writeMu")
	}
	select {
	case err := <-writeDone:
		if err == nil {
			t.Fatal("expected blocked Write to fail after Close")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked Write did not unblock after Close")
	}
}

func TestWSNetConnMultiLineWriteAndInvalidOpcode(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	ws := &wsNetConn{conn: c1, br: bufio.NewReader(c1)}

	// 多行 Write 应拆成多条独立 Text 帧
	go func() {
		_, _ = ws.Write([]byte("{\"a\":1}\n{\"b\":2}\n"))
	}()
	op1, pl1, err1 := readServerFrame(c2)
	op2, pl2, err2 := readServerFrame(c2)
	if err1 != nil || err2 != nil || op1 != 0x1 || op2 != 0x1 || string(pl1) != `{"a":1}` || string(pl2) != `{"b":2}` {
		t.Fatalf("unexpected multi-line frames: (%d,%q,%v) (%d,%q,%v)", op1, pl1, err1, op2, pl2, err2)
	}

	// 非法 opcode（0x3）应在读 payload 前即拒绝
	go func() {
		// FIN=1, opcode=3, masked=1, len=4
		_, _ = c2.Write([]byte{0x83, 0x84})
		_, _, _ = readServerFrame(c2)
	}()
	buf := make([]byte, 32)
	if _, err := ws.Read(buf); err == nil {
		t.Fatal("expected protocol error for unsupported opcode")
	}
}

func TestRelayStandaloneWebListenAdmissionAndCleanShutdown(t *testing.T) {
	srv, err := NewServer(&Config{
		ListenAddr:    "127.0.0.1:0",
		UseTLS:        false,
		WebListenAddr: "127.0.0.1:0",
		WebPlain:      true,
		CodeTTL:       5 * time.Minute,
		CodeLength:    10,
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	// 注册 shutdownHook 触发 drainConnWG，验证 --web-listen 与 shutdown 无 connWG 竞态。
	srv.setShutdownHook(func(_ context.Context, _ FinalBatch) {})

	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.StartWithContextReady(ctx, func() { close(ready) })
	}()
	<-ready

	webAddr := srv.WebAddr().String()
	resp, err := http.Get("http://" + webAddr + "/")
	if err != nil {
		t.Fatalf("GET standalone web / failed: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("unexpected standalone web status: %d", resp.StatusCode)
	}

	shareResp, err := http.Get("http://" + webAddr + "/share")
	if err != nil {
		t.Fatalf("GET standalone web /share failed: %v", err)
	}
	shareBody, _ := io.ReadAll(shareResp.Body)
	shareResp.Body.Close()
	shareBodyStr := string(shareBody)
	shareI18nIdx := strings.Index(shareBodyStr, "/assets/web/web_i18n.js")
	shareAppIdx := strings.Index(shareBodyStr, "/assets/web/share_app.js")
	if shareResp.StatusCode != http.StatusOK || shareI18nIdx < 0 || shareAppIdx < 0 || shareI18nIdx >= shareAppIdx {
		t.Fatalf("unexpected standalone web /share: status=%d len=%d i18n=%d app=%d", shareResp.StatusCode, len(shareBody), shareI18nIdx, shareAppIdx)
	}
	rawShareAsset, err := http.Get("http://" + webAddr + "/assets/web/share.html")
	if err != nil {
		t.Fatalf("GET /assets/web/share.html failed: %v", err)
	}
	rawShareAsset.Body.Close()
	if rawShareAsset.StatusCode != http.StatusNotFound {
		t.Fatalf("expected /assets/web/share.html to be 404, got %d", rawShareAsset.StatusCode)
	}

	ws, status, err := dialTestWSWithOrigin(webAddr, webAddr, "http://"+webAddr)
	if err != nil {
		t.Fatalf("dial standalone /ws failed: status=%q err=%v", status, err)
	}
	defer ws.Close()

	// 取消 ctx 触发 stopWeb + shutdown，不应 panic 或卡住
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("server with --web-listen did not shut down cleanly")
	}
}
