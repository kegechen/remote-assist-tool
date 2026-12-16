package tools

import (
	"context"
	"encoding/json"
	"errors"
	"image"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// depthEnc 是能报告管线深度的假编码器：每喂一帧吐一帧，并声明管线里还压着 depth-1 帧。
type depthEnc struct {
	depth     int
	calls     int
	forceKeys []bool
}

func (e *depthEnc) Name() string { return "depth-fake" }
func (e *depthEnc) Encode(_ *image.RGBA, forceKey bool) ([]byte, bool, error) {
	e.calls++
	e.forceKeys = append(e.forceKeys, forceKey)
	// 最小合法 Annex-B SPS + PPS + IDR，payload 非空，模拟真实编码输出
	return []byte{0, 0, 0, 1, 0x67, 0x42, 0x00, 0x1E, 0, 0, 0, 1, 0x68, 0xCE, 0x3C, 0x80, 0, 0, 0, 1, 0x65, 0x88}, forceKey || e.calls == 1, nil
}
func (e *depthEnc) Reconfigure(_, _, _, _ int) error { return nil }
func (e *depthEnc) Close()                           {}
func (e *depthEnc) PipelineDepth() int               { return e.depth }

func solidRGBA(w, h int, r, g, b byte) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i] = r
		img.Pix[i+1] = g
		img.Pix[i+2] = b
		img.Pix[i+3] = 255
	}
	return img
}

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

// TestDesktopStreamSeqMonotonicAcrossLockUnlockReset 复现锁屏/解锁后画面不更新的根因：
// 1. 视频流经 DXGI 快速路径（prevImg!=nil）推高 sentSeq（远大于 fc.next）；
// 2. 锁屏切换 Default→Winlogon 触发 dxgiReleaseAll / 回退 GDI（prevImg==nil），落入 fc.checkDelta；
// 3. 锁屏静止期间 GDI 继续返回 prevImg==nil（含尾帧冲刷）；
// 4. 解锁切换 Winlogon→Default 再次返回 prevImg==nil，且画面可能回到与首帧相同的像素内容。
// 全程每帧带 payload 的 Seq 必须严格单调递增（seq[i] == seq[i-1]+1），否则 gui 重排层会把后续画面全部当迟到帧丢弃。
func TestDesktopStreamSeqMonotonicAcrossLockUnlockReset(t *testing.T) {
	rect := image.Rect(0, 0, 128, 96)
	desktopA := solidRGBA(128, 96, 10, 20, 30)
	desktopB := solidRGBA(128, 96, 40, 50, 60)
	desktopC := solidRGBA(128, 96, 70, 80, 90)
	lockScreen := solidRGBA(128, 96, 200, 210, 220)

	type capResult struct {
		img, prev *image.RGBA
		dirty     image.Rectangle
	}
	var (
		mu      sync.Mutex
		step    int
		results = []capResult{
			// 阶段 1：首帧桌面 A（venc 尚未创建，走 fc）
			{img: desktopA, prev: nil},
			// DXGI 快速路径推高 sentSeq（prev != nil，不更新 fc）
			{img: desktopB, prev: desktopA, dirty: rect},
			{img: desktopC, prev: desktopB, dirty: rect},
			// 阶段 2：锁屏（Default -> Winlogon，dxgiReleaseAll / GDI 回退，prev == nil）
			{img: lockScreen, prev: nil},
			// 锁屏静止帧（GDI 持续 prev == nil，冲刷完尾帧后应进入静止，不再循环重编）
			{img: lockScreen, prev: nil},
			{img: lockScreen, prev: nil},
			{img: lockScreen, prev: nil},
			{img: lockScreen, prev: nil},
			// 阶段 3：解锁（Winlogon -> Default，prev == nil，画面回到与首帧完全一致的 desktopA）
			{img: desktopA, prev: nil},
		}
	)

	enc := &depthEnc{depth: 1}
	tool := &DesktopStreamTool{
		enabled: true,
		ops: &DesktopOps{
			Displays: func() (int, error) { return 1, nil },
			Bounds:   func(int) (image.Rectangle, error) { return rect, nil },
			CaptureHint: func(int) (*image.RGBA, image.Rectangle, *image.RGBA, image.Rectangle, error) {
				mu.Lock()
				defer mu.Unlock()
				idx := step
				if idx >= len(results) {
					idx = len(results) - 1
				} else {
					step++
				}
				r := results[idx]
				return r.img, rect, r.prev, r.dirty, nil
			},
		},
		videoEncoderFactory: func(string, int, int, int, int) (VideoEncoder, error) { return enc, nil },
	}

	sink := newMemStreamSink()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := tool.Run(ctx, json.RawMessage(`{"max_fps":60,"codecs":["h264"]}`), sink)
		done <- err
	}()

	// 预期数据帧：desktopA(1) + desktopB(2) + desktopC(3) + lockScreen(4) + lockScreen尾帧冲刷(5) + 解锁desktopA(6) + 解锁尾帧冲刷(7)
	// 至少收到 6 个带 payload 的数据帧即可覆盖全部 3 个阶段（桌面→锁屏→解锁）。
	var seqs []uint64
	deadline := time.After(3 * time.Second)
	for len(seqs) < 6 {
		select {
		case pkt := <-sink.ch:
			h, payload, err := DecodeDesktopFrame(pkt)
			if err != nil {
				t.Fatalf("解码失败: %v", err)
			}
			if len(payload) == 0 {
				continue
			}
			seqs = append(seqs, h.Seq)
		case <-deadline:
			t.Fatalf("等待锁屏/解锁各阶段帧超时，已收到 %d 帧: %v", len(seqs), seqs)
		}
	}

	// 验证最终静止后不会陷入无限编码循环（再等 150ms 最多只允许剩余 1 帧尾帧冲刷）。
	extraData := 0
	quiet := time.After(150 * time.Millisecond)
	for {
		select {
		case pkt := <-sink.ch:
			h, payload, err := DecodeDesktopFrame(pkt)
			if err != nil {
				t.Fatalf("解码失败: %v", err)
			}
			if len(payload) > 0 {
				seqs = append(seqs, h.Seq)
				extraData++
			}
		case <-quiet:
			goto checked
		}
	}
checked:
	cancel()
	<-done

	if extraData > 2 {
		t.Fatalf("静止后不应陷入尾帧/fc 反复重编，额外发出 %d 帧: %v", extraData, seqs)
	}
	for i := 1; i < len(seqs); i++ {
		if seqs[i] != seqs[i-1]+1 {
			t.Fatalf("帧序号非严格递增（重排层会丢弃倒退帧导致画面卡死）: seqs=%v (index %d: %d -> %d)",
				seqs, i, seqs[i-1], seqs[i])
		}
	}
}

// TestDesktopStreamTransientCaptureErrorRecovers 验证锁屏/解锁切换桌面瞬间出现短暂抓屏失败时，
// 推流不会立刻中止，恢复后强制补发关键帧且序号继续单调递增。
func TestDesktopStreamTransientCaptureErrorRecovers(t *testing.T) {
	oldWait, oldMax := desktopStreamCaptureRetryWait, desktopStreamCaptureMaxRetries
	desktopStreamCaptureRetryWait = 5 * time.Millisecond
	desktopStreamCaptureMaxRetries = 5
	t.Cleanup(func() {
		desktopStreamCaptureRetryWait = oldWait
		desktopStreamCaptureMaxRetries = oldMax
	})

	rect := image.Rect(0, 0, 128, 96)
	imgA := solidRGBA(128, 96, 10, 20, 30)
	imgB := solidRGBA(128, 96, 200, 180, 160)

	var calls atomic.Int32
	enc := &depthEnc{depth: 0}
	tool := &DesktopStreamTool{
		enabled: true,
		ops: &DesktopOps{
			Displays: func() (int, error) { return 1, nil },
			Bounds:   func(int) (image.Rectangle, error) { return rect, nil },
			CaptureHint: func(int) (*image.RGBA, image.Rectangle, *image.RGBA, image.Rectangle, error) {
				c := calls.Add(1)
				switch {
				case c == 1:
					return imgA, rect, nil, image.Rectangle{}, nil
				case c <= 4:
					return nil, image.Rectangle{}, nil, image.Rectangle{}, errors.New("BitBlt: transient desktop switch")
				default:
					return imgB, rect, nil, image.Rectangle{}, nil
				}
			},
		},
		videoEncoderFactory: func(string, int, int, int, int) (VideoEncoder, error) { return enc, nil },
	}

	sink := newMemStreamSink()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := tool.Run(ctx, json.RawMessage(`{"max_fps":60,"codecs":["h264"]}`), sink)
		done <- err
	}()

	var got []DesktopFrameHeader
	deadline := time.After(2 * time.Second)
	for len(got) < 2 {
		select {
		case err := <-done:
			t.Fatalf("短暂抓屏失败不应中止推流: %v", err)
		case pkt := <-sink.ch:
			h, payload, err := DecodeDesktopFrame(pkt)
			if err != nil {
				t.Fatalf("解码失败: %v", err)
			}
			if len(payload) == 0 {
				continue
			}
			got = append(got, h)
		case <-deadline:
			t.Fatalf("等待恢复帧超时，已收到 %d 帧", len(got))
		}
	}
	cancel()
	<-done

	if got[1].Seq != got[0].Seq+1 {
		t.Fatalf("恢复帧序号应严格递增: %d -> %d", got[0].Seq, got[1].Seq)
	}
	if got[1].Flags&DesktopFlagKeyframe == 0 {
		t.Fatalf("抓屏恢复后首帧应为关键帧，flags=%#x", got[1].Flags)
	}
}

// TestDesktopStreamPersistentCaptureErrorFails 验证持续抓屏失败超过容忍上限时仍返回 capture failed。
func TestDesktopStreamPersistentCaptureErrorFails(t *testing.T) {
	oldWait, oldMax := desktopStreamCaptureRetryWait, desktopStreamCaptureMaxRetries
	desktopStreamCaptureRetryWait = 2 * time.Millisecond
	desktopStreamCaptureMaxRetries = 3
	t.Cleanup(func() {
		desktopStreamCaptureRetryWait = oldWait
		desktopStreamCaptureMaxRetries = oldMax
	})

	rect := image.Rect(0, 0, 128, 96)
	imgA := solidRGBA(128, 96, 10, 20, 30)
	var calls atomic.Int32
	tool := &DesktopStreamTool{
		enabled: true,
		ops: &DesktopOps{
			Displays: func() (int, error) { return 1, nil },
			Bounds:   func(int) (image.Rectangle, error) { return rect, nil },
			Capture: func(int) (*image.RGBA, image.Rectangle, error) {
				if calls.Add(1) == 1 {
					return imgA, rect, nil
				}
				return nil, image.Rectangle{}, errors.New("BitBlt: locked")
			},
		},
	}

	sink := newMemStreamSink()
	_, err := tool.Run(context.Background(), json.RawMessage(`{"max_fps":60}`), sink)
	if err == nil || !strings.Contains(err.Error(), "capture failed") {
		t.Fatalf("持续抓屏失败应返回 capture failed，实际: %v", err)
	}
}

type switchTestEnc struct {
	mu           sync.Mutex
	failAt       int
	reconfErr    error
	calls        int
	reconfCalls  int
	forceKeys    []bool
	lastW, lastH int
}

func (e *switchTestEnc) Name() string { return "switch-fake" }
func (e *switchTestEnc) Encode(img *image.RGBA, forceKey bool) ([]byte, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls++
	e.forceKeys = append(e.forceKeys, forceKey)
	if e.failAt > 0 && e.calls >= e.failAt {
		return nil, false, errors.New("simulated encode error")
	}
	return []byte{0, 0, 0, 1, 0x67, 0x42, 0x00, 0x1E, 0, 0, 0, 1, 0x68, 0xCE, 0x3C, 0x80, 0, 0, 0, 1, 0x65, 0x88}, forceKey, nil
}
func (e *switchTestEnc) Reconfigure(w, h, _, _ int) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.reconfCalls++
	if e.reconfErr != nil {
		return e.reconfErr
	}
	e.lastW, e.lastH = w, h
	return nil
}
func (e *switchTestEnc) Close() {}

// TestDesktopStreamCodecSwitchAndReconfigureForceKeyframe 验证：
// 1. H.265 失败降级当帧走 JPEG 后，下一帧新建 H.264 编码器首帧仍必须传入 forceKey=true；
// 2. 分辨率变化触发 Reconfigure 成功后，重配后的首帧同样传入 forceKey=true；
// 3. 整条链路帧序号全程严格递增。
func TestDesktopStreamCodecSwitchAndReconfigureForceKeyframe(t *testing.T) {
	r1 := image.Rect(0, 0, 128, 96)
	r2 := image.Rect(0, 0, 160, 120)
	f1 := solidRGBA(128, 96, 10, 20, 30)
	f2 := solidRGBA(128, 96, 40, 50, 60)
	f3 := solidRGBA(128, 96, 70, 80, 90)
	f4 := solidRGBA(160, 120, 100, 110, 120)

	type capStep struct {
		img  *image.RGBA
		rect image.Rectangle
	}
	steps := []capStep{
		{img: f1, rect: r1}, // H.265 第 1 帧成功
		{img: f2, rect: r1}, // H.265 第 2 帧失败 → 同帧回落 JPEG 全帧
		{img: f3, rect: r1}, // 新建 H.264 编码器 → 首帧应 forceKey=true
		{img: f4, rect: r2}, // 分辨率变化 → H.264 Reconfigure → 首帧应 forceKey=true
	}
	var (
		mu   sync.Mutex
		step int
	)

	h265Enc := &switchTestEnc{failAt: 2}
	h264Enc := &switchTestEnc{}
	tool := &DesktopStreamTool{
		enabled: true,
		ops: &DesktopOps{
			Displays: func() (int, error) { return 1, nil },
			Bounds:   func(int) (image.Rectangle, error) { return r1, nil },
			Capture: func(int) (*image.RGBA, image.Rectangle, error) {
				mu.Lock()
				defer mu.Unlock()
				idx := step
				if idx >= len(steps) {
					idx = len(steps) - 1
				} else {
					step++
				}
				return steps[idx].img, steps[idx].rect, nil
			},
		},
		videoEncoderFactory: func(codec string, w, h, _, _ int) (VideoEncoder, error) {
			if codec == "h265" {
				h265Enc.lastW, h265Enc.lastH = w, h
				return h265Enc, nil
			}
			h264Enc.lastW, h264Enc.lastH = w, h
			return h264Enc, nil
		},
	}

	sink := newMemStreamSink()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := tool.Run(ctx, json.RawMessage(`{"max_fps":60,"codecs":["h265","h264","jpeg"]}`), sink)
		done <- err
	}()

	var hdrs []DesktopFrameHeader
	deadline := time.After(3 * time.Second)
	for len(hdrs) < 4 {
		select {
		case pkt := <-sink.ch:
			h, payload, err := DecodeDesktopFrame(pkt)
			if err != nil {
				t.Fatalf("解码失败: %v", err)
			}
			if len(payload) == 0 {
				continue
			}
			hdrs = append(hdrs, h)
		case <-deadline:
			t.Fatalf("等待 4 帧超时，已收到 %d 帧: %+v", len(hdrs), hdrs)
		}
	}
	cancel()
	<-done

	if hdrs[0].Codec != DesktopCodecH265 || hdrs[1].Codec != DesktopCodecJPEG ||
		hdrs[2].Codec != DesktopCodecH264 || hdrs[3].Codec != DesktopCodecH264 {
		t.Fatalf("期望编码切换顺序 H265->JPEG->H264->H264，实际: %d->%d->%d->%d",
			hdrs[0].Codec, hdrs[1].Codec, hdrs[2].Codec, hdrs[3].Codec)
	}
	for i := 1; i < len(hdrs); i++ {
		if hdrs[i].Seq != hdrs[i-1].Seq+1 {
			t.Fatalf("切换/重配过程序号不连续: %d -> %d", hdrs[i-1].Seq, hdrs[i].Seq)
		}
	}
	h264Enc.mu.Lock()
	defer h264Enc.mu.Unlock()
	if len(h264Enc.forceKeys) < 2 || !h264Enc.forceKeys[0] || !h264Enc.forceKeys[1] {
		t.Fatalf("切到 H.264 首帧与 Reconfigure 后首帧均应 forceKey=true，实际 forceKeys=%v reconfCalls=%d",
			h264Enc.forceKeys, h264Enc.reconfCalls)
	}
	if h264Enc.reconfCalls != 1 || h264Enc.lastW != 160 || h264Enc.lastH != 120 {
		t.Fatalf("应触发一次 Reconfigure(160x120)，实际 calls=%d size=%dx%d",
			h264Enc.reconfCalls, h264Enc.lastW, h264Enc.lastH)
	}
}
