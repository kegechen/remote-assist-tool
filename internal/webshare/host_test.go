package webshare

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/agent"
	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/webclient"
)

// memoryRelay 在内存中模拟最小 relay：转发 share 与 help 之间的配对与工具消息。
type memoryRelay struct {
	mu      sync.Mutex
	code    string
	share   *Host
	help    *webclient.Client
	shareTr *memTransport
	helpTr  *memTransport

	onShareMsg func(msg proto.Message)
}

type memTransport struct {
	mu     sync.Mutex
	closed bool
	ch     chan string
}

func newMemTransport(onSend func(string)) *memTransport {
	m := &memTransport{ch: make(chan string, 256)}
	go func() {
		for msg := range m.ch {
			onSend(msg)
		}
	}()
	return m
}

func (m *memTransport) SendText(msg string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errors.New("transport closed")
	}
	m.ch <- msg
	return nil
}

func (m *memTransport) Close() error {
	m.mu.Lock()
	if !m.closed {
		m.closed = true
		close(m.ch)
	}
	m.mu.Unlock()
	return nil
}

func newMemoryRelay(code string) *memoryRelay {
	return &memoryRelay{code: code}
}

func (r *memoryRelay) attachShare(inv ToolInvoker, onEvent EventHandler) *Host {
	tr := newMemTransport(func(raw string) {
		r.fromShare(raw)
	})
	h := New(tr, inv, onEvent)
	r.mu.Lock()
	r.share = h
	r.shareTr = tr
	r.mu.Unlock()
	return h
}

func (r *memoryRelay) attachHelp(onEvent webclient.EventHandler) *webclient.Client {
	tr := newMemTransport(func(raw string) {
		r.fromHelp(raw)
	})
	c := webclient.New(tr, onEvent)
	r.mu.Lock()
	r.help = c
	r.helpTr = tr
	r.mu.Unlock()
	return c
}

func (r *memoryRelay) sendToShare(t proto.MessageType, payload any) {
	msg, _ := proto.NewMessage(t, payload)
	raw, _ := json.Marshal(msg)
	r.mu.Lock()
	s := r.share
	r.mu.Unlock()
	if s != nil {
		s.Feed(raw)
	}
}

func (r *memoryRelay) sendToHelp(t proto.MessageType, payload any) {
	msg, _ := proto.NewMessage(t, payload)
	raw, _ := json.Marshal(msg)
	r.mu.Lock()
	c := r.help
	r.mu.Unlock()
	if c != nil {
		c.Feed(raw)
	}
}

func (r *memoryRelay) fromShare(raw string) {
	var msg proto.Message
	if json.Unmarshal([]byte(raw), &msg) != nil {
		return
	}
	r.mu.Lock()
	cb := r.onShareMsg
	r.mu.Unlock()
	if cb != nil {
		cb(msg)
	}
	switch msg.Type {
	case proto.MsgRegisterRequest:
		r.sendToShare(proto.MsgRegisterResponse, &proto.RegisterResponse{
			Code:       r.code,
			ExpiresAt:  0,
			CodeSticky: true,
			ReuseToken: "tok-test-1",
		})
	case proto.MsgHeartbeat:
		r.sendToShare(proto.MsgHeartbeat, &proto.Heartbeat{Timestamp: time.Now().Unix()})
	case proto.MsgToolHelloAck, proto.MsgToolResp, proto.MsgToolStream:
		r.mu.Lock()
		c := r.help
		r.mu.Unlock()
		if c != nil {
			c.Feed([]byte(raw))
		}
	}
}

func (r *memoryRelay) fromHelp(raw string) {
	var msg proto.Message
	if json.Unmarshal([]byte(raw), &msg) != nil {
		return
	}
	switch msg.Type {
	case proto.MsgJoinRequest:
		var req proto.JoinRequest
		_ = proto.DecodePayload(&msg, &req)
		if !strings.EqualFold(req.Code, r.code) {
			r.sendToHelp(proto.MsgJoinResponse, &proto.JoinResponse{Success: false, Error: "invalid code"})
			return
		}
		r.sendToHelp(proto.MsgJoinResponse, &proto.JoinResponse{
			Success:     true,
			SessionID:   "sess-1",
			Code:        r.code,
			PeerHost:    "webshare@Chrome",
			PeerVersion: "test-webshare",
		})
		r.sendToShare(proto.MsgSessionReady, &proto.SessionReady{
			SessionID:   "sess-1",
			PeerHost:    req.Host,
			PeerVersion: req.Version,
		})
	case proto.MsgHeartbeat:
		r.sendToHelp(proto.MsgHeartbeat, &proto.Heartbeat{Timestamp: time.Now().Unix()})
	case proto.MsgToolHello, proto.MsgToolReq, proto.MsgToolCancel, proto.MsgDeskReport:
		r.mu.Lock()
		s := r.share
		r.mu.Unlock()
		if s != nil {
			s.Feed([]byte(raw))
		}
	}
}

func TestWebShareEndToEndWithWebClient(t *testing.T) {
	relay := newMemoryRelay("C2A4B6C8")

	var eventsMu sync.Mutex
	events := []string{}
	recordEvent := func(ev, _ string) {
		eventsMu.Lock()
		events = append(events, ev)
		eventsMu.Unlock()
	}

	invoker := ToolInvokerFunc(func(ctx context.Context, tool string, args json.RawMessage, sink agent.StreamSink) (json.RawMessage, error) {
		switch tool {
		case "screen_capture":
			return json.Marshal(map[string]any{
				"format":        "jpeg",
				"width":         640,
				"height":        360,
				"screen_width":  1280,
				"screen_height": 720,
				"displays":      1,
				"data":          []byte("fake-jpeg"),
				"seq":           1,
			})
		case "desktop_stream":
			_ = sink.Send("desktop", []byte("RATF-frame-1"))
			_ = sink.Send("desktop", []byte("RATF-frame-2"))
			<-ctx.Done()
			return nil, ctx.Err()
		case "list_dir":
			return json.Marshal(map[string]any{
				"entries": []map[string]any{
					{"name": "hello.txt", "kind": "file", "size": 5, "mtime": 1700000000},
				},
				"total": 1,
			})
		case "write_file":
			return json.Marshal(map[string]any{"bytes_written": 5})
		case "webrtc_signal":
			return json.Marshal(map[string]any{"ok": true, "sdp": "v=0\r\na=answer\r\n"})
		default:
			return nil, errors.New("unexpected tool: " + tool)
		}
	})

	share := relay.attachShare(invoker, recordEvent)
	defer share.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	reg, err := share.Start(ctx, StartRequest{
		Server: "wss://relay.test/ws",
		Host:   "webshare@Chrome Windows",
	})
	if err != nil {
		t.Fatalf("share.Start failed: %v", err)
	}
	if reg.Code != "C2A4B6C8" || !reg.CodeSticky {
		t.Fatalf("unexpected register result: %+v", reg)
	}

	help := relay.attachHelp(nil)
	defer help.Disconnect()

	connRes, err := help.Connect(ctx, webclient.ConnectRequest{
		Code:   "c2a4-b6c8", // 小写 + 连字符，测试规范化与 AEAD 密钥派生一致
		Server: "wss://relay.test/ws",
		Host:   "web@Edge Windows",
	})
	if err != nil {
		t.Fatalf("help.Connect failed: %v", err)
	}
	if !connRes.Connected || connRes.ProtoVersion != proto.ToolProtocolVersionV3 {
		t.Fatalf("unexpected connect result: %+v", connRes)
	}
	if !connRes.DesktopReadOnly {
		t.Fatalf("webshare 能力集不含 input，DesktopReadOnly 应为 true: %+v", connRes)
	}

	// 0. webrtc_signal 经已认证 E2EE 通道随时可用（无需先开屏幕/文件授权）
	rtcRaw, err := help.CallTool(ctx, "webrtc_signal", json.RawMessage(`{"action":"offer","sdp":"v=0\r\na=offer\r\n"}`))
	if err != nil {
		t.Fatalf("webrtc_signal failed: %v", err)
	}
	if !strings.Contains(string(rtcRaw), `a=answer`) {
		t.Fatalf("unexpected webrtc_signal result: %s", string(rtcRaw))
	}

	// 1. 默认未开启屏幕与文件时，调用必须被权限门控拒绝
	if _, err := help.CallTool(ctx, "screen_capture", json.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), "desktop_disabled") {
		t.Fatalf("expected desktop_disabled when screen off, got: %v", err)
	}
	if _, err := help.CallTool(ctx, "list_dir", json.RawMessage(`{"path":"."}`)); err == nil || !strings.Contains(err.Error(), "permission") {
		t.Fatalf("expected permission denied when files off, got: %v", err)
	}

	// 2. 开启屏幕共享 + 只读文件共享
	share.SetPolicy(SharePolicy{ScreenEnabled: true, FilesEnabled: true, AllowWrite: false})

	scRaw, err := help.CallTool(ctx, "screen_capture", json.RawMessage(`{"max_width":640}`))
	if err != nil {
		t.Fatalf("screen_capture failed: %v", err)
	}
	if !strings.Contains(string(scRaw), `"width":640`) {
		t.Fatalf("unexpected screen_capture result: %s", string(scRaw))
	}

	lsRaw, err := help.CallTool(ctx, "list_dir", json.RawMessage(`{"path":"."}`))
	if err != nil {
		t.Fatalf("list_dir failed: %v", err)
	}
	if !strings.Contains(string(lsRaw), "hello.txt") {
		t.Fatalf("unexpected list_dir result: %s", string(lsRaw))
	}

	// 3. 只读模式下 write_file 必须被拦截；开启 AllowWrite 后放行
	if _, err := help.CallTool(ctx, "write_file", json.RawMessage(`{"path":"a.txt","content":"aGVsbG8=","create":true}`)); err == nil || !strings.Contains(err.Error(), "只读") {
		t.Fatalf("expected read-only rejection for write_file, got: %v", err)
	}
	share.SetPolicy(SharePolicy{ScreenEnabled: true, FilesEnabled: true, AllowWrite: true})
	wrRaw, err := help.CallTool(ctx, "write_file", json.RawMessage(`{"path":"a.txt","content":"aGVsbG8=","create":true}`))
	if err != nil || !strings.Contains(string(wrRaw), `"bytes_written":5`) {
		t.Fatalf("write_file after AllowWrite failed: raw=%s err=%v", string(wrRaw), err)
	}

	// 4. 浏览器沙箱禁止的 OS 工具必须返回清晰结构化错误
	if _, err := help.CallTool(ctx, "input", json.RawMessage(`{"events":[{"type":"click"}]}`)); err == nil || !strings.Contains(err.Error(), "desktop_unsupported") {
		t.Fatalf("expected desktop_unsupported for input, got: %v", err)
	}
	if _, err := help.CallTool(ctx, "exec", json.RawMessage(`{"cmd":"whoami"}`)); err == nil || !strings.Contains(err.Error(), "exec_denied") {
		t.Fatalf("expected exec_denied for exec, got: %v", err)
	}

	// 5. 测试 desktop_stream 实时二进制帧推送与取消
	streamCtx, streamCancel := context.WithCancel(ctx)
	var frames [][]byte
	var framesMu sync.Mutex
	_, _ = help.CallToolStream(streamCtx, "desktop_stream", json.RawMessage(`{"stream":true}`), func(stream string, data []byte) {
		if stream != "desktop" {
			return
		}
		framesMu.Lock()
		frames = append(frames, append([]byte(nil), data...))
		if len(frames) >= 2 {
			streamCancel()
		}
		framesMu.Unlock()
	})
	framesMu.Lock()
	if len(frames) < 2 || string(frames[0]) != "RATF-frame-1" || string(frames[1]) != "RATF-frame-2" {
		t.Fatalf("unexpected desktop stream frames: %q", frames)
	}
	framesMu.Unlock()

	// 6. 模拟协助端断线：应触发 peer_left，但协助码仍保持 active 可供下一个协助端接入
	relay.sendToShare(proto.MsgError, &proto.ErrorMessage{
		Code:    proto.ErrCodePeerDisconnected,
		Message: "peer gone",
	})
	st := share.Status()
	if !st.Active || st.PeerJoined || st.Code != "C2A4B6C8" {
		t.Fatalf("unexpected status after peer disconnect: %+v", st)
	}

	eventsMu.Lock()
	joinedEvents := strings.Join(events, ",")
	eventsMu.Unlock()
	for _, want := range []string{"registered", "peer_joined", "desktop_notice", "peer_left"} {
		if !strings.Contains(joinedEvents, want) {
			t.Fatalf("expected event %q in %q", want, joinedEvents)
		}
	}
}

func TestWebShareDisableScreenCancelsActiveStream(t *testing.T) {
	relay := newMemoryRelay("C9Z8Y7X6")
	canceledCh := make(chan struct{}, 1)

	invoker := ToolInvokerFunc(func(ctx context.Context, tool string, _ json.RawMessage, sink agent.StreamSink) (json.RawMessage, error) {
		if tool == "desktop_stream" {
			_ = sink.Send("desktop", []byte("frame-0"))
			<-ctx.Done()
			canceledCh <- struct{}{}
			return nil, ctx.Err()
		}
		return nil, errors.New("unexpected")
	})

	share := relay.attachShare(invoker, nil)
	defer share.Stop()
	share.SetPolicy(SharePolicy{ScreenEnabled: true})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := share.Start(ctx, StartRequest{Server: "wss://relay.test/ws"}); err != nil {
		t.Fatalf("share.Start: %v", err)
	}
	help := relay.attachHelp(nil)
	defer help.Disconnect()
	if _, err := help.Connect(ctx, webclient.ConnectRequest{Code: "C9Z8Y7X6", Server: "wss://relay.test/ws"}); err != nil {
		t.Fatalf("help.Connect: %v", err)
	}

	gotFrame := make(chan struct{}, 1)
	go func() {
		_, _ = help.CallToolStream(ctx, "desktop_stream", json.RawMessage(`{"stream":true}`), func(stream string, data []byte) {
			if stream == "desktop" && len(data) > 0 {
				select {
				case gotFrame <- struct{}{}:
				default:
				}
			}
		})
	}()

	select {
	case <-gotFrame:
	case <-ctx.Done():
		t.Fatal("did not receive initial desktop frame")
	}

	// 用户在浏览器点击「停止屏幕共享」→ 正在运行的 desktop_stream 必须立即被取消
	share.SetPolicy(SharePolicy{ScreenEnabled: false})
	select {
	case <-canceledCh:
	case <-time.After(2 * time.Second):
		t.Fatal("active desktop_stream was not canceled when ScreenEnabled became false")
	}
}

func TestWebShareWebRTCSignalCanceledAndBounded(t *testing.T) {
	relay := newMemoryRelay("C5D6E7F8")
	startedCh := make(chan struct{}, 2)
	canceledCh := make(chan struct{}, 2)

	invoker := ToolInvokerFunc(func(ctx context.Context, tool string, _ json.RawMessage, _ agent.StreamSink) (json.RawMessage, error) {
		if tool == "webrtc_signal" {
			startedCh <- struct{}{}
			<-ctx.Done()
			canceledCh <- struct{}{}
			return nil, ctx.Err()
		}
		return nil, errors.New("unexpected")
	})

	share := relay.attachShare(invoker, nil)
	defer share.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := share.Start(ctx, StartRequest{Server: "wss://relay.test/ws"}); err != nil {
		t.Fatalf("share.Start: %v", err)
	}
	help := relay.attachHelp(nil)
	defer help.Disconnect()
	if _, err := help.Connect(ctx, webclient.ConnectRequest{Code: "C5D6E7F8", Server: "wss://relay.test/ws"}); err != nil {
		t.Fatalf("help.Connect: %v", err)
	}

	// 1. 超过 64 KiB 的异常 payload 应直接拒绝
	huge := `{"action":"offer","sdp":"` + strings.Repeat("a", 65*1024) + `"}`
	if _, err := help.CallTool(ctx, "webrtc_signal", json.RawMessage(huge)); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("expected payload too large error, got: %v", err)
	}

	// 2. 在途 webrtc_signal 在对端断开时应被立即取消
	go func() {
		_, _ = help.CallTool(ctx, "webrtc_signal", json.RawMessage(`{"action":"offer","sdp":"v=0\r\n"}`))
	}()
	select {
	case <-startedCh:
	case <-ctx.Done():
		t.Fatal("webrtc_signal did not start")
	}
	relay.sendToShare(proto.MsgError, &proto.ErrorMessage{
		Code:    proto.ErrCodePeerDisconnected,
		Message: "peer gone",
	})
	select {
	case <-canceledCh:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight webrtc_signal was not canceled on peer disconnect")
	}

	// 3. 底层传输断开（OnTransportClosed）同样应安全取消在途 webrtc_signal 且不触发锁异常
	help2 := relay.attachHelp(nil)
	defer help2.Disconnect()
	if _, err := help2.Connect(ctx, webclient.ConnectRequest{Code: "C5D6E7F8", Server: "wss://relay.test/ws"}); err != nil {
		t.Fatalf("help2.Connect: %v", err)
	}
	go func() {
		_, _ = help2.CallTool(ctx, "webrtc_signal", json.RawMessage(`{"action":"offer","sdp":"v=0\r\n"}`))
	}()
	select {
	case <-startedCh:
	case <-ctx.Done():
		t.Fatal("second webrtc_signal did not start")
	}
	share.OnTransportClosed("test transport closed")
	select {
	case <-canceledCh:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight webrtc_signal was not canceled on OnTransportClosed")
	}
}

func TestWebShareP2PStatusReporting(t *testing.T) {
	relay := newMemoryRelay("C7P2P888")

	// 非阻塞收集器：避免 fromShare 单协程在慢调度下因 channel 写满死锁。
	var recMu sync.Mutex
	var p2pConns []proto.P2PConnected
	var hbAlives []bool
	notifyCh := make(chan struct{}, 1)
	signal := func() {
		select {
		case notifyCh <- struct{}{}:
		default:
		}
	}
	relay.onShareMsg = func(msg proto.Message) {
		switch msg.Type {
		case proto.MsgP2PConnected:
			var p proto.P2PConnected
			if proto.DecodePayload(&msg, &p) == nil {
				recMu.Lock()
				p2pConns = append(p2pConns, p)
				recMu.Unlock()
				signal()
			}
		case proto.MsgHeartbeat:
			var hb proto.Heartbeat
			if proto.DecodePayload(&msg, &hb) == nil && hb.P2PAlive != nil {
				recMu.Lock()
				hbAlives = append(hbAlives, *hb.P2PAlive)
				recMu.Unlock()
				signal()
			}
		}
	}

	waitP2PConn := func(wantIdx int) proto.P2PConnected {
		t.Helper()
		deadline := time.After(2 * time.Second)
		for {
			recMu.Lock()
			if len(p2pConns) > wantIdx {
				got := p2pConns[wantIdx]
				recMu.Unlock()
				return got
			}
			recMu.Unlock()
			select {
			case <-notifyCh:
			case <-deadline:
				t.Fatalf("timed out waiting for MsgP2PConnected #%d", wantIdx+1)
			}
		}
	}

	hbSnapshotLen := func() int {
		recMu.Lock()
		defer recMu.Unlock()
		return len(hbAlives)
	}

	waitHBSince := func(fromIdx int, want bool, minCount int) {
		t.Helper()
		deadline := time.After(2 * time.Second)
		for {
			recMu.Lock()
			cnt := 0
			for i := fromIdx; i < len(hbAlives); i++ {
				if hbAlives[i] == want {
					cnt++
				}
			}
			recMu.Unlock()
			if cnt >= minCount {
				return
			}
			select {
			case <-notifyCh:
			case <-deadline:
				t.Fatalf("timed out waiting for %d heartbeats with P2PAlive=%v from idx %d (got %d)", minCount, want, fromIdx, cnt)
			}
		}
	}

	share := relay.attachShare(nil, nil)
	share.hbPeriod = 80 * time.Millisecond
	defer share.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := share.Start(ctx, StartRequest{Server: "wss://relay.test/ws"}); err != nil {
		t.Fatalf("share.Start: %v", err)
	}

	// 1. 尚无协助端接入时，上报 P2P=true 应被忽略，不得误发 p2p_connected
	share.SetP2PStatus(true, proto.P2PPathDirect, 0)
	if st := share.Status(); st.P2PAlive || st.P2PPath != "" {
		t.Fatalf("expected P2P off before peer join, got: %+v", st)
	}
	time.Sleep(40 * time.Millisecond)
	recMu.Lock()
	if len(p2pConns) != 0 {
		t.Fatalf("unexpected MsgP2PConnected before peer join: %+v", p2pConns)
	}
	recMu.Unlock()

	// 2. 协助端 A 接入后，上报 WebRTC 直连：应发送 MsgP2PConnected(direct) 且心跳携带 p2p_alive=true
	help := relay.attachHelp(nil)
	defer help.Disconnect()
	if _, err := help.Connect(ctx, webclient.ConnectRequest{Code: "C7P2P888", Server: "wss://relay.test/ws"}); err != nil {
		t.Fatalf("help.Connect: %v", err)
	}
	gen1 := share.Status().PeerGen
	if gen1 == 0 {
		t.Fatalf("expected non-zero PeerGen after peer join")
	}

	// 错配的 peerGen 应被安全忽略
	share.SetP2PStatus(true, proto.P2PPathDirect, gen1+99)
	if st := share.Status(); st.P2PAlive {
		t.Fatalf("mismatched peerGen should be ignored, got: %+v", st)
	}

	// 正确 peerGen 建立直连
	hbFrom := hbSnapshotLen()
	share.SetP2PStatus(true, proto.P2PPathDirect, gen1)
	got1 := waitP2PConn(0)
	if got1.SessionID != "sess-1" || got1.Path != proto.P2PPathDirect {
		t.Fatalf("unexpected MsgP2PConnected payload: %+v", got1)
	}
	waitHBSince(hbFrom, true, 2)
	if st := share.Status(); !st.P2PAlive || st.P2PPath != proto.P2PPathDirect {
		t.Fatalf("unexpected status while P2P active: %+v", st)
	}

	// 3. 模拟 WebRTC 断开回退中继：立即上报 p2p_alive=false
	hbFrom = hbSnapshotLen()
	share.SetP2PStatus(false, "", gen1)
	waitHBSince(hbFrom, false, 1)
	if st := share.Status(); st.P2PAlive || st.P2PPath != "" {
		t.Fatalf("expected P2P cleared after disconnect, got: %+v", st)
	}

	// 4. 再次直连后协助端离场（ErrCodePeerDisconnected）：自动清零并立即发送 p2p_alive=false
	share.SetP2PStatus(true, proto.P2PPathDirect, gen1)
	_ = waitP2PConn(1)
	hbFrom = hbSnapshotLen()
	relay.sendToShare(proto.MsgError, &proto.ErrorMessage{
		Code:    proto.ErrCodePeerDisconnected,
		Message: "peer gone",
	})
	waitHBSince(hbFrom, false, 1)
	if st := share.Status(); st.P2PAlive || st.P2PPath != "" || st.PeerJoined {
		t.Fatalf("expected P2P cleared on peer disconnect, got: %+v", st)
	}

	// 5. 同协助码（相同 SessionID="sess-1"）下 MsgSessionReady 换代：
	//    ① 先在 gen2 建立直连，随后直接收到新 MsgSessionReady(sess-1) 进入 gen3；
	//    ② 换代应自动清空 P2PAlive 并立即补发 p2p_alive=false；
	//    ③ 旧代 gen2 迟到的 SetP2PStatus(true) 必须被拦截，新代 gen3 的上报才生效。
	relay.sendToShare(proto.MsgSessionReady, &proto.SessionReady{
		SessionID:   "sess-1",
		PeerHost:    "help-2",
		PeerVersion: "v2",
	})
	gen2 := share.Status().PeerGen
	if gen2 <= gen1 {
		t.Fatalf("expected PeerGen to advance: gen1=%d gen2=%d", gen1, gen2)
	}
	share.SetP2PStatus(true, proto.P2PPathDirect, gen2)
	_ = waitP2PConn(2)

	hbFrom = hbSnapshotLen()
	relay.sendToShare(proto.MsgSessionReady, &proto.SessionReady{
		SessionID:   "sess-1", // Relay 中同一协助码换协助端时 SessionID 保持不变
		PeerHost:    "help-3",
		PeerVersion: "v3",
	})
	waitHBSince(hbFrom, false, 1)
	st3 := share.Status()
	if st3.P2PAlive || st3.P2PPath != "" || st3.PeerGen <= gen2 {
		t.Fatalf("expected P2P cleared and PeerGen advanced on replacement: %+v", st3)
	}

	// 旧代 gen2 迟到上报不得污染新代 gen3
	share.SetP2PStatus(true, proto.P2PPathDirect, gen2)
	if st := share.Status(); st.P2PAlive {
		t.Fatalf("stale peerGen %d polluted replacement peerGen %d: %+v", gen2, st3.PeerGen, st)
	}

	// 新代 gen3 上报生效，且旧代 gen2 的 false 不会误清 gen3
	share.SetP2PStatus(true, proto.P2PPathDirect, st3.PeerGen)
	got3 := waitP2PConn(3)
	if got3.SessionID != "sess-1" || got3.Path != proto.P2PPathDirect {
		t.Fatalf("unexpected MsgP2PConnected for gen3: %+v", got3)
	}
	share.SetP2PStatus(false, "", gen2)
	if st := share.Status(); !st.P2PAlive || st.P2PPath != proto.P2PPathDirect {
		t.Fatalf("stale false from gen2 cleared gen3: %+v", st)
	}
}
