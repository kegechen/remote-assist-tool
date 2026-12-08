package tools

import (
	"context"
	"encoding/json"
	"image"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// depthEnc 是能报告管线深度的假编码器：每喂一帧吐一帧，并声明管线里还压着 depth-1 帧。
type depthEnc struct {
	depth int
	calls int
}

func (e *depthEnc) Name() string { return "depth-fake" }
func (e *depthEnc) Encode(_ *image.RGBA, _ bool) ([]byte, bool, error) {
	e.calls++
	// 最小合法 Annex-B SPS + PPS + IDR，payload 非空，模拟真实编码输出
	return []byte{0, 0, 0, 1, 0x67, 0x42, 0x00, 0x1E, 0, 0, 0, 1, 0x68, 0xCE, 0x3C, 0x80, 0, 0, 0, 1, 0x65, 0x88}, true, nil
}
func (e *depthEnc) Reconfigure(_, _, _, _ int) error { return nil }
func (e *depthEnc) Close()                           {}
func (e *depthEnc) PipelineDepth() int               { return e.depth }

// TestDesktopStreamFlushFramesGetUniqueSeq 画面由动转静时，会把编码管线里压着的尾帧
// 连续顶出来。这些是**带 payload 的真实画面**，如果沿用上一帧的 Seq，重排层按帧头
// 去重会把它们当重复帧丢掉——画面停在更旧的内容上，且没有空洞、不会报
// stream_incomplete，完全静默。每帧必须有唯一序号。
func TestDesktopStreamFlushFramesGetUniqueSeq(t *testing.T) {
	var frame atomic.Pointer[image.RGBA]
	a := image.NewRGBA(image.Rect(0, 0, 128, 96))
	frame.Store(a)

	enc := &depthEnc{depth: 4}
	tool := &DesktopStreamTool{
		enabled: true,
		ops: &DesktopOps{
			Displays: func() (int, error) { return 1, nil },
			Bounds:   func(int) (image.Rectangle, error) { return image.Rect(0, 0, 128, 96), nil },
			// 带 hint 且 prev 恒为「上一幅」：同一幅图 + 空 dirty 才会走「画面未变」分支，
			// 进而触发尾帧冲刷。prev 为 nil 会退回 JPEG 分支，测不到这条路径。
			CaptureHint: func(int) (*image.RGBA, image.Rectangle, *image.RGBA, image.Rectangle, error) {
				prev := frame.Load()
				return prev, image.Rect(0, 0, 128, 96), prev, image.Rectangle{}, nil
			},
		},
		videoEncoderFactory: func(string, int, int, int, int) (VideoEncoder, error) { return enc, nil },
	}
	sink := newMemStreamSink()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		_, _ = tool.Run(ctx, json.RawMessage(`{"max_fps":30,"codecs":["h264"]}`), sink)
	}()

	// 画第一帧（有变化），之后画面保持不动，冲刷应连续吐出多帧。
	b := image.NewRGBA(image.Rect(0, 0, 128, 96))
	b.Pix[0] = 200
	b.Pix[3] = 255
	frame.Store(b)

	// 至少凑够 4 帧带 payload 的帧即可：一次尾帧冲刷（depth=4）就足以让复用序号暴露。
	deadline := time.After(3 * time.Second)
	var seqs []uint64
	var mu sync.Mutex
	for len(seqs) < 4 {
		select {
		case pkt := <-sink.ch:
			h, payload, err := DecodeDesktopFrame(pkt)
			if err != nil {
				t.Fatalf("解码失败: %v", err)
			}
			if len(payload) == 0 {
				continue // 心跳帧，不参与本断言
			}
			mu.Lock()
			seqs = append(seqs, h.Seq)
			mu.Unlock()
		case <-deadline:
			mu.Lock()
			t.Fatalf("等待冲刷帧超时，已收到 %d 帧: %v", len(seqs), seqs)
			mu.Unlock()
		}
	}

	seen := make(map[uint64]bool, len(seqs))
	for i, s := range seqs {
		if seen[s] {
			t.Fatalf("第 %d 帧复用了序号 %d（全部序号 %v）：重排层会把真实画面当重复帧丢掉", i, s, seqs)
		}
		seen[s] = true
	}
}
