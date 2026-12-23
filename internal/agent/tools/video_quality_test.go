package tools

import (
	"image"
	"image/color"
	"testing"
)

func TestLibX264PresetByResolution(t *testing.T) {
	cases := []struct {
		w, h, fps int
		want      string
	}{
		{1280, 720, 30, "superfast"},
		{1920, 1080, 30, "superfast"},
		{1920, 1200, 30, "superfast"},
		{1920, 1201, 30, "ultrafast"},
		{2560, 1440, 30, "ultrafast"},
		{3840, 2160, 30, "ultrafast"},
		// 高帧率优先吞吐/延迟：1080p60 也回 ultrafast
		{1920, 1080, 60, "ultrafast"},
		{1280, 720, 50, "ultrafast"},
		{1280, 720, 49, "superfast"},
	}
	for _, c := range cases {
		if got := libx264Preset(c.w, c.h, c.fps); got != c.want {
			t.Errorf("libx264Preset(%d,%d,%d)=%s want %s", c.w, c.h, c.fps, got, c.want)
		}
	}
}

// 码率档位不得被 clampBitrate 的上限吃掉：否则提了档等于没提。
func TestVideoTierBitratesNotClamped(t *testing.T) {
	for _, tier := range defaultVideoTiers {
		if got := clampBitrate(tier.BitrateBps); got != tier.BitrateBps {
			t.Errorf("档位 %s 的码率 %d 被 clamp 成 %d", tier.Name, tier.BitrateBps, got)
		}
		if got := videoBitrateForFamily(tier.BitrateBps, "h264"); got != tier.BitrateBps {
			t.Errorf("h264 档位 %s 码率被改：%d -> %d", tier.Name, tier.BitrateBps, got)
		}
		// HEVC 0.65 系数后也必须高于下限、低于上限（公式本身不出界）。
		if got := videoBitrateForFamily(tier.BitrateBps, "h265"); got != tier.BitrateBps*65/100 {
			t.Errorf("h265 档位 %s 码率=%d want %d", tier.Name, got, tier.BitrateBps*65/100)
		}
	}
	// 最高档（4K）不能被上限截断，且逐档递减。
	top := newVideoLadder(3840)
	if top.current().Name != "4K" {
		t.Fatalf("3840 源应起始于 4K 档，实际 %+v", top.current())
	}
	prev := 0
	for i, tier := range defaultVideoTiers {
		if i > 0 && tier.BitrateBps >= prev {
			t.Fatalf("码率档位应逐档递减: %+v", defaultVideoTiers)
		}
		prev = tier.BitrateBps
	}
}

// TestLibX264RealEncodeArgsValid 回归：当本机存在 ffmpeg 时，用真实的 libx264 完整 start()
// 参数实际编码一帧，防止类似把 -qmax 误写成无效选项 -qpmax 导致软编启动直接失败。
func TestLibX264RealEncodeArgsValid(t *testing.T) {
	bin, encs := probeFFmpegEncoders()
	if bin == "" || !encs["libx264"] {
		t.Skip("ffmpeg 或 libx264 不可用，跳过真实 libx264 参数校验")
	}
	if !encoderUsable(bin, "libx264") {
		t.Skip("libx264 不可用")
	}
	enc := &ffmpegVideoEncoder{
		family:     "h264",
		name:       "libx264",
		w:          320,
		h:          180,
		bitrateBps: 4_000_000,
		fps:        30,
	}
	if err := enc.start(bin); err != nil {
		t.Fatalf("libx264 启动失败: %v", err)
	}
	defer enc.Close()

	img := image.NewRGBA(image.Rect(0, 0, 320, 180))
	for y := 0; y < 180; y++ {
		for x := 0; x < 320; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 128, A: 255})
		}
	}
	nal, isKey, err := enc.Encode(img, true)
	if err != nil {
		t.Fatalf("libx264 首帧编码失败（可能存在无效 ffmpeg 参数）: %v", err)
	}
	if len(nal) == 0 || !isKey {
		t.Fatalf("libx264 首帧结果异常: len=%d isKey=%v", len(nal), isKey)
	}
}
