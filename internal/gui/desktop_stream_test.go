package gui

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/remote-assist/tool/internal/agent/tools"
)

type fakeDesktopStreamClient struct {
	streamFn func(ctx context.Context, name string, args map[string]any, onChunk func(stream string, data []byte)) (json.RawMessage, error)
}

func (f *fakeDesktopStreamClient) CallTool(_ context.Context, _ string, _ map[string]any) (json.RawMessage, error) {
	return nil, errors.New("unused")
}

func (f *fakeDesktopStreamClient) CallToolStream(ctx context.Context, name string, args map[string]any, onChunk func(stream string, data []byte)) (json.RawMessage, error) {
	return f.streamFn(ctx, name, args, onChunk)
}

func TestHandleDesktopStreamBinaryFraming(t *testing.T) {
	pkt := tools.EncodeDesktopFrame(tools.DesktopFrameHeader{
		Version: 1, Codec: tools.DesktopCodecJPEG, Flags: tools.DesktopFlagKeyframe,
		Displays: 1, Seq: 7, CanvasW: 128, CanvasH: 96, W: 128, H: 96, ScreenW: 128, ScreenH: 96,
	}, []byte{0xFF, 0xD8, 0xFF, 0xD9})

	s := NewServer("tok", "")
	fc := &fakeDesktopStreamClient{
		streamFn: func(_ context.Context, name string, _ map[string]any, onChunk func(string, []byte)) (json.RawMessage, error) {
			if name != "desktop_stream" {
				t.Errorf("unexpected tool name: %s", name)
			}
			onChunk("desktop", pkt)
			return json.RawMessage(`{"frames":1}`), nil
		},
	}

	req := httptest.NewRequest(http.MethodPost, "/api/desktop/stream", bytes.NewBufferString(`{"display":0,"max_width":1280,"quality":60,"max_fps":30}`))
	req.Header.Set("X-Auth-Token", "tok")
	rec := httptest.NewRecorder()
	s.serveDesktopStream(rec, req, fc)

	res := rec.Result()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", res.StatusCode, rec.Body.String())
	}
	raw, _ := io.ReadAll(res.Body)
	if len(raw) != 4+len(pkt) {
		t.Fatalf("framing length=%d want=%d", len(raw), 4+len(pkt))
	}
	n := binary.BigEndian.Uint32(raw[:4])
	if int(n) != len(pkt) || !bytes.Equal(raw[4:], pkt) {
		t.Fatalf("framed payload mismatch: len=%d", n)
	}
}

func TestHandleDesktopStreamUnknownToolReturns501(t *testing.T) {
	s := NewServer("tok", "")
	fc := &fakeDesktopStreamClient{
		streamFn: func(_ context.Context, _ string, _ map[string]any, _ func(string, []byte)) (json.RawMessage, error) {
			return nil, errors.New("unknown tool: desktop_stream")
		},
	}
	req := httptest.NewRequest(http.MethodPost, "/api/desktop/stream", bytes.NewBufferString(`{}`))
	req.Header.Set("X-Auth-Token", "tok")
	rec := httptest.NewRecorder()
	s.serveDesktopStream(rec, req, fc)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("旧版不支持 desktop_stream 应返回 501，实际 %d: %s", rec.Code, rec.Body.String())
	}
}

func TestDesktopEventsOnlyMove(t *testing.T) {
	if !desktopEventsOnlyMove([]any{map[string]any{"type": "move", "x": 0.1, "y": 0.2}}) {
		t.Fatal("纯 move 批次应返回 true")
	}
	if desktopEventsOnlyMove([]any{
		map[string]any{"type": "move", "x": 0.1, "y": 0.2},
		map[string]any{"type": "down", "button": "left"},
	}) {
		t.Fatal("包含点击的批次不能判定为纯 move")
	}
	if desktopEventsOnlyMove([]any{}) || desktopEventsOnlyMove(nil) {
		t.Fatal("空事件列表不应返回 true")
	}
}
