package tools

import (
	"errors"
	"image"
	"sort"
	"time"
)

// errNoVideoEncoder 表示当前环境无可用 H.264 编码器，上层应透明保持纯 Go JPEG/Delta 基线。
var errNoVideoEncoder = errors.New("no available h264 video encoder")

// VideoEncoder 统一视频编码抽象（输出 Annex-B H.264 码流，关键帧前带 SPS/PPS）。
type VideoEncoder interface {
	Name() string
	Encode(rgba *image.RGBA, forceIDR bool) (annexB []byte, isKey bool, err error)
	Reconfigure(w, h, bitrateBps, fps int) error
	Close()
}

// ---------- Annex-B H.264 NAL 工具 ----------

// splitAnnexBNALs 按 3 字节 (00 00 01) 或 4 字节 (00 00 00 01) 起始码拆分 Annex-B 码流，
// 返回不含起始码的各 NAL 切片视图。
func splitAnnexBNALs(b []byte) [][]byte {
	var out [][]byte
	n := len(b)
	i := 0
	findStart := func(from int) (pos, scLen int) {
		for j := from; j+2 < n; j++ {
			if b[j] == 0 && b[j+1] == 0 {
				if b[j+2] == 1 {
					return j, 3
				}
				if j+3 < n && b[j+2] == 0 && b[j+3] == 1 {
					return j, 4
				}
			}
		}
		return -1, 0
	}
	pos, scLen := findStart(i)
	for pos >= 0 {
		start := pos + scLen
		nextPos, nextLen := findStart(start)
		end := n
		if nextPos >= 0 {
			end = nextPos
		}
		if start < end {
			out = append(out, b[start:end])
		}
		pos, scLen = nextPos, nextLen
	}
	return out
}

func nalType(nal []byte) byte {
	if len(nal) == 0 {
		return 0
	}
	return nal[0] & 0x1F
}

func annexBHasIDR(b []byte) bool {
	for _, nal := range splitAnnexBNALs(b) {
		if nalType(nal) == 5 {
			return true
		}
	}
	return false
}

func extractSPSPPS(b []byte) (sps, pps []byte) {
	for _, nal := range splitAnnexBNALs(b) {
		switch nalType(nal) {
		case 7:
			if sps == nil {
				sps = append([]byte(nil), nal...)
			}
		case 8:
			if pps == nil {
				pps = append([]byte(nil), nal...)
			}
		}
	}
	return sps, pps
}

// ensureSPSPPSBeforeIDR 确保包含 IDR 的关键帧前已携带 SPS 与 PPS（WebCodecs / MP4 封装必需）。
func ensureSPSPPSBeforeIDR(frame, cachedSPS, cachedPPS []byte) []byte {
	if !annexBHasIDR(frame) || len(cachedSPS) == 0 || len(cachedPPS) == 0 {
		return frame
	}
	hasSPS, hasPPS := false, false
	for _, nal := range splitAnnexBNALs(frame) {
		switch nalType(nal) {
		case 7:
			hasSPS = true
		case 8:
			hasPPS = true
		}
	}
	if hasSPS && hasPPS {
		return frame
	}
	out := make([]byte, 0, 8+len(cachedSPS)+len(cachedPPS)+len(frame))
	if !hasSPS {
		out = append(out, 0, 0, 0, 1)
		out = append(out, cachedSPS...)
	}
	if !hasPPS {
		out = append(out, 0, 0, 0, 1)
		out = append(out, cachedPPS...)
	}
	out = append(out, frame...)
	return out
}

// ---------- HEVC (H.265) Annex-B NAL 工具 ----------

func hevcNALType(nal []byte) byte {
	if len(nal) < 2 {
		return 0
	}
	return (nal[0] >> 1) & 0x3F
}

func hevcHasIDR(b []byte) bool {
	for _, nal := range splitAnnexBNALs(b) {
		nt := hevcNALType(nal)
		// IDR_W_RADL(19), IDR_N_LP(20), CRA_NUT(21)
		if nt == 19 || nt == 20 || nt == 21 {
			return true
		}
	}
	return false
}

func extractHEVCParamSets(b []byte) (vps, sps, pps []byte) {
	for _, nal := range splitAnnexBNALs(b) {
		switch hevcNALType(nal) {
		case 32: // VPS
			if vps == nil {
				vps = append([]byte(nil), nal...)
			}
		case 33: // SPS
			if sps == nil {
				sps = append([]byte(nil), nal...)
			}
		case 34: // PPS
			if pps == nil {
				pps = append([]byte(nil), nal...)
			}
		}
	}
	return vps, sps, pps
}

// ensureHEVCParamSetsBeforeIDR 确保 HEVC 关键帧前携带 VPS/SPS/PPS（WebCodecs / fMP4 封装必需）。
func ensureHEVCParamSetsBeforeIDR(frame, cachedVPS, cachedSPS, cachedPPS []byte) []byte {
	if !hevcHasIDR(frame) || len(cachedVPS) == 0 || len(cachedSPS) == 0 || len(cachedPPS) == 0 {
		return frame
	}
	hasVPS, hasSPS, hasPPS := false, false, false
	for _, nal := range splitAnnexBNALs(frame) {
		switch hevcNALType(nal) {
		case 32:
			hasVPS = true
		case 33:
			hasSPS = true
		case 34:
			hasPPS = true
		}
	}
	if hasVPS && hasSPS && hasPPS {
		return frame
	}
	out := make([]byte, 0, 12+len(cachedVPS)+len(cachedSPS)+len(cachedPPS)+len(frame))
	if !hasVPS {
		out = append(out, 0, 0, 0, 1)
		out = append(out, cachedVPS...)
	}
	if !hasSPS {
		out = append(out, 0, 0, 0, 1)
		out = append(out, cachedSPS...)
	}
	if !hasPPS {
		out = append(out, 0, 0, 0, 1)
		out = append(out, cachedPPS...)
	}
	out = append(out, frame...)
	return out
}

// ---------- 硬编耗时滑动窗口熔断器 ----------

// encoderCircuitBreaker 监控编码器连续失败与滑动窗口 P90 耗时；一旦超限即 latch 熔断，
// 触发流内无缝回落纯 Go JPEG/Delta，避免显卡驱动异常或软编过载导致画面卡死。
type encoderCircuitBreaker struct {
	maxFailStreak int
	windowSize    int
	maxP90Latency time.Duration

	failStreak int
	samples    []time.Duration
	cursor     int
	filled     int
	latch      bool
}

func newEncoderCircuitBreaker(maxFailStreak, windowSize int, maxP90 time.Duration) *encoderCircuitBreaker {
	if maxFailStreak <= 0 {
		maxFailStreak = 10
	}
	if windowSize <= 0 {
		windowSize = 120
	}
	if maxP90 <= 0 {
		maxP90 = 45 * time.Millisecond
	}
	return &encoderCircuitBreaker{
		maxFailStreak: maxFailStreak,
		windowSize:    windowSize,
		maxP90Latency: maxP90,
		samples:       make([]time.Duration, windowSize),
	}
}

func (cb *encoderCircuitBreaker) recordFailure() {
	cb.failStreak++
	if cb.failStreak >= cb.maxFailStreak {
		cb.latch = true
	}
}

func (cb *encoderCircuitBreaker) recordSuccess(d time.Duration) {
	cb.failStreak = 0
	cb.samples[cb.cursor] = d
	cb.cursor = (cb.cursor + 1) % cb.windowSize
	if cb.filled < cb.windowSize {
		cb.filled++
	}
	if cb.filled < cb.windowSize {
		return
	}
	cp := make([]time.Duration, cb.filled)
	copy(cp, cb.samples[:cb.filled])
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	p90 := cp[(cb.filled*90)/100-1]
	if p90 > cb.maxP90Latency {
		cb.latch = true
	}
}

func (cb *encoderCircuitBreaker) tripped() bool { return cb.latch }

// ---------- 码率节流与按需 IDR 门控 ----------

const (
	bitrateMinChangePercent = 5
	bitrateRaiseMinInterval = 3 * time.Second
	bitrateMinBps           = 100_000
	bitrateMaxBps           = 30_000_000
)

type bitrateThrottle struct {
	curBps      int
	lastRaiseAt time.Time
}

func newBitrateThrottle(initBps int) *bitrateThrottle {
	return &bitrateThrottle{curBps: clampBitrate(initBps)}
}

func clampBitrate(bps int) int {
	if bps < bitrateMinBps {
		return bitrateMinBps
	}
	if bps > bitrateMaxBps {
		return bitrateMaxBps
	}
	return bps
}

// videoBitrateForFamily 按编码家族调整目标码率：HEVC 在同画质下约省 35%
// （本机实测 1080p HEVC 2 Mbps 的 VMAF 约等于 x264 3 Mbps），因此阶梯码率乘 0.65；
// H.264 保持原值。下限仍由 clampBitrate 兜底。
func videoBitrateForFamily(bps int, family string) int {
	if family == "h265" || family == "hevc" {
		bps = bps * 65 / 100
	}
	return clampBitrate(bps)
}

func (bt *bitrateThrottle) shouldApply(targetBps int, now time.Time) bool {
	targetBps = clampBitrate(targetBps)
	if bt.curBps <= 0 {
		return true
	}
	diff := targetBps - bt.curBps
	if diff < 0 {
		diff = -diff
	}
	if diff*100 < bt.curBps*bitrateMinChangePercent {
		return false
	}
	if targetBps > bt.curBps && !bt.lastRaiseAt.IsZero() && now.Sub(bt.lastRaiseAt) < bitrateRaiseMinInterval {
		return false
	}
	return true
}

func (bt *bitrateThrottle) applied(bps int, now time.Time) {
	bps = clampBitrate(bps)
	if bps > bt.curBps || bt.lastRaiseAt.IsZero() {
		bt.lastRaiseAt = now
	}
	bt.curBps = bps
}

type idrGate struct {
	minInterval time.Duration
	lastAt      time.Time
}

func newIDRGate(minInterval time.Duration) *idrGate {
	if minInterval <= 0 {
		minInterval = 250 * time.Millisecond
	}
	return &idrGate{minInterval: minInterval}
}

func (g *idrGate) allow(now time.Time) bool {
	if !g.lastAt.IsZero() && now.Sub(g.lastAt) < g.minInterval {
		return false
	}
	g.lastAt = now
	return true
}

// ---------- 自适应清晰度梯子 ----------

type videoTier struct {
	Name       string
	MaxWidth   int
	BitrateBps int
}

// defaultVideoTiers 清晰度/码率阶梯（从高到低）。ABR 按此逐档降/升，档位同时决定有效
// 缩放宽度与目标码率。末尾两档（480p/360p）给慢上行/弱网兜底：原阶梯最低 800px/1.5Mbps
// 在 0.4~1Mbps 的链路上还是放不下，帧会被背压拖到个位数帧率。
var defaultVideoTiers = []videoTier{
	{Name: "4K", MaxWidth: 3840, BitrateBps: 24_000_000},
	{Name: "2K", MaxWidth: 2560, BitrateBps: 14_000_000},
	{Name: "1080p", MaxWidth: 1920, BitrateBps: 8_000_000},
	{Name: "720p", MaxWidth: 1280, BitrateBps: 4_000_000},
	{Name: "480p", MaxWidth: 854, BitrateBps: 1_500_000},
	{Name: "360p", MaxWidth: 640, BitrateBps: 500_000},
}

type videoResolutionLadder struct {
	tiers  []videoTier
	topIdx int
	curIdx int
}

func newVideoLadder(maxWidth int) *videoResolutionLadder {
	top := len(defaultVideoTiers) - 1
	for i, tier := range defaultVideoTiers {
		if tier.MaxWidth <= maxWidth {
			top = i
			break
		}
	}
	return &videoResolutionLadder{
		tiers:  defaultVideoTiers,
		topIdx: top,
		curIdx: top,
	}
}

func (l *videoResolutionLadder) current() videoTier {
	return l.tiers[l.curIdx]
}

// fitToWidth 按实际有效画面宽度（源分辨率与请求 MaxWidth 的较小者）压低起始档位，
// 只影响 BitrateBps 选择，不改缩放尺寸（缩放仍按用户请求 MaxWidth）。例如 1080p 屏幕
// 选「原画」时请求 MaxWidth=3840，仍按 1080p 档 8Mbps（H.265 5.2Mbps）起，而不是拿
// 4K 档 24Mbps 把可靠流上行塞满。只降不升：请求本身更窄时保持请求对应的更窄档。
func (l *videoResolutionLadder) fitToWidth(effWidth int) {
	if effWidth <= 0 {
		return
	}
	idx := len(l.tiers) - 1
	for i, t := range l.tiers {
		if t.MaxWidth <= effWidth {
			idx = i
			break
		}
	}
	if idx > l.topIdx {
		l.topIdx = idx
		l.curIdx = idx
	}
}

func (l *videoResolutionLadder) stepDown() bool {
	if l.curIdx+1 < len(l.tiers) {
		l.curIdx++
		return true
	}
	return false
}

func (l *videoResolutionLadder) stepUp() bool {
	if l.curIdx > l.topIdx {
		l.curIdx--
		return true
	}
	return false
}
