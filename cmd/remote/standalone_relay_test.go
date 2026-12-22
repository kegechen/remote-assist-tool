package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/crypto"
	"github.com/remote-assist/tool/internal/proto"
)

func startTestStandaloneRelay(t *testing.T, noAuth bool) (*standaloneRelay, string) {
	t.Helper()
	dir := t.TempDir()
	certFile := filepath.Join(dir, "server.crt")
	keyFile := filepath.Join(dir, "server.key")
	if _, err := crypto.LoadOrCreateSelfSignedCert(certFile, keyFile); err != nil {
		t.Fatalf("LoadOrCreateSelfSignedCert: %v", err)
	}
	srv, err := newStandaloneRelay(standaloneRelayConfig{
		ListenAddr:  "127.0.0.1:0",
		TLSCertFile: certFile,
		TLSKeyFile:  keyFile,
		CodeTTL:     5 * time.Minute,
		CodeMaxAge:  time.Hour,
		CodeLength:  12,
		NoAuth:      noAuth,
	})
	if err != nil {
		t.Fatalf("newStandaloneRelay: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.StartWithContext(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		_ = srv.Close()
		<-done
	})
	return srv, srv.Addr().String()
}

type testLineClient struct {
	t       *testing.T
	conn    *tls.Conn
	scanner *bufio.Scanner
}

func dialTestStandalone(t *testing.T, addr string) *testLineClient {
	t.Helper()
	conn, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatalf("tls.Dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 0, 64*1024), standaloneMaxMessageSize)
	return &testLineClient{t: t, conn: conn, scanner: sc}
}

func (c *testLineClient) send(typ proto.MessageType, payload any) {
	c.t.Helper()
	msg, err := proto.NewMessage(typ, payload)
	if err != nil {
		c.t.Fatalf("NewMessage: %v", err)
	}
	b, err := json.Marshal(msg)
	if err != nil {
		c.t.Fatalf("Marshal: %v", err)
	}
	b = append(b, '\n')
	if _, err := c.conn.Write(b); err != nil {
		c.t.Fatalf("Write: %v", err)
	}
}

func (c *testLineClient) recv() proto.Message {
	c.t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if !c.scanner.Scan() {
		c.t.Fatalf("Scan failed: %v", c.scanner.Err())
	}
	var msg proto.Message
	if err := json.Unmarshal(c.scanner.Bytes(), &msg); err != nil {
		c.t.Fatalf("Unmarshal: %v", err)
	}
	return msg
}

func TestStandaloneRelayRegisterJoinForwardAndDisconnect(t *testing.T) {
	_, addr := startTestStandaloneRelay(t, false)

	// 1. share 注册拿到 12 位大写码
	share := dialTestStandalone(t, addr)
	share.send(proto.MsgRegisterRequest, proto.RegisterRequest{
		ClientID:           "share-cid-1",
		Version:            "v1.9.0",
		Host:               "alice@win",
		SupportsStickyCode: true,
	})
	regMsg := share.recv()
	if regMsg.Type != proto.MsgRegisterResponse {
		t.Fatalf("want MsgRegisterResponse, got %s", regMsg.Type)
	}
	var regResp proto.RegisterResponse
	if err := proto.DecodePayload(&regMsg, &regResp); err != nil {
		t.Fatalf("DecodePayload: %v", err)
	}
	if len(regResp.Code) != 12 || !regResp.CodeSticky {
		t.Fatalf("unexpected register resp: %+v", regResp)
	}

	// 2. help 用小写带横杠格式 + SupportsCanonicalCode 加入
	help := dialTestStandalone(t, addr)
	lowerCode := strings.ToLower(regResp.Code[:4] + "-" + regResp.Code[4:8] + "-" + regResp.Code[8:])
	help.send(proto.MsgJoinRequest, proto.JoinRequest{
		Code:                  lowerCode,
		Version:               "v1.9.0",
		Host:                  "bob@mac",
		SupportsCanonicalCode: true,
	})
	joinMsg := help.recv()
	if joinMsg.Type != proto.MsgJoinResponse {
		t.Fatalf("want MsgJoinResponse, got %s", joinMsg.Type)
	}
	var joinResp proto.JoinResponse
	if err := proto.DecodePayload(&joinMsg, &joinResp); err != nil {
		t.Fatalf("DecodePayload: %v", err)
	}
	if !joinResp.Success || joinResp.Code != regResp.Code || joinResp.PeerHost != "alice@win" {
		t.Fatalf("unexpected join resp: %+v", joinResp)
	}

	readyMsg := share.recv()
	if readyMsg.Type != proto.MsgSessionReady {
		t.Fatalf("want MsgSessionReady, got %s", readyMsg.Type)
	}
	var ready proto.SessionReady
	if err := proto.DecodePayload(&readyMsg, &ready); err != nil {
		t.Fatalf("DecodePayload: %v", err)
	}
	if ready.SessionID != joinResp.SessionID || ready.PeerHost != "bob@mac" || ready.HelpTag == "" {
		t.Fatalf("unexpected session ready: %+v", ready)
	}

	// 3. 双向转发 tool 消息与心跳
	help.send(proto.MsgToolReq, map[string]any{"id": 1, "tool": "ping"})
	fwd := share.recv()
	if fwd.Type != proto.MsgToolReq {
		t.Fatalf("want forwarded MsgToolReq, got %s", fwd.Type)
	}
	share.send(proto.MsgHeartbeat, proto.Heartbeat{Timestamp: 1})
	hb := share.recv()
	if hb.Type != proto.MsgHeartbeat {
		t.Fatalf("want MsgHeartbeat, got %s", hb.Type)
	}

	// 4. help 断开应立即通知 share ErrCodePeerDisconnected（以便 share 释放按键与会话状态）
	_ = help.conn.Close()
	helpGone := share.recv()
	if helpGone.Type != proto.MsgError {
		t.Fatalf("want MsgError on help disconnect, got %s", helpGone.Type)
	}
	var emHelp proto.ErrorMessage
	if err := proto.DecodePayload(&helpGone, &emHelp); err != nil {
		t.Fatalf("DecodePayload: %v", err)
	}
	if emHelp.Code != proto.ErrCodePeerDisconnected {
		t.Fatalf("want %s on help disconnect, got %s", proto.ErrCodePeerDisconnected, emHelp.Code)
	}

	// 5. 新 help 重新加入后，share 断开应通知 help ErrCodePeerDisconnected
	help2 := dialTestStandalone(t, addr)
	help2.send(proto.MsgJoinRequest, proto.JoinRequest{Code: regResp.Code, Version: "v1.9.0", Host: "bob2@mac"})
	_ = help2.recv()
	_ = share.recv() // SessionReady

	_ = share.conn.Close()
	errMsg := help2.recv()
	if errMsg.Type != proto.MsgError {
		t.Fatalf("want MsgError on share disconnect, got %s", errMsg.Type)
	}
	var em proto.ErrorMessage
	if err := proto.DecodePayload(&errMsg, &em); err != nil {
		t.Fatalf("DecodePayload: %v", err)
	}
	if em.Code != proto.ErrCodePeerDisconnected {
		t.Fatalf("want %s, got %s", proto.ErrCodePeerDisconnected, em.Code)
	}

	// 6. share 使用相同 ClientID 重连，应复用原协助码
	share2 := dialTestStandalone(t, addr)
	share2.send(proto.MsgRegisterRequest, proto.RegisterRequest{
		ClientID:           "share-cid-1",
		Version:            "v1.9.0",
		Host:               "alice@win",
		SupportsStickyCode: true,
	})
	regMsg2 := share2.recv()
	var regResp2 proto.RegisterResponse
	if err := proto.DecodePayload(&regMsg2, &regResp2); err != nil {
		t.Fatalf("DecodePayload: %v", err)
	}
	if regResp2.Code != regResp.Code {
		t.Fatalf("expected reused code %s, got %s", regResp.Code, regResp2.Code)
	}
}

func TestStandaloneRelayNoAuthOverwriteAndExpiryAndSanitize(t *testing.T) {
	srv, addr := startTestStandaloneRelay(t, true)

	// 1. NoAuth 注册并被新 share 覆盖后，旧 ClientID 不应残留幽灵会话
	share1 := dialTestStandalone(t, addr)
	share1.send(proto.MsgRegisterRequest, proto.RegisterRequest{ClientID: "cid-old", Version: "v1.9.0", Host: "lan-1"})
	reg1 := share1.recv()
	var r1 proto.RegisterResponse
	if err := proto.DecodePayload(&reg1, &r1); err != nil {
		t.Fatalf("DecodePayload: %v", err)
	}
	if r1.Code != proto.NoAuthCode || r1.CodeSticky {
		t.Fatalf("unexpected no-auth register resp: %+v", r1)
	}

	share2 := dialTestStandalone(t, addr)
	share2.send(proto.MsgRegisterRequest, proto.RegisterRequest{ClientID: "cid-new", Version: "v1.9.0", Host: "lan-2"})
	_ = share2.recv()

	srv.mu.Lock()
	_, hasOldClient := srv.byClient["cid-old"]
	srv.mu.Unlock()
	if hasOldClient {
		t.Fatal("NoAuth 覆盖旧会话后应同时清理旧的 byClient 记录，防止幽灵会话泄漏")
	}

	// 2. 连续输错 5 次协助码后连接应被关闭
	bad := dialTestStandalone(t, addr)
	for i := 0; i < standaloneMaxJoinFailures; i++ {
		bad.send(proto.MsgJoinRequest, proto.JoinRequest{Code: "WRONG1234567"})
		respMsg := bad.recv()
		var jr proto.JoinResponse
		if err := proto.DecodePayload(&respMsg, &jr); err != nil {
			t.Fatalf("DecodePayload: %v", err)
		}
		if jr.Success {
			t.Fatalf("attempt %d should fail", i)
		}
	}
	_ = bad.conn.SetReadDeadline(time.Now().Add(time.Second))
	if bad.scanner.Scan() {
		t.Fatal("expected connection closed after max join failures")
	}

	// 3. CodeMaxAge 到期后，空闲 share 应被关闭且 byCode 清空
	srv.purgeExpired(time.Now().Add(2 * time.Hour))
	srv.mu.Lock()
	remain := len(srv.byCode)
	srv.mu.Unlock()
	if remain != 0 {
		t.Fatalf("CodeMaxAge 到期后 byCode 应为空，实际 %d", remain)
	}
	_ = share2.conn.SetReadDeadline(time.Now().Add(time.Second))
	if share2.scanner.Scan() {
		t.Fatal("CodeMaxAge 到期后空闲 share 连接应被关闭")
	}

	// 4. UTF-8 按 rune 截断与 BiDi/控制字符过滤
	raw := "测试\u202e控制\x07" + strings.Repeat("汉", 150)
	got := standaloneSanitizePeer(raw)
	if strings.ContainsRune(got, '\u202e') || strings.ContainsRune(got, '\x07') {
		t.Fatalf("未过滤 BiDi 或控制字符: %q", got)
	}
	if len([]rune(got)) != standaloneMaxPeerRunes {
		t.Fatalf("应按 rune 截断至 %d，实际 %d", standaloneMaxPeerRunes, len([]rune(got)))
	}

	// 5. reportedExpiry 在 sticky + CodeMaxAge==0 与临近上限时保持正确语义
	now := time.Now()
	srvZeroMax := &standaloneRelay{cfg: standaloneRelayConfig{CodeTTL: 30 * time.Minute, CodeMaxAge: 0, NoAuth: false}}
	sessA := &standaloneSession{createdAt: now.Add(-10 * time.Minute)}
	if exp := srvZeroMax.reportedExpiry(sessA, true, now); exp != 0 {
		t.Fatalf("sticky 且 CodeMaxAge==0 应返回 ExpiresAt=0，实际 %d", exp)
	}
	srvCap := &standaloneRelay{cfg: standaloneRelayConfig{CodeTTL: 30 * time.Minute, CodeMaxAge: 24 * time.Hour, NoAuth: false}}
	sessNear := &standaloneSession{createdAt: now.Add(-23*time.Hour - 50*time.Minute)}
	expNear := srvCap.reportedExpiry(sessNear, false, now)
	wantCap := sessNear.createdAt.Add(24 * time.Hour).Unix()
	if expNear != wantCap {
		t.Fatalf("临近 CodeMaxAge 上限时应受 24h 封顶: got=%d want=%d", expNear, wantCap)
	}
}

func TestStandaloneRelaySecurityAndDeskReportForward(t *testing.T) {
	srv, addr := startTestStandaloneRelay(t, false)

	// 1. 非 loopback 来源的 RegisterRequest 必须拒绝，防止 LAN 第三方劫持本机 share。
	regMsg, err := proto.NewMessage(proto.MsgRegisterRequest, &proto.RegisterRequest{ClientID: "lan-attacker"})
	if err != nil {
		t.Fatal(err)
	}
	lanConn := &standaloneConn{id: "lan-1", remoteHost: "192.168.1.99", isLoopback: false}
	if closeConn := srv.handleMessage(lanConn, regMsg); !closeConn {
		t.Fatal("非 loopback 来源发送 RegisterRequest 必须拒绝并关闭连接")
	}

	// 2. MsgDeskReport 应正常在 share/help 间转发，不落入 default 断连。
	share := dialTestStandalone(t, addr)
	share.send(proto.MsgRegisterRequest, proto.RegisterRequest{ClientID: "s-dgram", Version: "v2.0.0"})
	var regResp proto.RegisterResponse
	regM := share.recv()
	_ = proto.DecodePayload(&regM, &regResp)

	help := dialTestStandalone(t, addr)
	help.send(proto.MsgJoinRequest, proto.JoinRequest{Code: regResp.Code, Version: "v2.0.0"})
	_ = help.recv()
	_ = share.recv() // SessionReady

	help.send(proto.MsgDeskReport, proto.DeskReport{ID: 9, Body: []byte("rep")})
	got := share.recv()
	if got.Type != proto.MsgDeskReport {
		t.Fatalf("期望收到转发的 MsgDeskReport，实际 %s", got.Type)
	}

	// 3. 单非 loopback IP 并发连接上限生效。
	for i := 0; i < standaloneMaxConnsPerIP; i++ {
		c := &standaloneConn{id: "ip-" + string(rune('a'+i)), remoteHost: "10.0.0.5", isLoopback: false}
		if !srv.registerActiveConn(c) {
			t.Fatalf("第 %d 条连接应允许", i+1)
		}
	}
	if srv.registerActiveConn(&standaloneConn{id: "ip-over", remoteHost: "10.0.0.5", isLoopback: false}) {
		t.Fatal("超过单 IP 连接上限应拒绝")
	}

	// 4. joinAttempts 满 256 个活跃 IP 后新 IP 必须 fail-closed 拒绝且不突破上限。
	now := time.Now()
	srv.mu.Lock()
	for i := 0; i < standaloneJoinLimitMaxHosts; i++ {
		srv.joinAttempts["10.1.0."+string(rune('0'+i/100))+string(rune('0'+(i/10)%10))+string(rune('0'+i%10))] = &standaloneJoinWindow{
			windowStart: now,
			attempts:    1,
		}
	}
	srv.mu.Unlock()
	extraConn := &standaloneConn{id: "lan-extra", remoteHost: "10.2.0.1", isLoopback: false}
	if !srv.handleJoin(extraConn, proto.JoinRequest{Code: "WRONG1234567"}) {
		t.Fatal("joinAttempts 满表时应拒绝新非 loopback IP 的 Join 并断开")
	}
	srv.mu.Lock()
	gotHosts := len(srv.joinAttempts)
	srv.mu.Unlock()
	if gotHosts > standaloneJoinLimitMaxHosts {
		t.Fatalf("joinAttempts 不应突破上限 %d，实际 %d", standaloneJoinLimitMaxHosts, gotHosts)
	}
}
