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

	"github.com/remote-assist/tool/internal/agent"
	"github.com/remote-assist/tool/internal/proto"
)

func TestVideoABRBackpressureAndHysteresis(t *testing.T) {
	a := newVideoABR(abrConfig{
		stallFrame: 60 * time.Millisecond,
		evalWindow: 2 * time.Second,
		cutStrikes: 2,
		minCutGap:  2 * time.Second,
		growAfter:  12 * time.Second,
	})
	t0 := time.Unix(1000, 0)

	// 小抖动不算拥塞。
	if act := a.Observe(30*time.Millisecond, t0); act != abrHold {
		t.Fatalf("小抖动不应降档: %v", act)
	}
	// 单次阻塞不够降档（最多算 1 次 strike）。
	if act := a.Observe(100*time.Millisecond, t0.Add(100*time.Millisecond)); act != abrHold {
		t.Fatalf("单次阻塞不应降档: %v", act)
	}
	// 窗口内第二次 → 降档。
	if act := a.Observe(100*time.Millisecond, t0.Add(300*time.Millisecond)); act != abrDown {
		t.Fatalf("连续阻塞应降档: %v", act)
	}
	a.Applied(t0.Add(300 * time.Millisecond))

	// 刚改完 2s 内即使又连续阻塞也不降档（避免反复重建编码器）。
	a.Observe(100*time.Millisecond, t0.Add(400*time.Millisecond))
	if act := a.Observe(100*time.Millisecond, t0.Add(500*time.Millisecond)); act != abrHold {
		t.Fatalf("最小改档间隔内不应降档: %v", act)
	}
	// 窗口过了 2s 仍未恢复 → 允许再降一档。
	a.Observe(100*time.Millisecond, t0.Add(2500*time.Millisecond))
	if act := a.Observe(100*time.Millisecond, t0.Add(2600*time.Millisecond)); act != abrDown {
		t.Fatalf("间隔满足后持续阻塞应再降档: %v", act)
	}
	a.Applied(t0.Add(2600 * time.Millisecond))

	// 平静期不到 growAfter 不回升。
	if act := a.Observe(10*time.Millisecond, t0.Add(2600*time.Millisecond+11*time.Second)); act != abrHold {
		t.Fatalf("平静期不足不应回升: %v", act)
	}
	// 平静满 growAfter → 回升。
	if act := a.Observe(10*time.Millisecond, t0.Add(2600*time.Millisecond+12*time.Second)); act != abrUp {
		t.Fatalf("平静满 growAfter 应回升: %v", act)
	}
	a.Applied(t0.Add(2600*time.Millisecond + 12*time.Second))

	// 回升后立刻又拥塞：单次 + 最小间隔都挡住，不会在两帧内又降回去。
	if act := a.Observe(100*time.Millisecond, t0.Add(2600*time.Millisecond+12*time.Second+100*time.Millisecond)); act != abrHold {
		t.Fatalf("回升后立刻拥塞不应马上降档: %v", act)
	}
}

// 两次阻塞间隔超过 evalWindow 应重新计数（偶发抖动累计不成降档）。
func TestVideoABRStrikesResetAcrossWindow(t *testing.T) {
	a := newVideoABR(defaultABRConfig())
	t0 := time.Unix(2000, 0)
	if act := a.Observe(100*time.Millisecond, t0); act != abrHold {
		t.Fatal(act)
	}
	// 3s > evalWindow 2s：重新从 1 开始计数，不降档。
	if act := a.Observe(100*time.Millisecond, t0.Add(3*time.Second)); act != abrHold {
		t.Fatalf("跨窗口的第二次阻塞不应降档: %v", act)
	}
	// 紧接着又来一次 → 才算 2 次。
	if act := a.Observe(100*time.Millisecond, t0.Add(3100*time.Millisecond)); act != abrDown {
		t.Fatalf("窗口内连续两次应降档: %v", act)
	}
}

// abrFakeEnc 记录 Reconfigure 调用。
type abrFakeEnc struct {
	reconfigs atomic.Int32
	lastBps   atomic.Int64
	lastFPS   atomic.Int64
	encodes   atomic.Int32
}

func (f *abrFakeEnc) Name() string { return "fake-abr" }
func (f *abrFakeEnc) Encode(*image.RGBA, bool) ([]byte, bool, error) {
	f.encodes.Add(1)
	return []byte{0, 0, 0, 1, 0x67, 0x42, 0x00, 0x1E, 0, 0, 0, 1, 0x65, 0x88}, true, nil
}
func (f *abrFakeEnc) Reconfigure(_, _, bitrateBps, fps int) error {
	f.reconfigs.Add(1)
	f.lastBps.Store(int64(bitrateBps))
	f.lastFPS.Store(int64(fps))
	return nil
}
func (f *abrFakeEnc) Close() {}

// slowSink 每次 Send 都慢，制造发送侧背压。
type slowSink struct {
	delay  time.Duration
	frames atomic.Int32
}

func (s *slowSink) Send(stream string, data []byte) error {
	if stream == "desktop" {
		s.frames.Add(1)
		time.Sleep(s.delay)
	}
	return nil
}

// 发送侧持续被阻塞时，ABR 应在不重开整条流的情况下把码率降一档（Reconfigure），且流继续出帧。
func TestDesktopStreamABRStepsDownOnSlowSink(t *testing.T) {
	var seq atomic.Int32
	ops := &DesktopOps{
		Displays: func() (int, error) { return 1, nil },
		Bounds:   func(int) (image.Rectangle, error) { return image.Rect(0, 0, 1280, 720), nil },
		Capture: func(int) (*image.RGBA, image.Rectangle, error) {
			// 每帧都不同，保证推流循环持续产帧。
			img := image.NewRGBA(image.Rect(0, 0, 1280, 720))
			v := uint8(seq.Add(1))
			for i := 0; i < len(img.Pix); i += 4 {
				img.Pix[i], img.Pix[i+3] = v, 255
			}
			return img, image.Rect(0, 0, 1280, 720), nil
		},
	}
	enc := &abrFakeEnc{}
	tool := &DesktopStreamTool{
		enabled: true,
		ops:     ops,
		encoderFactory: func(_, _, _, _ int) (VideoEncoder, error) {
			return enc, nil
		},
	}
	sink := &slowSink{delay: 140 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := tool.Run(ctx, json.RawMessage(`{"max_fps":60,"max_width":1280,"codecs":["h264"]}`), sink)
		done <- err
	}()

	deadline := time.Now().Add(4 * time.Second)
	for enc.reconfigs.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if enc.reconfigs.Load() == 0 {
		cancel()
		<-done
		t.Fatalf("发送侧持续阻塞 4s 仍未降档（Reconfigure 未调用）")
	}
	// 降档后码率必须是阶梯里更低的一档（1280 顶档 4M → 1.5M）。
	if got := enc.lastBps.Load(); got != int64(defaultVideoTiers[4].BitrateBps) {
		t.Fatalf("降档后码率=%d 期望 %d", got, defaultVideoTiers[4].BitrateBps)
	}
	// 流没有断：降档后仍继续编码与发送。
	before := sink.frames.Load()
	time.Sleep(500 * time.Millisecond)
	if sink.frames.Load() <= before {
		t.Fatal("降档后推流停止出帧")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil && !isContextCanceled(err) {
			t.Fatalf("取消后返回意外错误: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("取消后推流未退出")
	}
}

func isContextCanceled(err error) bool {
	return err == context.Canceled || (err != nil && err.Error() == context.Canceled.Error())
}

// 码率阶梯已到底时，ABR 再降一档帧率（60 -> 30）而不是继续压码率；这里用 max_width=800
// 让阶梯起始就是最低档（stepDown 立刻失败），专门走帧率降档分支。
func TestDesktopStreamABRDropsFPSAtBottomTier(t *testing.T) {
	var seq atomic.Int32
	ops := &DesktopOps{
		Displays: func() (int, error) { return 1, nil },
		Bounds:   func(int) (image.Rectangle, error) { return image.Rect(0, 0, 800, 600), nil },
		Capture: func(int) (*image.RGBA, image.Rectangle, error) {
			img := image.NewRGBA(image.Rect(0, 0, 800, 600))
			v := uint8(seq.Add(1))
			for i := 0; i < len(img.Pix); i += 4 {
				img.Pix[i], img.Pix[i+3] = v, 255
			}
			return img, image.Rect(0, 0, 800, 600), nil
		},
	}
	enc := &abrFakeEnc{}
	tool := &DesktopStreamTool{
		enabled: true,
		ops:     ops,
		encoderFactory: func(_, _, _, _ int) (VideoEncoder, error) {
			return enc, nil
		},
	}
	sink := &slowSink{delay: 140 * time.Millisecond}
	// 需要会话协商了数据报，初始 60fps 才不会被可靠流上限压到 30（否则不会走降帧率分支）。
	baseCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := proto.WithSession(baseCtx, proto.Session{Version: proto.ToolProtocolVersionV3, DeskDatagram: true})
	done := make(chan error, 1)
	go func() {
		_, err := tool.Run(ctx, json.RawMessage(`{"max_fps":60,"max_width":800,"codecs":["h264"]}`), sink)
		done <- err
	}()
	deadline := time.Now().Add(4 * time.Second)
	for enc.reconfigs.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	if enc.reconfigs.Load() == 0 {
		t.Fatal("阶梯到底后持续阻塞 4s 仍未降帧率（Reconfigure 未调用）")
	}
	if got := enc.lastFPS.Load(); got != int64(abrMinFPS) {
		t.Fatalf("降帧率后 fps=%d 期望 %d", got, abrMinFPS)
	}
	// 码率应保持最低档（阶梯没有再降）。
	if got := enc.lastBps.Load(); got != int64(defaultVideoTiers[len(defaultVideoTiers)-1].BitrateBps) {
		t.Fatalf("码率=%d 期望 %d", got, defaultVideoTiers[len(defaultVideoTiers)-1].BitrateBps)
	}
}

// 数据报反馈丢帧率驱动的 ABR：坏帧率超阈值持续两拍即降档；低丢帧重置回升平静期；
// 完全没有反馈（loss=0）不干扰原滞回。
func TestVideoABRObserveLoss(t *testing.T) {
	a := newVideoABR(defaultABRConfig())
	t0 := time.Unix(3000, 0)
	if act := a.ObserveLoss(10, t0); act != abrHold {
		t.Fatalf("单拍坏帧不应立刻降档: %v", act)
	}
	// 300ms 内的重复调用不重复计数（逐帧调用会被节奏门挡住）。
	if act := a.ObserveLoss(10, t0.Add(100*time.Millisecond)); act != abrHold {
		t.Fatalf("节奏门内不应计数: %v", act)
	}
	if act := a.ObserveLoss(10, t0.Add(400*time.Millisecond)); act != abrDown {
		t.Fatalf("持续高坏帧率应降档: %v", act)
	}
	a.Applied(t0.Add(400 * time.Millisecond))
	// 回升需要 growAfter 的平静：持续低丢帧（>0 但低于阈值）不断刷新 lastStall，
	// 因此 11s 时还不该回升。
	if act := a.ObserveLoss(1, t0.Add(5*time.Second)); act != abrHold {
		t.Fatalf("低丢帧不应促降档: %v", act)
	}
	if act := a.Observe(0, t0.Add(5*time.Second+11*time.Second)); act != abrHold {
		t.Fatalf("有丢帧时不应回升: %v", act)
	}
	// 从最后一次低丢帧起算满 growAfter 才允许回升。
	if act := a.Observe(0, t0.Add(5*time.Second+12*time.Second+time.Millisecond)); act != abrUp {
		t.Fatalf("平静满 growAfter 应回升: %v", act)
	}
}

// 没有数据报（session.DeskDatagram=false，即 relay 没开 QUIC / TCP 回退）时，自动帧率
// 上限压到 30：这是可靠流（JSON+base64 单流）下的合理参数。
func TestDesktopStreamClampsFPSWithoutDatagram(t *testing.T) {
	var seq atomic.Int32
	ops := &DesktopOps{
		Displays: func() (int, error) { return 1, nil },
		Bounds:   func(int) (image.Rectangle, error) { return image.Rect(0, 0, 1280, 720), nil },
		Capture: func(int) (*image.RGBA, image.Rectangle, error) {
			img := image.NewRGBA(image.Rect(0, 0, 1280, 720))
			v := uint8(seq.Add(1))
			for i := 0; i < len(img.Pix); i += 4 {
				img.Pix[i], img.Pix[i+3] = v, 255
			}
			return img, image.Rect(0, 0, 1280, 720), nil
		},
	}
	var createdFPS atomic.Int64
	enc := &abrFakeEnc{}
	tool := &DesktopStreamTool{
		enabled: true,
		ops:     ops,
		encoderFactory: func(_, _, _, fps int) (VideoEncoder, error) {
			createdFPS.Store(int64(fps))
			return enc, nil
		},
	}
	sink := newMemStreamSink()
	baseCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// 会话存在但没协商数据报（真实 TCP 回退路径）
	ctx := proto.WithSession(baseCtx, proto.Session{Version: proto.ToolProtocolVersionV3, DeskDatagram: false})
	go func() {
		_, _ = tool.Run(ctx, json.RawMessage(`{"max_fps":60,"max_width":1280,"codecs":["h264"]}`), sink)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for createdFPS.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	if got := createdFPS.Load(); got == 0 || got > 30 {
		t.Fatalf("无数据报时编码器初始帧率=%d，应被压到 ≤30", got)
	}
}

// datagramSink 在 memStreamSink 之上模拟数据报反馈通道：前几帧报 Active，随后报 Fallback。
type datagramSink struct {
	*memStreamSink
	active   atomic.Bool
	fallback atomic.Bool
}

func (s *datagramSink) DatagramStats() agent.DatagramStats {
	return agent.DatagramStats{Active: s.active.Load(), Fallback: s.fallback.Load()}
}

// 数据报在运行中回退可靠流（发送失败/停摆/持续高丢帧）：desktop_stream 应把帧率上限收到
// 30（通过重配编码器生效），而不是继续按 60fps 往可靠流里灌。
func TestDesktopStreamDatagramFallbackCapsFPS(t *testing.T) {
	var seq atomic.Int32
	ops := &DesktopOps{
		Displays: func() (int, error) { return 1, nil },
		Bounds:   func(int) (image.Rectangle, error) { return image.Rect(0, 0, 1280, 720), nil },
		Capture: func(int) (*image.RGBA, image.Rectangle, error) {
			img := image.NewRGBA(image.Rect(0, 0, 1280, 720))
			v := uint8(seq.Add(1))
			for i := 0; i < len(img.Pix); i += 4 {
				img.Pix[i], img.Pix[i+3] = v, 255
			}
			return img, image.Rect(0, 0, 1280, 720), nil
		},
	}
	enc := &abrFakeEnc{}
	tool := &DesktopStreamTool{
		enabled: true,
		ops:     ops,
		encoderFactory: func(_, _, _, _ int) (VideoEncoder, error) {
			return enc, nil
		},
	}
	sink := &datagramSink{memStreamSink: newMemStreamSink()}
	sink.active.Store(true) // 一开始数据报在用
	baseCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := proto.WithSession(baseCtx, proto.Session{Version: proto.ToolProtocolVersionV3, DeskDatagram: true})
	done := make(chan error, 1)
	go func() {
		_, err := tool.Run(ctx, json.RawMessage(`{"max_fps":60,"max_width":1280,"codecs":["h264"]}`), sink)
		done <- err
	}()
	// 让它按 60fps 先跑一会儿，再模拟回退（Active=false, Fallback=true）。
	time.Sleep(150 * time.Millisecond)
	sink.active.Store(false)
	sink.fallback.Store(true)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if enc.lastFPS.Load() == int64(abrMinFPS) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if got := enc.lastFPS.Load(); got != int64(abrMinFPS) {
		t.Fatalf("数据报回退后编码器帧率=%d，应被收到 %d", got, abrMinFPS)
	}
}

// 显式 datagram:false（即使会话协商过数据报）也应走可靠流保守上限 30fps。
func TestDesktopStreamClampsFPSWhenDatagramDisabledByRequest(t *testing.T) {
	var seq atomic.Int32
	ops := &DesktopOps{
		Displays: func() (int, error) { return 1, nil },
		Bounds:   func(int) (image.Rectangle, error) { return image.Rect(0, 0, 1280, 720), nil },
		Capture: func(int) (*image.RGBA, image.Rectangle, error) {
			img := image.NewRGBA(image.Rect(0, 0, 1280, 720))
			v := uint8(seq.Add(1))
			for i := 0; i < len(img.Pix); i += 4 {
				img.Pix[i], img.Pix[i+3] = v, 255
			}
			return img, image.Rect(0, 0, 1280, 720), nil
		},
	}
	var createdFPS atomic.Int64
	enc := &abrFakeEnc{}
	tool := &DesktopStreamTool{
		enabled: true,
		ops:     ops,
		encoderFactory: func(_, _, _, fps int) (VideoEncoder, error) {
			createdFPS.Store(int64(fps))
			return enc, nil
		},
	}
	sink := newMemStreamSink()
	baseCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := proto.WithSession(baseCtx, proto.Session{Version: proto.ToolProtocolVersionV3, DeskDatagram: true})
	done := make(chan error, 1)
	go func() {
		_, err := tool.Run(ctx, json.RawMessage(`{"max_fps":60,"max_width":1280,"codecs":["h264"],"datagram":false}`), sink)
		done <- err
	}()
	deadline := time.Now().Add(2 * time.Second)
	for createdFPS.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if got := createdFPS.Load(); got == 0 || got > 30 {
		t.Fatalf("datagram:false 时初始帧率=%d，应 ≤30", got)
	}
}

// 数据报回退可靠流时必须强制重建编码器（出 IDR）：即使帧率本来就是 30 不能靠
// curFPS 变化触发重配，也必须重配，否则可靠流从丢帧后的 P 帧续传会花屏。
func TestDesktopStreamDatagramFallbackForcesReconfigureAt30FPS(t *testing.T) {
	var seq atomic.Int32
	ops := &DesktopOps{
		Displays: func() (int, error) { return 1, nil },
		Bounds:   func(int) (image.Rectangle, error) { return image.Rect(0, 0, 1280, 720), nil },
		Capture: func(int) (*image.RGBA, image.Rectangle, error) {
			img := image.NewRGBA(image.Rect(0, 0, 1280, 720))
			v := uint8(seq.Add(1))
			for i := 0; i < len(img.Pix); i += 4 {
				img.Pix[i], img.Pix[i+3] = v, 255
			}
			return img, image.Rect(0, 0, 1280, 720), nil
		},
	}
	enc := &abrFakeEnc{}
	tool := &DesktopStreamTool{
		enabled: true,
		ops:     ops,
		encoderFactory: func(_, _, _, _ int) (VideoEncoder, error) {
			return enc, nil
		},
	}
	sink := &datagramSink{memStreamSink: newMemStreamSink()}
	sink.active.Store(true)
	baseCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := proto.WithSession(baseCtx, proto.Session{Version: proto.ToolProtocolVersionV3, DeskDatagram: true})
	done := make(chan error, 1)
	go func() {
		_, err := tool.Run(ctx, json.RawMessage(`{"max_fps":30,"max_width":1280,"codecs":["h264"]}`), sink)
		done <- err
	}()
	time.Sleep(120 * time.Millisecond)
	sink.active.Store(false)
	sink.fallback.Store(true)
	deadline := time.Now().Add(2 * time.Second)
	for enc.reconfigs.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if enc.reconfigs.Load() == 0 {
		t.Fatal("回退可靠流时（帧率未变）也必须 Reconfigure 强制出关键帧")
	}
}

// 重配失败必须按该编码器故障处理：移除失败的一族（如 H.265）并尝试下一个候选
// （H.264），而不是把本次调用直接判成 videoDisabled 永久回落 JPEG。
func TestDesktopStreamReconfigFailureTriesNextCodec(t *testing.T) {
	var seq atomic.Int32
	ops := &DesktopOps{
		Displays: func() (int, error) { return 1, nil },
		Bounds:   func(int) (image.Rectangle, error) { return image.Rect(0, 0, 1280, 720), nil },
		Capture: func(int) (*image.RGBA, image.Rectangle, error) {
			img := image.NewRGBA(image.Rect(0, 0, 1280, 720))
			v := uint8(seq.Add(1))
			for i := 0; i < len(img.Pix); i += 4 {
				img.Pix[i], img.Pix[i+3] = v, 255
			}
			return img, image.Rect(0, 0, 1280, 720), nil
		},
	}
	var mu sync.Mutex
	var seen []string
	h265 := &abrFakeEnc{}
	h264 := &abrFakeEnc{}
	tool := &DesktopStreamTool{
		enabled: true,
		ops:     ops,
		videoEncoderFactory: func(codec string, _, _, _, _ int) (VideoEncoder, error) {
			mu.Lock()
			seen = append(seen, codec)
			mu.Unlock()
			if codec == "h265" {
				return &reconfigFailEnc{abrFakeEnc: h265}, nil
			}
			return h264, nil
		},
	}
	sink := &slowSink{delay: 140 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := tool.Run(ctx, json.RawMessage(`{"max_fps":30,"max_width":1280,"codecs":["h265","h264"]}`), sink)
		done <- err
	}()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		got := append([]string(nil), seen...)
		mu.Unlock()
		if len(got) >= 2 && got[0] == "h265" && got[1] == "h264" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	mu.Lock()
	got := append([]string(nil), seen...)
	mu.Unlock()
	if len(got) < 2 || got[0] != "h265" || got[1] != "h264" {
		t.Fatalf("H.265 重配失败后应创建 H.264 候选，实际创建序列=%v", got)
	}
}

type reconfigFailEnc struct{ *abrFakeEnc }

func (f *reconfigFailEnc) Reconfigure(_, _, _, _ int) error {
	f.reconfigs.Add(1)
	return errors.New("reconfig boom")
}
