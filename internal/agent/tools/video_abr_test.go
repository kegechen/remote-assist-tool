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
	lastW     atomic.Int64
	lastH     atomic.Int64
	encodes   atomic.Int32
}

func (f *abrFakeEnc) Name() string { return "fake-abr" }
func (f *abrFakeEnc) Encode(*image.RGBA, bool) ([]byte, bool, error) {
	f.encodes.Add(1)
	return []byte{0, 0, 0, 1, 0x67, 0x42, 0x00, 0x1E, 0, 0, 0, 1, 0x65, 0x88}, true, nil
}
func (f *abrFakeEnc) Reconfigure(w, h, bitrateBps, fps int) error {
	f.reconfigs.Add(1)
	f.lastBps.Store(int64(bitrateBps))
	f.lastFPS.Store(int64(fps))
	f.lastW.Store(int64(w))
	f.lastH.Store(int64(h))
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
	// 降档后码率必须是阶梯里更低的一档（1280 顶档 4M → 1.5M），且编码尺寸不变：
	// 浏览器 VideoDecoder 不保证支持同一路流中途改 coded size，分辨率只由前端换档重开流。
	if got := enc.lastBps.Load(); got != int64(defaultVideoTiers[4].BitrateBps) {
		t.Fatalf("降档后码率=%d 期望 %d", got, defaultVideoTiers[4].BitrateBps)
	}
	if enc.lastW.Load() != 1280 || enc.lastH.Load() != 720 {
		t.Fatalf("ABR 降档不应改编码尺寸，实际 %dx%d", enc.lastW.Load(), enc.lastH.Load())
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
	// 初始 60fps，阶梯到底后 ABR 才能走降帧率分支到 30。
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

// 没有数据报（session.DeskDatagram=false）时用户显式请求的 60fps 仍按 60 启动：
// 自动帧率由前端在无数据报时取 30（deskRefreshHz），后端不再静默把显式 60 改成 30。
func TestDesktopStreamHonorsExplicitFPSWithoutDatagram(t *testing.T) {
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
	if got := createdFPS.Load(); got != 60 {
		t.Fatalf("无数据报显式 max_fps=60 时编码器初始帧率=%d，应保持 60", got)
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

// 显式 datagram:false（即使会话协商过数据报）时，用户显式选 60 仍按 60 启动，
// 自动档才由前端在可靠流下取 30。
func TestDesktopStreamHonorsFPSWhenDatagramDisabledByRequest(t *testing.T) {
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
	if got := createdFPS.Load(); got != 60 {
		t.Fatalf("datagram:false 显式 max_fps=60 时初始帧率=%d，应保持 60", got)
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

// fitToWidth 按实际有效画面宽度限制起始码率档位，且只降不升：
// 1080p 源选 3840 请求时起始档为 1080p/8M，而不是 4K/24M；1280 请求不被 1920 源抬高。
func TestVideoLadderFitToSourceWidth(t *testing.T) {
	l := newVideoLadder(3840)
	if l.current().Name != "4K" {
		t.Fatalf("请求 3840 初始应 4K，实际 %s", l.current().Name)
	}
	l.fitToWidth(1920)
	if l.current().Name != "1080p" || l.current().BitrateBps != 8_000_000 {
		t.Fatalf("1920 有效宽度应降到 1080p/8M，实际 %s/%d", l.current().Name, l.current().BitrateBps)
	}
	if l.stepUp() {
		t.Fatal("按源宽度收窄后不应再升回 4K 档")
	}
	l2 := newVideoLadder(1280)
	l2.fitToWidth(1920)
	if l2.current().Name != "720p" || l2.current().BitrateBps != 4_000_000 {
		t.Fatalf("请求 1280 不应被源 1920 抬高，实际 %s/%d", l2.current().Name, l2.current().BitrateBps)
	}
	l3 := newVideoLadder(3840)
	l3.fitToWidth(0) // 无效值不动
	if l3.current().Name != "4K" {
		t.Fatalf("fitToWidth(0) 不应改档位，实际 %s", l3.current().Name)
	}
}

// 1080p 屏幕请求「原画」(max_width=3840) 时，后端按源分辨率选 1080p 档码率，
// 不会按 4K 24Mbps 起（H.264 8M）；编码尺寸仍是源 1920x1080。
func TestDesktopStreamCapsStartBitrateBySourceWidth(t *testing.T) {
	var seq atomic.Int32
	ops := &DesktopOps{
		Displays: func() (int, error) { return 1, nil },
		Bounds:   func(int) (image.Rectangle, error) { return image.Rect(0, 0, 1920, 1080), nil },
		Capture: func(int) (*image.RGBA, image.Rectangle, error) {
			img := image.NewRGBA(image.Rect(0, 0, 1920, 1080))
			v := uint8(seq.Add(1))
			for i := 0; i < len(img.Pix); i += 4 {
				img.Pix[i], img.Pix[i+3] = v, 255
			}
			return img, image.Rect(0, 0, 1920, 1080), nil
		},
	}
	type created struct{ w, h, bps, fps int }
	ch := make(chan created, 1)
	tool := &DesktopStreamTool{
		enabled: true,
		ops:     ops,
		encoderFactory: func(w, h, bps, fps int) (VideoEncoder, error) {
			select {
			case ch <- created{w, h, bps, fps}:
			default:
			}
			return &abrFakeEnc{}, nil
		},
	}
	sink := newMemStreamSink()
	baseCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := proto.WithSession(baseCtx, proto.Session{Version: proto.ToolProtocolVersionV3, DeskDatagram: true})
	done := make(chan error, 1)
	go func() {
		_, err := tool.Run(ctx, json.RawMessage(`{"max_fps":30,"max_width":3840,"codecs":["h264"]}`), sink)
		done <- err
	}()
	var got created
	select {
	case got = <-ch:
	case <-time.After(2 * time.Second):
		cancel()
		<-done
		t.Fatal("编码器未创建")
	}
	cancel()
	<-done
	if got.w != 1920 || got.h != 1080 {
		t.Fatalf("编码尺寸应保持源 1920x1080，实际 %dx%d", got.w, got.h)
	}
	if got.bps != 8_000_000 {
		t.Fatalf("1080p 源选原画起始码率应 1080p 档 8M，实际 %d", got.bps)
	}
}

// TestVideoABRNoiseFloorDoesNotPinRecovery 回归：短暂丢包触发降档后，残留低于噪底（<0.5%）的
// 衰减尾数不得阻止 ABR 在平静期后正常回升。
func TestVideoABRNoiseFloorDoesNotPinRecovery(t *testing.T) {
	abr := newVideoABR(abrConfig{
		stallFrame: 60 * time.Millisecond,
		evalWindow: 2 * time.Second,
		cutStrikes: 2,
		minCutGap:  1 * time.Second,
		growAfter:  5 * time.Second,
	})
	t0 := time.Now()
	abr.ObserveLoss(10.0, t0)
	if a := abr.ObserveLoss(10.0, t0.Add(500*time.Millisecond)); a != abrDown {
		t.Fatalf("连续高丢包应触发 abrDown，实际 %v", a)
	}
	abr.Applied(t0.Add(500 * time.Millisecond))
	// 随后持续报告极小尾数（0.1% < 0.5% 噪底），平静期满后 Observe 应允许 abrUp
	for i := 1; i <= 12; i++ {
		abr.ObserveLoss(0.1, t0.Add(time.Duration(500+i*500)*time.Millisecond))
	}
	if a := abr.Observe(0, t0.Add(7*time.Second)); a != abrUp {
		t.Fatalf("低于噪底的尾数不应阻断回升，实际 %v", a)
	}
}

type slowFamilyFakeEnc struct {
	name  string
	delay time.Duration
}

func (e *slowFamilyFakeEnc) Name() string { return e.name }
func (e *slowFamilyFakeEnc) Encode(_ *image.RGBA, forceKey bool) ([]byte, bool, error) {
	if e.delay > 0 {
		time.Sleep(e.delay)
	}
	return []byte{0, 0, 0, 1, 0x65, 0x88}, true, nil
}
func (e *slowFamilyFakeEnc) Reconfigure(_, _, _, _ int) error { return nil }
func (e *slowFamilyFakeEnc) Close()                           {}

// TestDesktopStreamSlowTripFallsBackToNextVideoFamily 回归：h265 因稳态编码超时触发慢帧熔断后，
// 剔除 h265 时必须重置熔断器，让下一帧成功切到备选 h264 编码器，而非卡死在 cb.tripped() 永久落回 JPEG。
func TestDesktopStreamSlowTripFallsBackToNextVideoFamily(t *testing.T) {
	var seq atomic.Int32
	ops := &DesktopOps{
		Displays: func() (int, error) { return 1, nil },
		Bounds:   func(int) (image.Rectangle, error) { return image.Rect(0, 0, 128, 96), nil },
		Capture: func(int) (*image.RGBA, image.Rectangle, error) {
			img := image.NewRGBA(image.Rect(0, 0, 128, 96))
			v := uint8(seq.Add(1))
			img.Pix[0], img.Pix[3] = v, 255
			return img, image.Rect(0, 0, 128, 96), nil
		},
	}
	var mu sync.Mutex
	var createdFams []string
	tool := &DesktopStreamTool{
		enabled: true,
		ops:     ops,
		videoEncoderFactory: func(fam string, _, _, _, _ int) (VideoEncoder, error) {
			mu.Lock()
			createdFams = append(createdFams, fam)
			mu.Unlock()
			if fam == "h265" {
				// 超过 120ms 慢帧阈值（cb 窗口 minSamples=5，约 6 帧触发熔断）
				return &slowFamilyFakeEnc{name: "slow-h265", delay: 135 * time.Millisecond}, nil
			}
			return &slowFamilyFakeEnc{name: "fast-h264", delay: 0}, nil
		},
	}
	sink := newMemStreamSink()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = tool.Run(ctx, json.RawMessage(`{"max_fps":30,"max_width":1280,"codecs":["h265","h264","jpeg"]}`), sink)
	}()

	gotH264 := false
	for !gotH264 {
		select {
		case pkt := <-sink.ch:
			h, payload, err := DecodeDesktopFrame(pkt)
			if err == nil && len(payload) > 0 && h.Codec == DesktopCodecH264 {
				gotH264 = true
				cancel()
			}
		case <-ctx.Done():
			break
		}
		if ctx.Err() != nil {
			break
		}
	}
	<-done
	if !gotH264 {
		mu.Lock()
		fams := append([]string(nil), createdFams...)
		mu.Unlock()
		t.Fatalf("h265 慢帧熔断后未能切换到备选 h264 编码器，创建记录=%v", fams)
	}
}
