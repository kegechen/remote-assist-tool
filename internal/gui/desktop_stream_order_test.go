package gui

import (
	"encoding/binary"
	"math/rand"
	"sort"
	"testing"
)

// mkFrame 造一个合法的桌面帧片段：只想让它被识别成带序号的帧。
func mkFrame(seq uint64, payload byte) []byte {
	pkt := make([]byte, desktopFrameHeaderLen+1)
	copy(pkt, []byte{'R', 'A', 'T', 'F'})
	pkt[4] = 1
	binary.BigEndian.PutUint64(pkt[8:16], seq)
	pkt[desktopFrameHeaderLen] = payload
	return pkt
}

func seqsOf(frames [][]byte) []uint64 {
	out := make([]uint64, 0, len(frames))
	for _, f := range frames {
		s, _ := frameSeqOf(f)
		out = append(out, s)
	}
	return out
}

func eqSeq(a, b []uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestReorderRestoresSendOrder 双 lane 下相邻帧交错到达：10 在这条路先到，9 稍后到，
// 交付顺序必须是 9、10——P 帧乱序喂给解码器就是花屏。
func TestReorderRestoresSendOrder(t *testing.T) {
	old := reorderFirstHold
	reorderFirstHold = 0
	defer func() { reorderFirstHold = old }()

	r := newDesktopFrameReorder()
	var got [][]byte
	got = append(got, r.push(mkFrame(5, 5), 0)...)  // 基准帧，立即交付
	got = append(got, r.push(mkFrame(7, 7), 10)...) // 6 还没到，先压住
	if len(got) != 1 {
		t.Fatalf("缺帧时应只交付基准帧，实际 %v", seqsOf(got))
	}
	got = append(got, r.push(mkFrame(6, 6), 20)...) // 6 到齐，6、7 一起交付
	if want := []uint64{5, 6, 7}; !eqSeq(seqsOf(got), want) {
		t.Fatalf("交付顺序=%v，期望 %v", seqsOf(got), want)
	}
}

// TestReorderSkipsGapAfterDelay 一帧真的在路上丢了：等够时限就跳过它继续，不能把
// 实时画面无限期拖住。
func TestReorderSkipsGapAfterDelay(t *testing.T) {
	old := reorderFirstHold
	reorderFirstHold = 0
	defer func() { reorderFirstHold = old }()

	r := newDesktopFrameReorder()
	r.push(mkFrame(1, 1), 0)
	got := r.push(mkFrame(3, 3), 10)
	if len(got) != 0 {
		t.Fatalf("刚到达时还应等 2 到达，实际 %v", seqsOf(got))
	}
	got = r.tick(10 + reorderDelay)
	if want := []uint64{3}; !eqSeq(seqsOf(got), want) {
		t.Fatalf("等够时限后应跳过缺口交付 3，实际 %v", seqsOf(got))
	}
	// 迟到的 2 已被跳过，再到达时必须丢弃，不能倒序插回去。
	if late := r.push(mkFrame(2, 2), 10+reorderDelay+5); len(late) != 0 {
		t.Fatalf("迟到帧不应再交付，实际 %v", seqsOf(late))
	}
}

// TestReorderHeartbeatPassesThrough 画面静止时的保活帧不参与重排：它没有新画面，
// 却被浏览器当作「流还活着」，压住或丢掉会让前端误判。
func TestReorderHeartbeatPassesThrough(t *testing.T) {
	r := newDesktopFrameReorder()
	r.push(mkFrame(4, 4), 0)
	r.push(mkFrame(6, 6), 1) // 5 缺失，6 被压住
	hb := mkFrame(4, 0)
	hb = hb[:desktopFrameHeaderLen] // 去掉 payload，成为保活帧
	got := r.push(hb, 2)
	want := []uint64{desktopFrameHeaderLenOnlySeq(hb)}
	if !eqSeq(seqsOf(got), want) {
		t.Fatalf("保活帧应原样透传，实际 %v", seqsOf(got))
	}
}

func desktopFrameHeaderLenOnlySeq(pkt []byte) uint64 {
	s, _ := frameSeqOf(pkt)
	return s
}

// TestReorderFlushDeliversBuffered 调用结束时缓冲区里还留着的帧必须按序交出，
// 否则最后一两帧画面永远停在半途。
func TestReorderFlushDeliversBuffered(t *testing.T) {
	old := reorderFirstHold
	reorderFirstHold = 0
	defer func() { reorderFirstHold = old }()

	r := newDesktopFrameReorder()
	r.push(mkFrame(1, 1), 0)
	r.push(mkFrame(3, 3), 1) // 2 缺失，被压住
	r.push(mkFrame(4, 4), 2)
	got := r.flush()
	if want := []uint64{3, 4}; !eqSeq(seqsOf(got), want) {
		t.Fatalf("flush 顺序=%v，期望 %v", seqsOf(got), want)
	}
	if rest := r.flush(); len(rest) != 0 {
		t.Fatalf("flush 后缓冲区应为空，实际 %v", seqsOf(rest))
	}
}

// TestReorderIgnoresNonDesktopPacket 非桌面帧（理论上不会出现在这条流上）原样放行，
// 不能因为解析不出序号就把它吞掉。
func TestReorderIgnoresNonDesktopPacket(t *testing.T) {
	r := newDesktopFrameReorder()
	if got := r.push([]byte("not-a-frame"), 0); len(got) != 1 {
		t.Fatalf("无法解析的帧应原样放行，实际 %d 帧", len(got))
	}
}

// mkCursorFrame 造一帧 30 字节的 RATC 光标帧（版本 1，可见）。
func mkCursorFrame(seq uint16) []byte {
	pkt := make([]byte, 30)
	copy(pkt, []byte{'R', 'A', 'T', 'C'})
	pkt[4] = 1 // version
	pkt[5] = 1 // visible
	binary.BigEndian.PutUint16(pkt[12:14], seq)
	return pkt
}

// TestReorderPassesCursorThroughVerbatim RATC 光标帧与画面帧是两套序号，不参与画面解码
// 顺序。它必须无条件原样透传：不能被压进重排缓冲等缺口、不能被当成迟到/重复帧丢掉、
// 也不能扰动画面帧的重排状态。这里把光标帧夹在乱序画面帧之间，确认画面仍按发送顺序还原，
// 且光标帧逐字节原样到达（不靠「长度/魔数解析失败」的隐式兜底）。
func TestReorderPassesCursorThroughVerbatim(t *testing.T) {
	old := reorderFirstHold
	reorderFirstHold = 0
	defer func() { reorderFirstHold = old }()

	r := newDesktopFrameReorder()
	var got [][]byte
	got = append(got, r.push(mkFrame(5, 5), 0)...) // 基准帧
	cur := mkCursorFrame(100)
	got = append(got, r.push(cur, 5)...) // 光标帧：直接透传
	got = append(got, r.push(mkFrame(7, 7), 10)...)
	got = append(got, r.push(mkFrame(6, 6), 20)...) // 画面 6 到齐，6、7 一起交付

	// 光标帧应在第 2 个位置原样出现，其后是画面帧 5、6、7（基准帧 5 已在最前）。
	if len(got) != 4 {
		t.Fatalf("交付帧数=%d，期望 4（5、光标、6、7）", len(got))
	}
	if !equalBytes(got[1], cur) {
		t.Fatalf("第 2 帧应是逐字节原样的光标帧")
	}
	if want := []uint64{5, 0, 6, 7}; !eqSeq(seqsOf(got), want) {
		// 光标帧 frameSeqOf 解不出（魔数 RATC≠RATF）记作 0。
		t.Fatalf("画面帧交付顺序=%v，期望 %v", seqsOf(got), want)
	}
}

func equalBytes(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestReorderDegradesAfterLaneLoss 一条路不再送帧时（P2P 断开、relay 被替换），
// 剩下的单路每次都要白等满时限，帧率直接掉到 1/4 左右。等过一段，重排必须自行收手，
// 恢复按到达顺序交付；补排障看日志时也能看到这条降级信息。
func TestReorderDegradesAfterLaneLoss(t *testing.T) {
	old := reorderFirstHold
	reorderFirstHold = 0
	defer func() { reorderFirstHold = old }()

	r := newDesktopFrameReorder()
	r.push(mkFrame(1, 1), 0) // 两条路都在的第一帧

	// 另一半帧（序号 2、4、6…）随那条通道一起消失。单路帧每个都压到时限之后才到，
	// 这正是「白等」的样子：
	now := int64(0)
	for seq := uint64(3); seq < 40 && !r.isDegraded(); seq += 2 {
		now += reorderDelay
		r.push(mkFrame(seq, byte(seq)), now+reorderDelay)
	}
	if !r.isDegraded() {
		t.Fatal("一条路长期不送帧时，重排应自行降级，不能每帧都白等满时限")
	}
	r.mu.Lock()
	rest := len(r.pending)
	r.mu.Unlock()
	if rest > 1 {
		t.Fatalf("降级后不应继续囤帧，实际还剩 %d 帧", rest)
	}
}

// TestReorderResumeDropsLateFrameAndKeepsCounting 一条路回来后，触发恢复的那些迟到帧
// 已被更晚的帧越过，只能丢弃——缓冲它们只会在超时后倒序补发，正是重排要防的花屏。
// 恢复时还必须把「连续跳缺口」计数清零，否则恢复后第一次真丢帧就会立刻再次降级。
//
// 恢复不再凭单次倒序：要连续命中 recoverHits 次且跨度够 reorderSilence，才能把
// 「稀疏 lane 偶尔迟到」与「那条路真的回来了」分开（见 push 的降级分支）。
func TestReorderResumeDropsLateFrameAndKeepsCounting(t *testing.T) {
	old := reorderFirstHold
	reorderFirstHold = 0
	defer func() { reorderFirstHold = old }()

	r := newDesktopFrameReorder()
	var got [][]byte
	got = append(got, r.push(mkFrame(1, 1), 0)...)

	now := int64(0)
	for seq := uint64(3); seq < 40 && !r.isDegraded(); seq += 2 {
		now += reorderDelay
		got = append(got, r.push(mkFrame(seq, byte(seq)), now+reorderDelay)...)
	}
	if !r.isDegraded() {
		t.Fatal("一条路长期不送帧时应先降级")
	}
	r.mu.Lock()
	last := r.lastSeq
	r.mu.Unlock()

	// 那条路回来了：持续送严格小于 lastSeq 的迟到帧。恢复要连续命中几次，但最终必须
	// 恢复；期间这些帧一律丢弃，不进缓冲。
	now += reorderDelay
	restored := false
	for i := 0; i < 20; i++ {
		now += 120
		if late := r.push(mkFrame(last-1, 0), now); len(late) != 0 {
			t.Fatalf("恢复期的迟到帧应丢弃，实际交付 %v", seqsOf(late))
		}
		if !r.isDegraded() {
			restored = true
			break
		}
	}
	if !restored {
		t.Fatal("另一条路持续回送倒序帧时应恢复重排")
	}
	// 迟到帧不能被留在缓冲里：生产路径收尾会 flush，留下的帧会在流结束时倒序补发。
	r.mu.Lock()
	pending := len(r.pending)
	r.mu.Unlock()
	if pending != 0 {
		t.Fatalf("恢复后不应残留缓冲，实际 %d 帧", pending)
	}
	if late := r.flush(); len(late) != 0 {
		t.Fatalf("flush 不应补发迟到帧，实际 %v", seqsOf(late))
	}

	// 恢复后送 base、base+2（base+1 缺失）：跳一次缺口仍在阈值内，不能立刻又降级。
	base := last + 1
	got = append(got, r.push(mkFrame(base, 0), now+10)...)
	got = append(got, r.push(mkFrame(base+2, 0), now+20)...)
	got = append(got, r.tick(now+20+reorderDelay)...)
	if r.isDegraded() {
		t.Fatal("恢复后只跳过一次缺口就再次降级，skipped 未被清零")
	}

	seqs := seqsOf(got)
	for i := 1; i < len(seqs); i++ {
		if seqs[i] <= seqs[i-1] {
			t.Fatalf("交付顺序出现倒序: %v", seqs)
		}
	}
}

// TestReorderNoOscillationWhenLaneJitters 两条路都在送，其中一条的时延在 reorderDelay
// 附近抖动时，重排不能在「降级 / 恢复」之间来回振荡。
//
// 只靠「连续跳过 N 次」判降级在这里会出错：抖动造成的缺口会一次次触发跳过，但那些帧
// 随后还是会迟到到达。若已经降级，迟到帧又被判成「倒序 = 那条路回来了」而恢复，
// 每次恢复都要丢弃触发帧——抖动越大丢得越多，日志也会来回刷屏。
// 判据改成「最后一次见到迟到帧之后静默够久」才能把「路在抖」与「路没了」分开。
func TestReorderNoOscillationWhenLaneJitters(t *testing.T) {
	oldHold := reorderFirstHold
	reorderFirstHold = 0
	defer func() { reorderFirstHold = oldHold }()

	const (
		rngSeed = 3
		jitter  = int64(160) // lane1 时延 150±160ms，必然反复越过 reorderDelay
	)
	lane1Delay := func(r *rand.Rand) int64 {
		return 150 + r.Int63n(2*jitter+1) - jitter
	}

	type ev struct {
		at   int64
		kind int // 0=帧到达, 1=定时推进
		seq  uint64
	}
	rng := rand.New(rand.NewSource(rngSeed))
	r := newDesktopFrameReorder()
	var events []ev
	for seq := uint64(1); seq <= 300; seq++ {
		at := int64(seq) * 33
		if seq%2 == 1 {
			at += lane1Delay(rng)
		}
		if at < 0 {
			at = 0
		}
		events = append(events, ev{at: at, kind: 0, seq: seq})
	}
	// 生产路径上定时推进器是独立的 30ms 周期，不是「每次到达顺带 tick」。
	for tk := int64(30); tk <= 300*33+400; tk += 30 {
		events = append(events, ev{at: tk, kind: 1})
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].at < events[j].at })

	lastDegraded, switches := false, 0
	emit := func(out [][]byte) {
		_ = out
	}
	for _, e := range events {
		if e.kind == 0 {
			emit(r.push(mkFrame(e.seq, byte(e.seq)), e.at))
		} else {
			emit(r.tick(e.at))
		}
		if d := r.isDegraded(); d != lastDegraded {
			switches++
			lastDegraded = d
		}
	}
	r.flush()

	if switches != 0 {
		t.Fatalf("一条路只是时延抖动时不应降级/恢复来回切换，实际切换 %d 次", switches)
	}
}

// TestReorderNoOscillationWhenLaneIsSparse 另一条路还活着，但送得很稀（比如高丢包下
// 每 500ms 才来一帧、且晚到 300ms）。它每来一帧都算一次「倒序到达」，若恢复只看单次
// 倒序，就会「来一帧 → 恢复 → 跳满次数 → 降级 → 又来一帧」，跟着稀疏帧的节奏振荡。
//
// 这类 lane 的到达间隔本身就超过 reorderSilence，所以光靠「静默够久」压不住，必须
// 要求恢复有连续多次倒序作实据。
func TestReorderNoOscillationWhenLaneIsSparse(t *testing.T) {
	oldHold := reorderFirstHold
	reorderFirstHold = 0
	defer func() { reorderFirstHold = oldHold }()

	type ev struct {
		at   int64
		kind int // 0=帧到达, 1=定时推进
		seq  uint64
	}
	var events []ev
	var seq uint64 = 1
	for tk := int64(0); tk < 8000; tk += 33 { // lane0：正常 30fps
		events = append(events, ev{at: tk, kind: 0, seq: seq})
		seq += 2
	}
	seq = 2
	for tk := int64(0); tk < 8000; tk += 500 { // lane1：稀疏且晚到 300ms
		events = append(events, ev{at: tk + 300, kind: 0, seq: seq})
		seq += 2
	}
	for tk := int64(30); tk < 8400; tk += 30 {
		events = append(events, ev{at: tk, kind: 1})
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].at < events[j].at })

	r := newDesktopFrameReorder()
	lastDegraded, switches := false, 0
	for _, e := range events {
		if e.kind == 0 {
			r.push(mkFrame(e.seq, byte(e.seq)), e.at)
		} else {
			r.tick(e.at)
		}
		if d := r.isDegraded(); d != lastDegraded {
			switches++
			lastDegraded = d
		}
	}
	r.flush()

	// 允许一次初始降级；此后不应反复。
	if switches > 2 {
		t.Fatalf("稀疏 lane 不应让重排反复降级/恢复，8 秒内切换 %d 次", switches)
	}
}

// TestReorderDegradesOnlyAfterLaneGoesQuiet 另一条路真的不再送帧（不再有迟到帧）时，
// 仍须降级——不能为了压振荡把降级彻底关掉，否则单路运行时每帧都白等满时限。
func TestReorderDegradesOnlyAfterLaneGoesQuiet(t *testing.T) {
	oldHold := reorderFirstHold
	reorderFirstHold = 0
	defer func() { reorderFirstHold = oldHold }()

	r := newDesktopFrameReorder()
	now := int64(0)
	r.push(mkFrame(1, 1), now)
	// 只送来 lane0 的帧（奇数序号的帧彻底消失），且持续足够久。
	for seq := uint64(3); seq < 80 && !r.isDegraded(); seq += 2 {
		now += 33
		r.push(mkFrame(seq, byte(seq)), now)
		r.tick(now)
	}
	if !r.isDegraded() {
		t.Fatal("另一条路彻底不再送帧时必须降级")
	}
}

// TestReorderNeverDegradesWhenBothLanesLive 两条路都在时无论怎么交错都不能降级：
// 交错缺口总会被另一条路很快补上，那种情况跳过反而会丢帧。
func TestReorderNeverDegradesWhenBothLanesLive(t *testing.T) {
	old := reorderFirstHold
	reorderFirstHold = 0
	defer func() { reorderFirstHold = old }()

	r := newDesktopFrameReorder()
	r.push(mkFrame(1, 1), 0)
	now := int64(0)
	for seq := uint64(2); seq < 40; seq++ {
		now += 5 // 10ms 内交错到达，远小于时限
		r.push(mkFrame(seq, byte(seq)), now)
	}
	if r.isDegraded() {
		t.Fatal("两条路都在且缺口能及时补齐时不应降级")
	}
}

func mkVideoFrame(seq uint64, codec uint8, keyframe bool) []byte {
	pkt := make([]byte, desktopFrameHeaderLen+4)
	copy(pkt, []byte{'R', 'A', 'T', 'F'})
	pkt[4] = 1
	pkt[5] = codec
	if keyframe {
		pkt[6] = desktopFlagKeyframe
	}
	binary.BigEndian.PutUint64(pkt[8:16], seq)
	pkt[desktopFrameHeaderLen] = byte(seq)
	return pkt
}

// TestReorderHoldsInitialPFrameForLateKeyframe 模拟文件上传拥塞 P2P（lane 0）时重开桌面流：
// 第 2 帧 P 帧经 relay（lane 1）先到，第 1 帧 IDR 关键帧 300ms 后才到。重排器不得在 40ms
// 就急着交出无用 P 帧再把关键帧当迟到帧丢掉，必须等关键帧补齐后按 [1, 2] 顺序交付。
func TestReorderHoldsInitialPFrameForLateKeyframe(t *testing.T) {
	r := newDesktopFrameReorder()
	if got := r.push(mkVideoFrame(2, desktopCodecH264, false), 0); len(got) != 0 {
		t.Fatalf("先到的 P 帧应等待关键帧，实际提前交付 %v", seqsOf(got))
	}
	// 超过 40ms（reorderFirstHold）但未满 reorderKeyframeHold：仍须等待关键帧。
	if got := r.tick(200); len(got) != 0 {
		t.Fatalf("200ms 时不应提前放出无用 P 帧，实际交付 %v", seqsOf(got))
	}
	// 300ms 时首帧 IDR 关键帧到达：立即按 [1, 2] 顺序交付。
	got := r.push(mkVideoFrame(1, desktopCodecH264, true), 300)
	if want := []uint64{1, 2}; !eqSeq(seqsOf(got), want) {
		t.Fatalf("关键帧补齐后应按 %v 交付，实际 %v", want, seqsOf(got))
	}
}

// TestReorderAllowsLateFirstKeyframeEvenAfterHold 即使极端延迟下首帧观察期已过且仅交付了 P 帧，
// 只要整条流尚未交付过任何关键帧，迟到的首个关键帧仍须放行，不能被当成普通迟到帧丢弃。
func TestReorderAllowsLateFirstKeyframeEvenAfterHold(t *testing.T) {
	r := newDesktopFrameReorder()
	r.push(mkVideoFrame(2, desktopCodecH265, false), 0)
	// 等满 reorderKeyframeHold，P 帧被放出（此时 delivered=true, deliveredKey=false）。
	got := r.tick(reorderKeyframeHold + 10)
	if want := []uint64{2}; !eqSeq(seqsOf(got), want) {
		t.Fatalf("超时后应放出 P 帧，实际 %v", seqsOf(got))
	}
	// 随后首帧关键帧迟到：仍必须放行，解锁前端 VideoDecoder。
	lateKey := r.push(mkVideoFrame(1, desktopCodecH265, true), reorderKeyframeHold+100)
	if want := []uint64{1}; !eqSeq(seqsOf(lateKey), want) {
		t.Fatalf("首个关键帧迟到时仍应放行，实际 %v", seqsOf(lateKey))
	}
	// 一旦已交付过关键帧，更早的普通迟到 P 帧仍应丢弃，防止乱序花屏。
	r.push(mkVideoFrame(4, desktopCodecH265, false), reorderKeyframeHold+120)
	r.tick(reorderKeyframeHold + 120 + reorderDelay)
	if lateP := r.push(mkVideoFrame(3, desktopCodecH265, false), reorderKeyframeHold+120+reorderDelay+10); len(lateP) != 0 {
		t.Fatalf("已有关键帧后的迟到 P 帧应丢弃，实际 %v", seqsOf(lateP))
	}
}

// TestReorderNormalKeyframeUsesShortHold 正常场景关键帧先到达时，仅等待 reorderFirstHold（40ms），
// 不引入任何额外的首帧延迟。
func TestReorderNormalKeyframeUsesShortHold(t *testing.T) {
	r := newDesktopFrameReorder()
	if got := r.push(mkVideoFrame(1, desktopCodecH264, true), 0); len(got) != 0 {
		t.Fatalf("首帧观察期内应暂压，实际 %v", seqsOf(got))
	}
	got := r.tick(reorderFirstHold)
	if want := []uint64{1}; !eqSeq(seqsOf(got), want) {
		t.Fatalf("关键帧先到时应在 reorderFirstHold(%dms) 交付，实际 %v", reorderFirstHold, seqsOf(got))
	}
}

// TestReorderKeyframeHoldDoesNotPrematurelySkipSubsequentFrames 回归测试：
// 观察期内另一条快速通道累积了多帧 P 帧（2, 4, 6, 8, 10），450ms 后首帧 IDR@1 到达时，
// 应仅交付 [1, 2] 并重新起算后续缺口（P@3）的等待时限，不能在关键帧到齐的同一瞬间把
// 后续未到帧全部跳过并误触发降级。
func TestReorderKeyframeHoldDoesNotPrematurelySkipSubsequentFrames(t *testing.T) {
	r := newDesktopFrameReorder()
	for i, seq := range []uint64{2, 4, 6, 8, 10} {
		at := int64(33 + i*66)
		if got := r.push(mkVideoFrame(seq, desktopCodecH264, false), at); len(got) != 0 {
			t.Fatalf("等待关键帧期间不应提前交付 %v", seqsOf(got))
		}
	}
	// 450ms 后首帧 IDR@1 到达（此时 P@3 仍在路上）
	got := r.push(mkVideoFrame(1, desktopCodecH264, true), 450)
	if want := []uint64{1, 2}; !eqSeq(seqsOf(got), want) {
		t.Fatalf("关键帧到齐时应仅交付 %v 并继续等待 P@3，实际交付 %v", want, seqsOf(got))
	}
	if r.isDegraded() {
		t.Fatal("首帧观察期刚结束不应误判单路并关闭重排")
	}
	// 随后 50ms 后 P@3 到达，应顺畅衔接交付 [3, 4]
	got2 := r.push(mkVideoFrame(3, desktopCodecH264, false), 500)
	if want := []uint64{3, 4}; !eqSeq(seqsOf(got2), want) {
		t.Fatalf("P@3 补齐后应交付 %v，实际 %v", want, seqsOf(got2))
	}
	if r.isDegraded() {
		t.Fatal("双路补齐后不应降级")
	}
}

// TestReorderKeyframeSkipsGapImmediately 已交付流中遇到缺帧时，若新到来的帧本身是视频关键帧
// （独立解码点），应立即跳过旧缺口交付该关键帧并重置缺口计时，不再傻等 150ms 造成白冻。
func TestReorderKeyframeSkipsGapImmediately(t *testing.T) {
	old := reorderFirstHold
	reorderFirstHold = 0
	defer func() { reorderFirstHold = old }()

	r := newDesktopFrameReorder()
	if got := r.push(mkVideoFrame(1, desktopCodecH264, true), 0); !eqSeq(seqsOf(got), []uint64{1}) {
		t.Fatalf("首帧应立即交付 [1]，实际 %v", seqsOf(got))
	}
	// 2 丢失，3 先到（P 帧），此时正常暂压等待 2
	if got := r.push(mkVideoFrame(3, desktopCodecH264, false), 16); len(got) != 0 {
		t.Fatalf("缺 2 时 P 帧 3 应暂压，实际交付 %v", seqsOf(got))
	}
	// 4 到达且为新关键帧：必须立即跳过 2/3 直接交付 4，不等 reorderDelay(150ms)
	got := r.push(mkVideoFrame(4, desktopCodecH264, true), 32)
	if want := []uint64{4}; !eqSeq(seqsOf(got), want) {
		t.Fatalf("新关键帧 4 到达时应立即跳过旧缺口交付 %v，实际 %v", want, seqsOf(got))
	}
	// 随后 5（P 帧）正常衔接交付
	if got2 := r.push(mkVideoFrame(5, desktopCodecH264, false), 48); !eqSeq(seqsOf(got2), []uint64{5}) {
		t.Fatalf("关键帧后继 P 帧 5 应立即交付，实际 %v", seqsOf(got2))
	}
}
