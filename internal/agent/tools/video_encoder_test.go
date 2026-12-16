package tools

import (
	"bytes"
	"image"
	"testing"
	"time"
)

func TestAnnexBNALUtils(t *testing.T) {
	sps := []byte{0x67, 0x42, 0x00, 0x1E}
	pps := []byte{0x68, 0xCE, 0x3C, 0x80}
	idr := []byte{0x65, 0x88, 0x84, 0x01}
	pframe := []byte{0x41, 0x9A, 0x22}

	stream := make([]byte, 0, 64)
	stream = append(stream, 0, 0, 0, 1)
	stream = append(stream, sps...)
	stream = append(stream, 0, 0, 1)
	stream = append(stream, pps...)
	stream = append(stream, 0, 0, 0, 1)
	stream = append(stream, idr...)

	nals := splitAnnexBNALs(stream)
	if len(nals) != 3 {
		t.Fatalf("应拆出 3 个 NAL，实际 %d", len(nals))
	}
	if !annexBHasIDR(stream) {
		t.Fatal("应识别出 IDR 帧")
	}
	gotSPS, gotPPS := extractSPSPPS(stream)
	if !bytes.Equal(gotSPS, sps) || !bytes.Equal(gotPPS, pps) {
		t.Fatalf("SPS/PPS 提取不匹配: sps=%x pps=%x", gotSPS, gotPPS)
	}

	// 仅有 IDR 缺少 SPS/PPS 时自动前置补齐
	idrOnly := append([]byte{0, 0, 0, 1}, idr...)
	fixed := ensureSPSPPSBeforeIDR(idrOnly, sps, pps)
	fSPS, fPPS := extractSPSPPS(fixed)
	if !bytes.Equal(fSPS, sps) || !bytes.Equal(fPPS, pps) || !annexBHasIDR(fixed) {
		t.Fatalf("补齐后应同时包含 SPS+PPS+IDR: %x", fixed)
	}

	// 非关键帧不应识别为 IDR
	pOnly := append([]byte{0, 0, 0, 1}, pframe...)
	if annexBHasIDR(pOnly) {
		t.Fatal("P 帧不应误判为 IDR")
	}
}

func TestEncoderCircuitBreaker(t *testing.T) {
	// 1. 连续失败达到阈值 → 熔断
	cb := newEncoderCircuitBreaker(3, 10, 45*time.Millisecond)
	cb.recordFailure()
	cb.recordFailure()
	if cb.tripped() {
		t.Fatal("未达连续失败阈值不应熔断")
	}
	cb.recordSuccess(10 * time.Millisecond) // 成功清零连败
	cb.recordFailure()
	cb.recordFailure()
	if cb.tripped() {
		t.Fatal("成功清零后 2 次失败不应熔断")
	}
	cb.recordFailure()
	if !cb.tripped() {
		t.Fatal("连续 3 次失败后应触发熔断")
	}

	// 2. 滑动窗口高耗时 → 熔断
	cb2 := newEncoderCircuitBreaker(10, 10, 40*time.Millisecond)
	for i := 0; i < 10; i++ {
		cb2.recordSuccess(60 * time.Millisecond)
	}
	if !cb2.tripped() {
		t.Fatal("滑动窗口耗时持续超阈值应触发熔断")
	}
}

func TestBitrateThrottleAndIDRGate(t *testing.T) {
	now := time.Now()
	bt := newBitrateThrottle(2_000_000)
	// 变化 <5% 不触发重配
	if bt.shouldApply(2_050_000, now) {
		t.Fatal("码率变化 <5% 不应触发重配")
	}
	// 降码率 >5% 立即生效
	if !bt.shouldApply(1_500_000, now) {
		t.Fatal("降码率应立即生效")
	}
	bt.applied(1_500_000, now)
	// 升码率 3s 内节流
	if bt.shouldApply(2_500_000, now.Add(1*time.Second)) {
		t.Fatal("升码率 3s 内应被节流")
	}
	if !bt.shouldApply(2_500_000, now.Add(3500*time.Millisecond)) {
		t.Fatal("超过 3s 后升码率应放行")
	}

	// IDR 门控防风暴
	gate := newIDRGate(250 * time.Millisecond)
	if !gate.allow(now) {
		t.Fatal("首次 IDR 应放行")
	}
	if gate.allow(now.Add(100 * time.Millisecond)) {
		t.Fatal("间隔内重复 IDR 应被拦截")
	}
	if !gate.allow(now.Add(300 * time.Millisecond)) {
		t.Fatal("超过最小间隔后应放行 IDR")
	}
}

func TestVideoResolutionLadderHysteresis(t *testing.T) {
	l := newVideoLadder(1920)
	initTier := l.current()
	if initTier.MaxWidth != 1920 {
		t.Fatalf("1920 源应起始于 1080p 档，实际 %+v", initTier)
	}
	// 拥塞降档
	l.stepDown()
	if l.current().MaxWidth >= initTier.MaxWidth {
		t.Fatalf("stepDown 后应降档: %+v", l.current())
	}
	// 恢复升档不超过用户上限
	l.stepUp()
	l.stepUp()
	if l.current().MaxWidth > 1920 {
		t.Fatalf("stepUp 不应超过用户上限 1920: %+v", l.current())
	}
}

func TestHEVCAnnexBNALUtils(t *testing.T) {
	// HEVC NAL header: (nalType << 1)
	// VPS=32 (0x40), SPS=33 (0x42), PPS=34 (0x44), IDR_W_RADL=19 (0x26), TRAIL_R=1 (0x02)
	vps := []byte{0x40, 0x01, 0x0C, 0x01}
	sps := []byte{0x42, 0x01, 0x01, 0x01}
	pps := []byte{0x44, 0x01, 0xC1, 0x72}
	idr := []byte{0x26, 0x01, 0xAF, 0x08}
	pfr := []byte{0x02, 0x01, 0xD0, 0x11}

	stream := make([]byte, 0, 64)
	stream = append(stream, 0, 0, 0, 1)
	stream = append(stream, vps...)
	stream = append(stream, 0, 0, 0, 1)
	stream = append(stream, sps...)
	stream = append(stream, 0, 0, 1)
	stream = append(stream, pps...)
	stream = append(stream, 0, 0, 0, 1)
	stream = append(stream, idr...)

	if !hevcHasIDR(stream) {
		t.Fatal("应识别出 HEVC IDR 帧")
	}
	gotVPS, gotSPS, gotPPS := extractHEVCParamSets(stream)
	if !bytes.Equal(gotVPS, vps) || !bytes.Equal(gotSPS, sps) || !bytes.Equal(gotPPS, pps) {
		t.Fatalf("HEVC VPS/SPS/PPS 提取不匹配: vps=%x sps=%x pps=%x", gotVPS, gotSPS, gotPPS)
	}
	idrOnly := append([]byte{0, 0, 0, 1}, idr...)
	fixed := ensureHEVCParamSetsBeforeIDR(idrOnly, vps, sps, pps)
	fVPS, fSPS, fPPS := extractHEVCParamSets(fixed)
	if !bytes.Equal(fVPS, vps) || !bytes.Equal(fSPS, sps) || !bytes.Equal(fPPS, pps) || !hevcHasIDR(fixed) {
		t.Fatalf("补齐后应包含 VPS+SPS+PPS+IDR: %x", fixed)
	}
	pOnly := append([]byte{0, 0, 0, 1}, pfr...)
	if hevcHasIDR(pOnly) {
		t.Fatal("HEVC 非关键帧不应误判为 IDR")
	}
}

func TestMdatToAnnexBHandlesAnnexBNativeMdat(t *testing.T) {
	// 部分硬件编码器（远端实测 ffmpeg 4.1.9 + hevc_vaapi/h264_vaapi，movflags=
	// frag_every_frame）写出的 mdat 直接就是 Annex-B 起始码，而不是 AVCC 长度前缀。
	// 若一律按 AVCC 拆，会被 00 00 00 01 解释成「长度 1」，只剩一个 AUD 字节，
	// 关键帧与参数集全部丢失 → 前端拿不到 keyframe → 画面永远不出现。
	hevcAnnexB := []byte{
		0, 0, 0, 1, 0x46, 0x01, 0x10, // AUD_NUT
		0, 0, 0, 1, 0x40, 0x01, 0x0C, 0x01, // VPS (32)
		0, 0, 0, 1, 0x42, 0x01, 0x01, 0x01, // SPS (33)
		0, 0, 0, 1, 0x44, 0x01, 0xC1, 0x72, // PPS (34)
		0, 0, 0, 1, 0x26, 0x01, 0xAF, 0x08, 0x11, 0x22, // IDR_W_RADL (19)
	}
	got := mdatToAnnexB(hevcAnnexB)
	if !hevcHasIDR(got) {
		t.Fatalf("Annex-B mdat 应保留 IDR，实际输出 %d 字节: %x", len(got), got)
	}
	vps, sps, pps := extractHEVCParamSets(got)
	if len(vps) == 0 || len(sps) == 0 || len(pps) == 0 {
		t.Fatalf("Annex-B mdat 应保留 VPS/SPS/PPS: %x", got)
	}

	// h264_vaapi 同理：起始码 mdat 里的 SPS/PPS/IDR 必须保留
	avcAnnexB := []byte{
		0, 0, 0, 1, 0x67, 0x64, 0x40, 0x1F, // SPS
		0, 0, 0, 1, 0x68, 0xEE, 0x3C, 0x80, // PPS
		0, 0, 0, 1, 0x65, 0x88, 0x84, 0x01, // IDR
	}
	got264 := mdatToAnnexB(avcAnnexB)
	if !annexBHasIDR(got264) {
		t.Fatalf("Annex-B mdat 应保留 H.264 IDR，实际输出 %d 字节: %x", len(got264), got264)
	}
	if sps, pps := extractSPSPPS(got264); len(sps) == 0 || len(pps) == 0 {
		t.Fatalf("Annex-B mdat 应保留 SPS/PPS: %x", got264)
	}

	// AVCC 长度前缀格式必须照旧正确处理
	avcc := []byte{
		0, 0, 0, 4, 0x42, 0x01, 0x01, 0x01, // 4 字节 NAL
		0, 0, 0, 6, 0x26, 0x01, 0xAF, 0x08, 0x11, 0x22, // 6 字节 NAL
	}
	gotAvcc := mdatToAnnexB(avcc)
	if !hevcHasIDR(gotAvcc) || len(gotAvcc) != 4+4+4+6 {
		t.Fatalf("AVCC mdat 解析回归: %x", gotAvcc)
	}
}

func TestSelectVideoCodecNameH265AndH264(t *testing.T) {
	avail := map[string]bool{"hevc_mf": true, "libx265": true, "h264_mf": true, "libx264": true}
	if got := selectVideoCodecName("h265", "libx265", avail, alwaysUsable); got != "libx265" {
		t.Fatalf("h265 显式覆盖失败: %s", got)
	}
	if got := selectVideoCodecName("h264", "", avail, alwaysUsable); got != "libx264" {
		t.Fatalf("h264 默认应选 libx264: %s", got)
	}
	if got := selectVideoCodecName("h265", "off", avail, alwaysUsable); got != "" {
		t.Fatalf("off 应禁用编码器: %s", got)
	}
}

func TestFFmpegRealEncodeH264AndH265(t *testing.T) {
	if findFFmpegBinary() == "" {
		t.Skip("no ffmpeg installed")
	}
	img := image.NewRGBA(image.Rect(0, 0, 320, 240))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i] = 80
		img.Pix[i+1] = 160
		img.Pix[i+2] = 220
		img.Pix[i+3] = 255
	}
	for _, fam := range []string{"h264", "h265"} {
		t.Run(fam, func(t *testing.T) {
			enc, err := newSystemVideoEncoder(fam, 320, 240, 1_000_000, 30)
			if err != nil {
				t.Skipf("%s unavailable: %v", fam, err)
			}
			defer enc.Close()
			for i := 0; i < 3; i++ {
				img.Pix[i*16] = byte(50 + i*60)
				t0 := time.Now()
				nal, isKey, err := enc.Encode(img, i == 0)
				if err != nil {
					t.Fatalf("%s frame %d encode failed (%s): %v", fam, i, enc.Name(), err)
				}
				if len(nal) == 0 {
					t.Fatalf("%s frame %d empty", fam, i)
				}
				if i == 0 && !isKey {
					t.Fatalf("%s first frame should be keyframe", fam)
				}
				t.Logf("%s (%s) frame %d: key=%v bytes=%d cost=%v", fam, enc.Name(), i, isKey, len(nal), time.Since(t0))
			}
		})
	}
}

// TestFFmpegReconfigureClearsCachedParamSets 验证 Reconfigure 重启新分辨率编码器前
// 必须清空旧的 cachedVPS/SPS/PPS 与 pipeDepth，避免把旧分辨率参数集拼接到新流 IDR 前。
func TestFFmpegReconfigureClearsCachedParamSets(t *testing.T) {
	ffmpegProbeMu.Lock()
	oldProbed, oldPath, oldEnc := ffmpegProbed, ffmpegPath, ffmpegEncoders
	ffmpegProbed, ffmpegPath, ffmpegEncoders = true, "", nil
	ffmpegProbeMu.Unlock()
	t.Cleanup(func() {
		ffmpegProbeMu.Lock()
		ffmpegProbed, ffmpegPath, ffmpegEncoders = oldProbed, oldPath, oldEnc
		ffmpegProbeMu.Unlock()
	})

	enc := &ffmpegVideoEncoder{
		family:    "h265",
		name:      "libx265",
		w:         1280,
		h:         720,
		primed:    true,
		pipeDepth: 4,
		cachedVPS: []byte{0x40, 0x01},
		cachedSPS: []byte{0x42, 0x01},
		cachedPPS: []byte{0x44, 0x01},
	}
	// 无可用 ffmpeg 时 Reconfigure 会返回 errNoVideoEncoder，但在此之前必须已完成旧状态清零。
	if err := enc.Reconfigure(1920, 1080, 2_000_000, 30); err != errNoVideoEncoder {
		t.Fatalf("期望 errNoVideoEncoder，实际: %v", err)
	}
	if enc.primed || enc.pipeDepth != 0 {
		t.Fatalf("Reconfigure 后 primed=%v pipeDepth=%d，应全部清零", enc.primed, enc.pipeDepth)
	}
	if enc.cachedVPS != nil || enc.cachedSPS != nil || enc.cachedPPS != nil {
		t.Fatalf("Reconfigure 后旧参数集应清空，实际 vps=%v sps=%v pps=%v",
			enc.cachedVPS, enc.cachedSPS, enc.cachedPPS)
	}
}
