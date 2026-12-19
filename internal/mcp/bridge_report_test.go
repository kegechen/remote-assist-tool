package mcp

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/proto"
)

// TestBridgeDatagramReportAndStall 数据报调用按节奏回报累计计数，并在收不到完整帧时
// 报告 Stalled=true（share 据此切回可靠流）。周期/阈值用变量缩短。
func TestBridgeDatagramReportAndStall(t *testing.T) {
	oldInt, oldStall, oldStart := dgramReportInterval, dgramStallAfter, dgramStartupStallAfter
	dgramReportInterval, dgramStallAfter, dgramStartupStallAfter = 40*time.Millisecond, 120*time.Millisecond, time.Second
	t.Cleanup(func() {
		dgramReportInterval, dgramStallAfter, dgramStartupStallAfter = oldInt, oldStall, oldStart
	})
	key := streamKey
	sess := proto.Session{Key: key, Version: proto.ToolProtocolVersionV3, DeskDatagram: true}
	conn := &stubConn{sent: make(chan *proto.Message, 64)}
	br := NewBridge(conn, sess)

	frame := makeDesktopFrame("report", 800)
	done := make(chan error, 1)
	go func() {
		_, err := br.CallToolStream(context.Background(), "desktop_stream", json.RawMessage(`{}`), func(string, []byte) {})
		done <- err
	}()
	var req proto.ToolReq
	select {
	case msg := <-conn.sent:
		proto.DecodePayload(msg, &req)
	case <-time.After(2 * time.Second):
		t.Fatal("未收到 ToolReq")
	}
	// 送入一帧合法数据报（分两批，中间让报告循环跑一轮）。
	for _, dg := range sealDesktopDatagramFrame(t, &key, req.ID, 1, frame) {
		br.HandleDatagram(dg)
	}
	decodeReport := func(msg *proto.Message) proto.DeskReportBody {
		t.Helper()
		var r proto.DeskReport
		if err := proto.DecodePayload(msg, &r); err != nil {
			t.Fatalf("解报告外层失败: %v", err)
		}
		if r.ID != req.ID {
			t.Fatalf("报告 ID=%d 期望 %d", r.ID, req.ID)
		}
		plain, err := proto.AEADOpen(&key, r.Body, proto.DeskReportAAD(r.ID))
		if err != nil {
			t.Fatalf("报告 AEAD 失败: %v", err)
		}
		var body proto.DeskReportBody
		if err := json.Unmarshal(plain, &body); err != nil {
			t.Fatalf("解报告体失败: %v", err)
		}
		return body
	}
	sawFrame := false
	sawStalled := false
	deadline := time.After(3 * time.Second)
	for !(sawFrame && sawStalled) {
		select {
		case msg := <-conn.sent:
			if msg.Type != proto.MsgDeskReport {
				continue
			}
			body := decodeReport(msg)
			if body.FramesOK >= 1 {
				sawFrame = true
			}
			if body.Stalled && body.FramesOK >= 1 {
				sawStalled = true
			}
		case <-deadline:
			t.Fatalf("未在期限内看到期望的报告: sawFrame=%v sawStalled=%v", sawFrame, sawStalled)
		}
	}
	// 收尾：Fin + ToolResp。
	br.HandleInbound(sealFin(t, req.ID, 0))
	br.HandleInbound(sealResp(t, req.ID, `{"ok":1}`))
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("调用收尾失败: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("调用未返回")
	}
}

// 未协商数据报（DeskDatagram=false）的 desktop_stream 调用不发反馈报告。
func TestBridgeNoReportWhenDatagramNotNegotiated(t *testing.T) {
	old := dgramReportInterval
	dgramReportInterval = 20 * time.Millisecond
	t.Cleanup(func() { dgramReportInterval = old })
	sess := proto.Session{Key: streamKey, Version: proto.ToolProtocolVersionV3} // DeskDatagram=false
	conn := &stubConn{sent: make(chan *proto.Message, 32)}
	br := NewBridge(conn, sess)
	done := make(chan error, 1)
	go func() {
		_, err := br.CallToolStream(context.Background(), "desktop_stream", json.RawMessage(`{}`), func(string, []byte) {})
		done <- err
	}()
	var req proto.ToolReq
	msg := <-conn.sent
	proto.DecodePayload(msg, &req)
	// 等几个周期，确认没有报告。
	select {
	case extra := <-conn.sent:
		if extra.Type == proto.MsgDeskReport {
			t.Fatal("未协商数据报时不应发送反馈报告")
		}
	case <-time.After(120 * time.Millisecond):
	}
	br.HandleInbound(sealFin(t, req.ID, 0))
	br.HandleInbound(sealResp(t, req.ID, `{"ok":1}`))
	<-done
}
