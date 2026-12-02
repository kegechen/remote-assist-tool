package tools

import (
	"bytes"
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
