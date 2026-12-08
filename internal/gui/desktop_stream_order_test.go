package gui

import (
	"encoding/binary"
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
