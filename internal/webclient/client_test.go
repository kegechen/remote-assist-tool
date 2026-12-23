package webclient

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/proto"
)

type memTransport struct {
	mu     sync.Mutex
	closed bool
	onSend func(msg string)
}

func (m *memTransport) SendText(msg string) error {
	m.mu.Lock()
	closed := m.closed
	cb := m.onSend
	m.mu.Unlock()
	if closed {
		return errors.New("closed")
	}
	if cb != nil {
		cb(msg)
	}
	return nil
}

func (m *memTransport) Close() error {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	return nil
}

func TestWebClientConnectStreamAndPeerDrop(t *testing.T) {
	const assistCode = "ABCDEFGH12"

	var cli *Client
	var sess proto.Session
	events := make(chan string, 16)

	tr := &memTransport{}
	cli = New(tr, func(event, _ string) {
		events <- event
	})
	cli.hbPeriod = 50 * time.Millisecond

	tr.onSend = func(raw string) {
		var m proto.Message
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Errorf("bad outbound json: %v", err)
			return
		}
		switch m.Type {
		case proto.MsgJoinRequest:
			p, _ := json.Marshal(proto.JoinResponse{
				Success:     true,
				SessionID:   "sess-1",
				PeerVersion: "v1.6.0",
				PeerHost:    "alice@box linux amd64",
				Code:        assistCode,
			})
			out, _ := json.Marshal(proto.Message{Type: proto.MsgJoinResponse, Payload: p})
			go cli.Feed(out)

		case proto.MsgToolHello:
			var h proto.Hello
			_ = proto.DecodePayload(&m, &h)
			if proto.HasCapability(h.Capabilities, proto.CapDeskDatagram) {
				t.Errorf("WSS 模式不应声明 CapDeskDatagram")
			}
			if !proto.HasCapability(h.Capabilities, proto.CapDeskCursor) {
				t.Errorf("应声明 CapDeskCursor")
			}
			ack := proto.HelloAck{
				Version:      proto.ToolProtocolVersionV3,
				Versions:     proto.SupportedToolVersions,
				Capabilities: proto.ToolCapabilitiesFor(false),
				NonceB64:     "share-nonce-xyz",
				Accept:       true,
			}
			sess = proto.Session{
				Key:         proto.DeriveSessionKey(assistCode, ack.NonceB64, h.NonceB64, proto.ToolProtocolVersionV3),
				Version:     proto.ToolProtocolVersionV3,
				StreamLanes: proto.HasCapability(h.Capabilities, proto.CapStreamLanes),
			}
			p, _ := json.Marshal(ack)
			out, _ := json.Marshal(proto.Message{Type: proto.MsgToolHelloAck, Payload: p})
			go cli.Feed(out)

		case proto.MsgToolReq:
			var req proto.ToolReq
			_ = proto.DecodePayload(&m, &req)
			if _, err := proto.AEADOpenJSON(&sess.Key, req.ArgsJSON, sess.ReqAAD(req.ID, req.Tool, req.DeadlineMs)); err != nil {
				t.Errorf("share decrypt failed: %v", err)
				return
			}
			go func() {
				if req.Tool == "desktop_stream" {
					for i := uint32(0); i < 2; i++ {
						frame := append([]byte("RATF"), byte(i))
						ct, _ := proto.AEADSeal(&sess.Key, frame, sess.StreamAAD(req.ID, i, "desktop", false, 0, nil, nil))
						cp, _ := json.Marshal(proto.StreamChunk{ID: req.ID, Seq: i, Stream: "desktop", Data: ct})
						cm, _ := json.Marshal(proto.Message{Type: proto.MsgToolStream, Payload: cp})
						cli.Feed(cm)
					}
					lanes := []uint8{0}
					laneEnds := []uint32{2}
					finCT, _ := proto.AEADSeal(&sess.Key, []byte{}, sess.StreamAAD(req.ID, 2, "desktop", true, 0, lanes, laneEnds))
					fp, _ := json.Marshal(proto.StreamChunk{ID: req.ID, Seq: 2, Stream: "desktop", Data: finCT, Fin: true, Lanes: lanes, LaneEnds: laneEnds})
					fm, _ := json.Marshal(proto.Message{Type: proto.MsgToolStream, Payload: fp})
					cli.Feed(fm)
				}
				respCT, _ := proto.AEADSealJSON(&sess.Key, []byte(`{"ok":true}`), sess.RespAAD(req.ID, true, "", ""))
				rp, _ := json.Marshal(proto.ToolResp{ID: req.ID, OK: true, ResultJSON: respCT})
				rm, _ := json.Marshal(proto.Message{Type: proto.MsgToolResp, Payload: rp})
				cli.Feed(rm)
			}()
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := cli.Connect(ctx, ConnectRequest{Code: "abcd-efgh-12", Server: "relay.local:8443"})
	if err != nil {
		t.Fatalf("Connect failed: %v", err)
	}
	if !res.Connected || res.ProtoVersion != proto.ToolProtocolVersionV3 || res.Datagram {
		t.Fatalf("unexpected connect result: %+v", res)
	}

	var gotFrames [][]byte
	_, err = cli.CallToolStream(ctx, "desktop_stream", json.RawMessage(`{"stream":true,"datagram":false}`), func(stream string, data []byte) {
		if stream == "desktop" {
			gotFrames = append(gotFrames, append([]byte(nil), data...))
		}
	})
	if err != nil {
		t.Fatalf("CallToolStream failed: %v", err)
	}
	if len(gotFrames) != 2 || string(gotFrames[0][:4]) != "RATF" {
		t.Fatalf("unexpected frames: %d", len(gotFrames))
	}

	snap := cli.Status(ctx, true)
	if !snap.Connected || snap.LatencyMs == nil || *snap.LatencyMs < 1 {
		t.Fatalf("unexpected status snapshot: %+v", snap)
	}

	// 模拟对端断开：应触发 lost + disconnected 事件并立刻标记未连接
	errPayload, _ := json.Marshal(proto.ErrorMessage{Code: proto.ErrCodePeerDisconnected, Message: "peer gone"})
	errWire, _ := json.Marshal(proto.Message{Type: proto.MsgError, Payload: errPayload})
	cli.Feed(errWire)

	if st := cli.Status(ctx, false); st.Connected {
		t.Fatal("expected disconnected after PEER_DISCONNECTED")
	}

	seenConnected, seenLost, seenDisc := false, false, false
	drain := time.After(500 * time.Millisecond)
	for !(seenConnected && seenLost && seenDisc) {
		select {
		case ev := <-events:
			switch ev {
			case "connected":
				seenConnected = true
			case "lost":
				seenLost = true
			case "disconnected":
				seenDisc = true
			}
		case <-drain:
			t.Fatalf("missing lifecycle events: connected=%v lost=%v disconnected=%v", seenConnected, seenLost, seenDisc)
		}
	}
}

func TestWebClientLegacyPeerRequiresConfirmation(t *testing.T) {
	var cli *Client
	tr := &memTransport{}
	cli = New(tr, nil)

	tr.onSend = func(raw string) {
		var m proto.Message
		_ = json.Unmarshal([]byte(raw), &m)
		switch m.Type {
		case proto.MsgJoinRequest:
			p, _ := json.Marshal(proto.JoinResponse{Success: true, SessionID: "s-old", Code: "OLD123"})
			out, _ := json.Marshal(proto.Message{Type: proto.MsgJoinResponse, Payload: p})
			go cli.Feed(out)
		case proto.MsgToolHello:
			var h proto.Hello
			_ = proto.DecodePayload(&m, &h)
			// 模拟 0.0.x 旧版 share：只认 version=="1"，无 Versions 字段
			ack := proto.HelloAck{
				Version:  proto.ToolProtocolVersionV1,
				NonceB64: "old-nonce",
				Accept:   h.Version == proto.ToolProtocolVersionV1,
			}
			p, _ := json.Marshal(ack)
			out, _ := json.Marshal(proto.Message{Type: proto.MsgToolHelloAck, Payload: p})
			go cli.Feed(out)
		}
	}

	ctx := context.Background()
	_, err := cli.Connect(ctx, ConnectRequest{Code: "OLD123"})
	var ce *ConnectError
	if !errors.As(err, &ce) || ce.Code != "peer_legacy" || !ce.NeedsConfirm {
		t.Fatalf("expected peer_legacy with NeedsConfirm=true, got err=%v", err)
	}

	// 用户确认后允许降级 v1 连接
	res, err := cli.Connect(ctx, ConnectRequest{Code: "OLD123", AllowLegacy: true})
	if err != nil {
		t.Fatalf("Connect with AllowLegacy failed: %v", err)
	}
	if res.ProtoVersion != proto.ToolProtocolVersionV1 || !res.Fallback {
		t.Fatalf("expected v1 fallback result, got %+v", res)
	}
	cli.Disconnect()
}

func TestSanitizeClientHost(t *testing.T) {
	if got := sanitizeClientHost(""); got != "web-browser" {
		t.Fatalf("empty host = %q, want web-browser", got)
	}
	if got := sanitizeClientHost("  web@Chrome132\nWindows 11\tamd64  "); got != "web@Chrome132 Windows 11 amd64" {
		t.Fatalf("sanitized host = %q", got)
	}
}

func TestWebClientRejectsMismatchedCanonicalCode(t *testing.T) {
	var cli *Client
	tr := &memTransport{}
	cli = New(tr, nil)
	tr.onSend = func(raw string) {
		var m proto.Message
		_ = json.Unmarshal([]byte(raw), &m)
		if m.Type == proto.MsgJoinRequest {
			p, _ := json.Marshal(proto.JoinResponse{
				Success:   true,
				SessionID: "s-evil",
				Code:      "EVILCODE9999",
			})
			out, _ := json.Marshal(proto.Message{Type: proto.MsgJoinResponse, Payload: p})
			go cli.Feed(out)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := cli.Connect(ctx, ConnectRequest{Code: "REAL-CODE-1234"}); err == nil {
		t.Fatal("expected error when relay substitutes a different canonical code")
	}
}

func TestWebClientDisconnectUnblocksInFlightConnect(t *testing.T) {
	tr := &memTransport{}
	cli := New(tr, nil)
	errCh := make(chan error, 1)
	go func() {
		_, err := cli.Connect(context.Background(), ConnectRequest{Code: "ABCD1234"})
		errCh <- err
	}()
	time.Sleep(30 * time.Millisecond)
	cli.Disconnect()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected error after Disconnect during Connect")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Disconnect did not unblock in-flight Connect")
	}
}
