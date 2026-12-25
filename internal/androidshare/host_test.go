package androidshare

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/agent/tools"
	"github.com/remote-assist/tool/internal/directory"
	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/webclient"
)

type memHelpTransport struct {
	mu     sync.Mutex
	closed bool
	ch     chan string
}

func newMemHelpTransport(onSend func(string)) *memHelpTransport {
	m := &memHelpTransport{ch: make(chan string, 256)}
	go func() {
		for s := range m.ch {
			onSend(s)
		}
	}()
	return m
}

func (m *memHelpTransport) SendText(s string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errors.New("closed")
	}
	m.ch <- s
	return nil
}

func (m *memHelpTransport) Close() error {
	m.mu.Lock()
	if !m.closed {
		m.closed = true
		close(m.ch)
	}
	m.mu.Unlock()
	return nil
}

type memRelayConn struct {
	mu     sync.Mutex
	closed bool
	inCh   chan *proto.Message
	onSend func(*proto.Message)
}

func newMemRelayConn(onSend func(*proto.Message)) *memRelayConn {
	return &memRelayConn{
		inCh:   make(chan *proto.Message, 128),
		onSend: onSend,
	}
}

func (m *memRelayConn) SendMessage(msgType proto.MessageType, payload interface{}) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return io.EOF
	}
	m.mu.Unlock()
	msg, err := proto.NewMessage(msgType, payload)
	if err != nil {
		return err
	}
	if m.onSend != nil {
		m.onSend(msg)
	}
	return nil
}

func (m *memRelayConn) ReadMessage() (*proto.Message, error) {
	msg, ok := <-m.inCh
	if !ok {
		return nil, io.EOF
	}
	return msg, nil
}

func (m *memRelayConn) SetReadDeadline(time.Time)        {}
func (m *memRelayConn) StartHeartbeatLoop(time.Duration) {}
func (m *memRelayConn) TransportName() string            { return "mem" }
func (m *memRelayConn) ServerAddr() string               { return "127.0.0.1:8443" }
func (m *memRelayConn) NodeLabel() string                { return "C·test" }
func (m *memRelayConn) SendDatagram([]byte) error        { return errors.New("unsupported") }
func (m *memRelayConn) SupportsDatagram() bool           { return false }

func (m *memRelayConn) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.closed {
		m.closed = true
		close(m.inCh)
	}
}

func (m *memRelayConn) pushRaw(msg *proto.Message) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.closed {
		m.inCh <- msg
	}
}

func (m *memRelayConn) pushIn(t proto.MessageType, payload interface{}) {
	msg, err := proto.NewMessage(t, payload)
	if err != nil {
		panic(err)
	}
	m.pushRaw(msg)
}

type fakeCallbacks struct {
	mu           sync.Mutex
	events       []string
	streamActive bool
	lastCodec    string
	lastFPS      int
	keyframeReqs int
	lastInput    string
	captureJPEG  []byte
}

func (f *fakeCallbacks) OnEvent(name, data string) {
	f.mu.Lock()
	f.events = append(f.events, name+":"+data)
	f.mu.Unlock()
}

func (f *fakeCallbacks) OnDesktopStreamControl(active bool, fps, maxWidth, quality int, codec string) {
	f.mu.Lock()
	f.streamActive = active
	if active {
		f.lastCodec = codec
		f.lastFPS = fps
	}
	f.mu.Unlock()
}

func (f *fakeCallbacks) OnRequestKeyframe() {
	f.mu.Lock()
	f.keyframeReqs++
	f.mu.Unlock()
}

func (f *fakeCallbacks) OnScreenCapture(maxWidth, quality int) (*ScreenCaptureFrame, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &ScreenCaptureFrame{
		JPEG:    append([]byte(nil), f.captureJPEG...),
		Width:   540,
		Height:  1200,
		ScreenW: 1080,
		ScreenH: 2400,
	}, nil
}

func (f *fakeCallbacks) OnDesktopInput(eventsJSON string, screenW, screenH int) (int, error) {
	f.mu.Lock()
	f.lastInput = eventsJSON
	f.mu.Unlock()
	var evs []tools.InputEvent
	if err := json.Unmarshal([]byte(eventsJSON), &evs); err != nil {
		return 0, err
	}
	return len(evs), nil
}

func TestAndroidShareWithWebClientE2E(t *testing.T) {
	rootDir := t.TempDir()
	dataDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootDir, "hello.txt"), []byte("android-ok"), 0o644); err != nil {
		t.Fatal(err)
	}

	const code = "C2A4B6C8"
	var help *webclient.Client
	var shareConn *memRelayConn

	shareConn = newMemRelayConn(func(msg *proto.Message) {
		switch msg.Type {
		case proto.MsgRegisterRequest:
			shareConn.pushIn(proto.MsgRegisterResponse, &proto.RegisterResponse{
				Code:       code,
				ReuseToken: "tok-1",
				CodeSticky: true,
			})
		case proto.MsgHeartbeat:
			shareConn.pushIn(proto.MsgHeartbeat, &proto.Heartbeat{Timestamp: time.Now().Unix()})
		case proto.MsgToolHelloAck, proto.MsgToolResp, proto.MsgToolStream:
			if help != nil {
				raw, _ := json.Marshal(msg)
				help.Feed(raw)
			}
		}
	})

	helpTr := newMemHelpTransport(func(raw string) {
		var msg proto.Message
		if json.Unmarshal([]byte(raw), &msg) != nil {
			return
		}
		switch msg.Type {
		case proto.MsgJoinRequest:
			resp, _ := proto.NewMessage(proto.MsgJoinResponse, &proto.JoinResponse{
				Success:     true,
				SessionID:   "sess-1",
				Code:        code,
				PeerHost:    "android@TestPhone",
				PeerVersion: "test-android",
			})
			b, _ := json.Marshal(resp)
			help.Feed(b)
			shareConn.pushIn(proto.MsgSessionReady, &proto.SessionReady{
				SessionID:   "sess-1",
				PeerHost:    "help@Browser",
				PeerVersion: "test-web",
			})
		case proto.MsgToolHello, proto.MsgToolReq, proto.MsgToolCancel, proto.MsgDeskReport:
			cp := msg
			shareConn.pushRaw(&cp)
		}
	})
	help = webclient.New(helpTr, nil)
	defer help.Disconnect()

	cb := &fakeCallbacks{captureJPEG: []byte{0xFF, 0xD8, 0xFF, 0xD9}}
	host := NewHost(Config{
		ServerAddr: "127.0.0.1:8443",
		HostName:   "android@TestPhone",
		DataDir:    dataDir,
		FileRoot:   rootDir,
		Policy: Policy{
			ScreenEnabled:  true,
			ControlEnabled: true,
			FilesEnabled:   true,
			AllowWrite:     false,
			ExecEnabled:    false,
		},
	}, cb, func(ctx context.Context, cfg Config) (RelayConn, error) {
		return shareConn, nil
	})

	if err := host.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer host.Stop()

	// 等待注册完成
	regDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(regDeadline) {
		if host.Status().Code == code {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if host.Status().Code != code {
		t.Fatalf("expected registered code %s, got %q", code, host.Status().Code)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := help.Connect(ctx, webclient.ConnectRequest{Code: code, Server: "127.0.0.1:8443"}); err != nil {
		t.Fatalf("webclient Connect failed: %v", err)
	}

	mustJSON := func(v any) json.RawMessage {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	// 1. list_dir 支持 "/"、"."、"/sdcard"、绝对路径，并拒绝 "/../" 越权
	for _, p := range []string{"/", ".", "/sdcard", rootDir} {
		listRaw, err := help.CallTool(ctx, "list_dir", mustJSON(map[string]any{"path": p}))
		if err != nil || !strings.Contains(string(listRaw), "hello.txt") {
			t.Fatalf("list_dir(%q) failed: err=%v raw=%s", p, err, string(listRaw))
		}
	}
	readRaw, err := help.CallTool(ctx, "read_file", mustJSON(map[string]any{"path": "/hello.txt"}))
	if err != nil || !strings.Contains(string(readRaw), "YW5kcm9pZC1vaw==") {
		t.Fatalf("read_file(\"/hello.txt\") failed: err=%v raw=%s", err, string(readRaw))
	}
	if _, err := help.CallTool(ctx, "list_dir", mustJSON(map[string]any{"path": "/../../etc"})); err == nil || !strings.Contains(err.Error(), "path_outside_root") {
		t.Fatalf("expected path_outside_root for traversal, got err=%v", err)
	}

	// 2. write_file 在只读模式下被拒且错误码为 permission_denied
	if _, err := help.CallTool(ctx, "write_file", mustJSON(map[string]any{
		"path":    filepath.Join(rootDir, "new.txt"),
		"content": "hi",
	})); err == nil || !strings.Contains(err.Error(), "permission_denied") {
		t.Fatalf("expected permission_denied in readonly mode, got err=%v", err)
	}

	// 3. screen_capture 返回模拟 JPEG
	capRaw, err := help.CallTool(ctx, "screen_capture", mustJSON(map[string]any{"max_width": 720, "quality": 70}))
	if err != nil || !strings.Contains(string(capRaw), `"format":"jpeg"`) {
		t.Fatalf("screen_capture failed: err=%v raw=%s", err, string(capRaw))
	}

	// 4. input 正常转发 + 拒绝越界坐标与超长文本
	inRaw, err := help.CallTool(ctx, "input", mustJSON(map[string]any{
		"events": []map[string]any{{"type": "click", "x": 0.5, "y": 0.5}},
	}))
	if err != nil || !strings.Contains(string(inRaw), `"applied":1`) {
		t.Fatalf("input failed: err=%v raw=%s", err, string(inRaw))
	}
	if _, err := help.CallTool(ctx, "input", mustJSON(map[string]any{
		"events": []map[string]any{{"type": "click", "x": 1.5, "y": 0.5}},
	})); err == nil {
		t.Fatal("expected out-of-range input coordinate rejected")
	}
	if _, err := help.CallTool(ctx, "input", mustJSON(map[string]any{
		"events": []map[string]any{{"type": "text", "text": strings.Repeat("a", maxDesktopTextBytes+1)}},
	})); err == nil {
		t.Fatal("expected oversized text input rejected")
	}

	// 5. desktop_stream 支持标准 codecs + max_fps 协商（先 JPEG，再并发替换为 H.264 应自动取消旧流）
	stream1Done := make(chan error, 1)
	go func() {
		_, err := help.CallToolStream(ctx, "desktop_stream", mustJSON(map[string]any{
			"max_fps": 15,
			"codecs":  []string{"jpeg"},
		}), func(_ string, _ []byte) {})
		stream1Done <- err
	}()

	waitCodec := func(want string, wantFPS int) {
		t.Helper()
		dl := time.Now().Add(2 * time.Second)
		for time.Now().Before(dl) {
			cb.mu.Lock()
			ok := cb.streamActive && cb.lastCodec == want && cb.lastFPS == wantFPS
			cb.mu.Unlock()
			if ok {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for stream codec=%s fps=%d", want, wantFPS)
	}
	waitCodec("jpeg", 15)

	// 启动第二条 H.265 流，验证旧流立即退出、优先协商 h265 且可推送 H.265 RATF 帧
	frameCh := make(chan []byte, 4)
	stream2Done := make(chan error, 1)
	go func() {
		_, err := help.CallToolStream(ctx, "desktop_stream", mustJSON(map[string]any{
			"max_fps": 45,
			"codecs":  []string{"h265", "h264", "jpeg"},
		}), func(_ string, data []byte) {
			cp := append([]byte(nil), data...)
			select {
			case frameCh <- cp:
			default:
			}
		})
		stream2Done <- err
	}()

	select {
	case <-stream1Done:
	case <-time.After(2 * time.Second):
		t.Fatal("expected superseded desktop_stream #1 to exit promptly")
	}
	waitCodec("h265", 30)

	if !host.PushDesktopFrame(tools.DesktopCodecH265, tools.DesktopFlagKeyframe, 540, 1200, 1080, 2400, []byte{0, 0, 0, 1, 0x26, 0x01}) {
		t.Fatalf("PushDesktopFrame returned false while stream #2 active")
	}

	select {
	case pkt := <-frameCh:
		hdr, payload, err := tools.DecodeDesktopFrame(pkt)
		if err != nil {
			t.Fatalf("DecodeDesktopFrame failed: %v", err)
		}
		if hdr.Codec != tools.DesktopCodecH265 || len(payload) != 6 {
			t.Fatalf("unexpected decoded frame: %+v len=%d", hdr, len(payload))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for desktop_stream RATF frame")
	}

	// 6. 关闭 ControlEnabled 应拒绝 input 但不断开看屏
	p := host.Policy()
	p.ControlEnabled = false
	host.SetPolicy(p)
	if _, err := help.CallTool(ctx, "input", mustJSON(map[string]any{
		"events": []map[string]any{{"type": "click", "x": 0.5, "y": 0.5}},
	})); err == nil || !strings.Contains(err.Error(), "desktop_readonly") {
		t.Fatalf("expected desktop_readonly when ControlEnabled=false, got err=%v", err)
	}

	// 7. 关闭 ScreenEnabled 应立即取消在途 desktop_stream #2
	p.ScreenEnabled = false
	host.SetPolicy(p)
	select {
	case <-stream2Done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for desktop_stream cancellation after SetPolicy")
	}
}

type bitrateProbeCallbacks struct {
	mu       sync.Mutex
	keyReqs  int
	bitrates []int
}

func (b *bitrateProbeCallbacks) OnEvent(string, string)                            {}
func (b *bitrateProbeCallbacks) OnDesktopStreamControl(bool, int, int, int, string) {}
func (b *bitrateProbeCallbacks) OnRequestKeyframe() {
	b.mu.Lock()
	b.keyReqs++
	b.mu.Unlock()
}
func (b *bitrateProbeCallbacks) OnSetVideoBitrate(bps int) {
	b.mu.Lock()
	b.bitrates = append(b.bitrates, bps)
	b.mu.Unlock()
}
func (b *bitrateProbeCallbacks) OnScreenCapture(int, int) (*ScreenCaptureFrame, error) {
	return nil, errors.New("unused")
}
func (b *bitrateProbeCallbacks) OnDesktopInput(string, int, int) (int, error) {
	return 0, nil
}

func TestPushDesktopFrameReferenceChainAndKeyframeRateLimit(t *testing.T) {
	cb := &bitrateProbeCallbacks{}
	h := NewHost(Config{Policy: Policy{ScreenEnabled: true}}, cb, nil)
	st := &activeDesktopStream{
		gen: 1,
		ch:  make(chan desktopFrameItem, 4),
	}
	h.streamMu.Lock()
	h.activeStream = st
	h.streamMu.Unlock()

	// 先填满 4 个槽位（1 个 IDR + 3 个 P 帧）
	if !h.PushDesktopFrame(tools.DesktopCodecH265, tools.DesktopFlagKeyframe, 640, 1440, 1200, 2670, []byte{1}) {
		t.Fatal("expected keyframe push to succeed")
	}
	for i := 0; i < 3; i++ {
		if !h.PushDesktopFrame(tools.DesktopCodecH265, 0, 640, 1440, 1200, 2670, []byte{byte(i + 2)}) {
			t.Fatalf("expected P-frame #%d push to succeed", i)
		}
	}

	// 队列已满后再塞入 5 个 P 帧：全部丢弃（不破坏前面已入队 P 帧），且只触发 1 次限频 OnRequestKeyframe
	for i := 0; i < 5; i++ {
		if h.PushDesktopFrame(tools.DesktopCodecH265, 0, 640, 1440, 1200, 2670, []byte{0x99}) {
			t.Fatalf("expected P-frame #%d to be dropped when full", i)
		}
	}
	cb.mu.Lock()
	reqs := cb.keyReqs
	cb.mu.Unlock()
	if reqs != 1 {
		t.Fatalf("expected rate-limited single keyframe request, got %d", reqs)
	}

	// 即使消费掉 1 帧腾出空位，处于 awaitingKeyframe 时仍必须丢弃断裂的 P 帧
	<-st.ch
	if h.PushDesktopFrame(tools.DesktopCodecH265, 0, 640, 1440, 1200, 2670, []byte{0xaa}) {
		t.Fatal("expected P-frame to be dropped while awaitingKeyframe")
	}

	// 收到新 IDR 关键帧时立刻清除 awaitingKeyframe 并排空旧帧直接入队
	if !h.PushDesktopFrame(tools.DesktopCodecH265, tools.DesktopFlagKeyframe, 640, 1440, 1200, 2670, []byte{0x77}) {
		t.Fatal("expected fresh keyframe to succeed")
	}
	// 新关键帧之后的 P 帧恢复正常入队
	if !h.PushDesktopFrame(tools.DesktopCodecH265, 0, 640, 1440, 1200, 2670, []byte{0x88}) {
		t.Fatal("expected P-frame after fresh keyframe to succeed")
	}
}

func TestExtractActiveCandidatesHonorsWeightAndDefaultPrefix(t *testing.T) {
	v := &directory.Verified{
		Policy:        directory.PolicyPreferDefault,
		DefaultPrefix: "B",
		Nodes: []directory.Node{
			{NodeCert: directory.NodeCert{Prefix: "C", Name: "aliyun-sg", TCP: []string{"8.222.226.20:8443"}}, Status: directory.StatusActive, Weight: 60},
			{NodeCert: directory.NodeCert{Prefix: "B", Name: "windows-cn", TCP: []string{"113.44.139.100:8443"}}, Status: directory.StatusActive, Weight: 100},
			{NodeCert: directory.NodeCert{Prefix: "D", Name: "disabled", TCP: []string{"1.2.3.4:8443"}}, Status: directory.StatusDisabled, Weight: 100},
			{NodeCert: directory.NodeCert{Prefix: "W", Name: "wh-public", TCP: []string{"8.162.4.2:8443"}}, Status: directory.StatusActive, Weight: 80},
		},
	}
	cands := extractActiveCandidates(v)
	if len(cands) != 3 {
		t.Fatalf("expected 3 active candidates, got %d: %+v", len(cands), cands)
	}
	if cands[0].Addr != "113.44.139.100:8443" || cands[0].Delay != 0 {
		t.Fatalf("expected default node B first with 0 delay, got %+v", cands[0])
	}
	if cands[1].Delay < 250*time.Millisecond || cands[2].Delay < 250*time.Millisecond {
		t.Fatalf("expected non-default nodes staggered >=250ms under prefer-default, got %+v", cands)
	}
}

func TestHandleToolHelloAdvertisesInputOnlyWhenControlEnabled(t *testing.T) {
	check := func(controlEnabled bool) bool {
		t.Helper()
		var gotAck proto.HelloAck
		var got bool
		conn := newMemRelayConn(func(msg *proto.Message) {
			if msg.Type == proto.MsgToolHelloAck {
				_ = proto.DecodePayload(msg, &gotAck)
				got = true
			}
		})
		defer conn.Close()

		h := NewHost(Config{
			DataDir:  t.TempDir(),
			FileRoot: t.TempDir(),
			Policy: Policy{
				ScreenEnabled:  true,
				ControlEnabled: controlEnabled,
			},
		}, &fakeCallbacks{}, nil)
		h.mu.Lock()
		h.code = "B2C4D6E8"
		h.mu.Unlock()
		defer h.stopDaemon()

		hello := proto.NewHello("")
		helloMsg, err := proto.NewMessage(proto.MsgToolHello, &hello)
		if err != nil {
			t.Fatalf("build hello msg: %v", err)
		}
		if _, err := h.handleToolHello(context.Background(), conn, helloMsg); err != nil {
			t.Fatalf("handleToolHello(control=%v): %v", controlEnabled, err)
		}
		if !got || !gotAck.Accept {
			t.Fatalf("expected accepted HelloAck, got=%v ack=%+v", got, gotAck)
		}
		return proto.HasCapability(gotAck.Capabilities, "input")
	}

	if check(false) {
		t.Fatal("ControlEnabled=false 时 HelloAck 不得通告 input 能力")
	}
	if !check(true) {
		t.Fatal("ControlEnabled=true 时 HelloAck 应通告 input 能力")
	}
}
