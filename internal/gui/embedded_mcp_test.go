package gui

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/crypto"
	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/relay"
)

func TestBuildEmbeddedBootstrapValidation(t *testing.T) {
	// 1. 多余位置参数必须报错（防止 Go flag 在首个位置参数处提前停止解析）
	if _, err := buildEmbeddedBootstrap([]string{"extra-pos", "--plain"}, nil, nil); err == nil {
		t.Fatal("expected error for unexpected positional args")
	}

	// 2. --ca 与 --insecure=true 冲突必须拒绝
	if _, err := buildEmbeddedBootstrap([]string{"--ca", "/tmp/ca.pem", "--insecure=true"}, nil, nil); err == nil {
		t.Fatal("expected error when --ca conflicts with --insecure=true")
	}

	// 3. 合法参数（自动模式 + 前端能力位 + --ca 默认关闭 insecure）
	if _, err := buildEmbeddedBootstrap([]string{"--ca", "/tmp/ca.pem"}, helpSpawnEnv(), nil); err != nil {
		t.Fatalf("unexpected error for valid --ca: %v", err)
	}

	// 4. IgnoreDefaultServer 清除 REMOTE_RELAY_SERVER 不报错且走自动模式
	t.Setenv("REMOTE_RELAY_SERVER", "127.0.0.1:8443")
	if _, err := buildEmbeddedBootstrap(nil, helpSpawnEnvWith(true), nil); err != nil {
		t.Fatalf("unexpected error with IgnoreDefaultServer: %v", err)
	}

	// 5. releaseAssetName 拒绝已从 release.yml 移除的 windows/arm64
	if _, err := releaseAssetName("windows", "arm64"); err == nil {
		t.Fatal("expected releaseAssetName to reject windows/arm64")
	}
}

func TestEmbeddedMCPClientLifecycleAndStderrCapture(t *testing.T) {
	var mu sync.Mutex
	var lines []string
	mc, err := NewMCPClientWithStderr("", []string{"--plain", "--server", "127.0.0.1:1"}, helpSpawnEnv(), func(line string) {
		mu.Lock()
		lines = append(lines, line)
		mu.Unlock()
	})
	if err != nil {
		t.Fatalf("NewMCPClientWithStderr(embedded) failed: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := mc.Initialize(ctx); err != nil {
		mc.Close()
		t.Fatalf("Initialize failed: %v", err)
	}
	tools, err := mc.ListTools(ctx)
	if err != nil || len(tools) == 0 {
		mc.Close()
		t.Fatalf("ListTools failed: len=%d err=%v", len(tools), err)
	}

	// 未连接前调用业务工具应返回 not_connected
	if _, err := mc.CallTool(ctx, "stat", map[string]any{"path": "."}); err == nil || !strings.Contains(err.Error(), "not_connected") {
		mc.Close()
		t.Fatalf("expected not_connected before connect, got %v", err)
	}

	if err := mc.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	select {
	case <-mc.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("Done() was not closed after Close()")
	}

	mu.Lock()
	gotLogs := strings.Join(lines, "\n")
	mu.Unlock()
	if !strings.Contains(gotLogs, "bootstrap") {
		t.Fatalf("expected bootstrap startup log on stderr callback, got %q", gotLogs)
	}
}

func TestEmbeddedMCPClientCloseAbortsInFlightConnect(t *testing.T) {
	// 接受连接但永不回复（模拟卡在 Join/握手阶段），验证 Close() 能立即打断而不卡 15s。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		buf := make([]byte, 512)
		for {
			if _, err := c.Read(buf); err != nil {
				return
			}
		}
	}()

	mc, err := NewMCPClientWithStderr("", []string{"--plain", "--p2p=disabled", "--server", ln.Addr().String()}, helpSpawnEnv(), nil)
	if err != nil {
		t.Fatalf("new embedded MCPClient failed: %v", err)
	}
	ctx := context.Background()
	if err := mc.Initialize(ctx); err != nil {
		mc.Close()
		t.Fatalf("Initialize failed: %v", err)
	}

	callDone := make(chan error, 1)
	go func() {
		_, err := mc.CallTool(ctx, "connect", map[string]any{
			"code":   "STALL12345",
			"server": ln.Addr().String(),
		})
		callDone <- err
	}()
	time.Sleep(80 * time.Millisecond)

	start := time.Now()
	_ = mc.Close()
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Close() took too long (%v) during in-flight connect", elapsed)
	}
	select {
	case err := <-callDone:
		if err == nil {
			t.Fatal("expected in-flight connect to fail after Close()")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight connect did not unblock after Close()")
	}
}

func TestEmbeddedHelpEngineHTTPFullFlowOverTLSRelay(t *testing.T) {
	// 启动真实 TLS Relay + 模拟 TLS share，验证 gui.NewServer("", relayAddr) 无外部 CLI 时
	// 完整跑通 HTTP /api/connect -> /api/call -> /api/status -> /api/disconnect。
	dir := t.TempDir()
	certFile := filepath.Join(dir, "relay.crt")
	keyFile := filepath.Join(dir, "relay.key")
	if err := crypto.GenerateSelfSignedCert(certFile, keyFile); err != nil {
		t.Fatalf("GenerateSelfSignedCert failed: %v", err)
	}

	probeLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate port failed: %v", err)
	}
	relayAddr := probeLn.Addr().String()
	_ = probeLn.Close()

	rSrv, err := relay.NewServer(&relay.Config{
		ListenAddr:  relayAddr,
		UseTLS:      true,
		TLSCertFile: certFile,
		TLSKeyFile:  keyFile,
		CodeTTL:     5 * time.Minute,
		CodeLength:  10,
	})
	if err != nil {
		t.Fatalf("relay.NewServer failed: %v", err)
	}
	rCtx, rCancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	rDone := make(chan struct{})
	go func() {
		defer close(rDone)
		_ = rSrv.StartWithContextReady(rCtx, func() { close(ready) })
	}()
	t.Cleanup(func() {
		rCancel()
		<-rDone
	})
	<-ready

	shareConn, err := tls.Dial("tcp", relayAddr, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatalf("tls dial relay failed: %v", err)
	}
	defer shareConn.Close()
	shareEnc := json.NewEncoder(shareConn)
	shareDec := json.NewDecoder(shareConn)

	regPayload, _ := json.Marshal(proto.RegisterRequest{Version: "v2.0.3", Host: "share-embedded-tls"})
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

	go func() {
		var sess proto.Session
		for {
			var m proto.Message
			if err := shareDec.Decode(&m); err != nil {
				return
			}
			switch m.Type {
			case proto.MsgToolHello:
				var h proto.Hello
				_ = proto.DecodePayload(&m, &h)
				ver := proto.ToolProtocolVersionV3
				ack := proto.HelloAck{
					Version:      ver,
					Versions:     proto.SupportedToolVersions,
					Capabilities: proto.ToolCapabilitiesFor(false),
					NonceB64:     "embedded-tls-nonce",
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
				if _, err := proto.AEADOpenJSON(&sess.Key, req.ArgsJSON, sess.ReqAAD(req.ID, req.Tool, req.DeadlineMs)); err != nil {
					return
				}
				replyPlain, _ := json.Marshal(map[string]any{"tool": req.Tool, "from": "embedded-tls-share"})
				ct, err := proto.AEADSealJSON(&sess.Key, replyPlain, sess.RespAAD(req.ID, true, "", ""))
				if err != nil {
					return
				}
				rp, _ := json.Marshal(proto.ToolResp{ID: req.ID, OK: true, ResultJSON: ct})
				_ = shareEnc.Encode(proto.Message{Type: proto.MsgToolResp, Payload: rp})
			}
		}
	}()

	// 隔离 HOME 避免读写本机真实 TOFU 缓存
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)

	gSrv := NewServer("", relayAddr)
	if gSrv.CLIVersion() == "" {
		t.Fatal("expected non-empty cliVersion in embedded mode")
	}
	handler := gSrv.Routes()
	doReq := func(method, target string, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://127.0.0.1"+target, strings.NewReader(body))
		req.Header.Set("X-Auth-Token", gSrv.Token())
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// 1. POST /api/connect
	connBody, _ := json.Marshal(map[string]any{"code": regResp.Code, "server": relayAddr})
	rec := doReq(http.MethodPost, "/api/connect", string(connBody))
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("share-embedded-tls")) {
		t.Fatalf("POST /api/connect failed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 2. POST /api/call (stat)
	rec = doReq(http.MethodPost, "/api/call", `{"tool":"stat","args":{"path":"."}}`)
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte("embedded-tls-share")) {
		t.Fatalf("POST /api/call failed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 3. GET /api/status (含 RTT 探针)
	rec = doReq(http.MethodGet, "/api/status", "")
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"connected":true`)) {
		t.Fatalf("GET /api/status failed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 4. POST /api/disconnect
	rec = doReq(http.MethodPost, "/api/disconnect", "{}")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/disconnect failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
}
