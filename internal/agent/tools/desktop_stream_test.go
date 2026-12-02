package tools

import (
	"context"
	"encoding/json"
	"errors"
	"image"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type memStreamSink struct {
	mu     sync.Mutex
	frames [][]byte
	ch     chan []byte
}

func newMemStreamSink() *memStreamSink {
	return &memStreamSink{ch: make(chan []byte, 32)}
}

func (s *memStreamSink) Send(stream string, data []byte) error {
	if stream != "desktop" {
		return nil
	}
	cp := append([]byte(nil), data...)
	s.mu.Lock()
	s.frames = append(s.frames, cp)
	s.mu.Unlock()
	select {
	case s.ch <- cp:
	default:
	}
	return nil
}

func TestDesktopFrameHeaderRoundTrip(t *testing.T) {
	in := DesktopFrameHeader{
		Version:  desktopFrameVersion,
		Codec:    DesktopCodecJPEG,
		Flags:    DesktopFlagDelta | DesktopFlagKeyframe,
		Displays: 2,
		Seq:      42,
		CanvasW:  1280,
		CanvasH:  720,
		X:        100,
		Y:        200,
		W:        320,
		H:        180,
		ScreenW:  2560,
		ScreenH:  1440,
		ProcMS:   12,
	}
	payload := []byte{0xFF, 0xD8, 0xFF, 0xD9}
	pkt := EncodeDesktopFrame(in, payload)
	out, gotPayload, err := DecodeDesktopFrame(pkt)
	if err != nil {
		t.Fatalf("DecodeDesktopFrame failed: %v", err)
	}
	if out != in {
		t.Fatalf("header mismatch:\n got=%+v\nwant=%+v", out, in)
	}
	if len(gotPayload) != len(payload) || gotPayload[0] != 0xFF || gotPayload[3] != 0xD9 {
		t.Fatalf("payload mismatch: %x", gotPayload)
	}
	// 坏魔数必须报错
	bad := append([]byte(nil), pkt...)
	bad[0] = 'X'
	if _, _, err := DecodeDesktopFrame(bad); err == nil {
		t.Fatal("坏魔数应返回错误")
	}
}

func TestDesktopStreamDisabled(t *testing.T) {
	tool := NewDesktopStream(false)
	_, err := tool.Run(context.Background(), json.RawMessage(`{}`), newMemStreamSink())
	if !errors.Is(err, ErrDesktopDisabled) {
		t.Fatalf("未启用时应返回 ErrDesktopDisabled，实际: %v", err)
	}
}

func TestDesktopStreamPushesFramesAndHonorsCancel(t *testing.T) {
	var frame atomic.Pointer[image.RGBA]
	a := image.NewRGBA(image.Rect(0, 0, 128, 96))
	frame.Store(a)

	tool := &DesktopStreamTool{enabled: true, ops: waitOps(&frame)}
	sink := newMemStreamSink()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := tool.Run(ctx, json.RawMessage(`{"max_fps":30,"quality":60,"delta":true}`), sink)
		done <- err
	}()

	// 首帧应很快到达
	select {
	case pkt := <-sink.ch:
		h, payload, err := DecodeDesktopFrame(pkt)
		if err != nil {
			t.Fatalf("解码首帧失败: %v", err)
		}
		if h.Codec != DesktopCodecJPEG || h.Flags&DesktopFlagKeyframe == 0 || len(payload) == 0 {
			t.Fatalf("首帧格式异常: %+v payload=%d", h, len(payload))
		}
	case <-time.After(time.Second):
		t.Fatal("等待首帧超时")
	}

	// 修改画面 → 应收到第二帧（新 seq）
	b := image.NewRGBA(image.Rect(0, 0, 128, 96))
	for i := 0; i < 64*4; i += 4 {
		b.Pix[i] = 220
		b.Pix[i+3] = 255
	}
	frame.Store(b)
	notifyDesktopInput()

	gotSecond := false
	deadline := time.After(time.Second)
	for !gotSecond {
		select {
		case pkt := <-sink.ch:
			h, payload, err := DecodeDesktopFrame(pkt)
			if err != nil {
				t.Fatalf("解码后续帧失败: %v", err)
			}
			if h.Flags&DesktopFlagUnchanged == 0 && len(payload) > 0 {
				gotSecond = true
			}
		case <-deadline:
			t.Fatal("画面变化后未收到推送帧")
		}
	}

	cancel()
	select {
	case err := <-done:
		if err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("取消后返回意外错误: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("取消后推流未及时退出")
	}
}
