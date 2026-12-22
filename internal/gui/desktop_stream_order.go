package gui

import (
	"encoding/binary"
	"log"
	"sort"
	"sync"
)

// desktopFrameHeaderLen 是帧头长度，与 tools.desktopFrameHeaderSize 一致。
// 这里只需要读前 16 字节，不必整帧解析，所以单独定一个常量、不引入 tools 包。
const (
	desktopFrameHeaderLen       = 36
	desktopCodecH264      uint8 = 2
	desktopCodecH265      uint8 = 3
	desktopFlagKeyframe   uint8 = 1 << 1
)

// 重排参数。是变量仅为测试能调小。
var (
	// reorderDelay 一帧最多为等前面缺口推迟的时间。30fps 下一帧 33ms，150ms 约
	// 4~5 帧，足以覆盖「P2P 与 relay 的时延差」（通常十几到几十毫秒），又不至于
	// 让操作明显发滞。给足了仍等不到，说明那一帧确实丢了，这时宁可跳帧也不能无限期
	// 拖后——实时画面优先。
	reorderDelay int64 = 150
	// reorderFirstHold 是流开始后第一帧的短暂观察期。两条路是同时开跑的，先到的
	// 不一定是发送序号最小的那一帧（两条路的首帧时延可能差几毫秒到几十毫秒）。
	// 先压一小会儿，等两条路的首帧都到齐再定基准，否则可能把 seq 更小的帧当迟到帧
	// 丢掉——正好是流的第一帧，往往还是关键帧。
	reorderFirstHold int64 = 40
	// reorderKeyframeHold 是视频流（H.264/H.265）首帧观察期在「先到的只是 P 帧」时的延长上限。
	// 文件上传等大流量会让一条通道（如 P2P）瞬时慢于另一条（relay）数百毫秒，40ms 远不够等首帧
	// IDR 关键帧到齐；过早交出无法解码的 P 帧并丢弃迟到的关键帧会让前端 VideoDecoder 长期僵住。
	reorderKeyframeHold int64 = 1500
	// reorderMaxSkips 连续「等不到缺口、只能跳过」的次数上限，达到就判定只剩一条路。
	//
	// 两条路都正常时，交错造成的缺口会被另一条路的下一帧补上，一次都不用跳；只有那条
	// 路不再送帧了，才会每帧都得跳。跳几次之后还在跳，说明它不会回来了。
	reorderMaxSkips = 4
	// reorderSilence 是「判定那条路真的没了」所需的静默时长。只数跳过次数不够：
	// 两条路都在送、只是其中一条时延在 reorderDelay 附近抖动时，也会连续跳几次缺口，
	// 但那条路其实还活着——被跳过的那些帧随后仍会迟到到达。若仅凭跳满次数就降级，
	// 紧接着迟到的帧到达又被判成「倒序 = 那条路回来了」而恢复——降级与恢复来回振荡，
	// 每次恢复还要丢掉触发帧，抖动越大丢得越多（实测 ±160ms 抖动下 lane1 只剩六成）。
	//
	// 真正的「路没了」不会再有帧从那条路过来；因此要求「最后一次见到迟到帧」之后
	// 静默够久，才认定它不会回来了。
	reorderSilence int64 = 400
	// recoverHits 是「降级 → 恢复」所需的连续倒序到达次数。恢复要有实据，不能凭
	// 一次迟到；稀疏 lane 每来一帧都算一次倒序，只有持续命中才说明它真的回来了。
	recoverHits = 3
)

// desktopFrameReorder 把一次 desktop_stream 调用收到的帧按帧头 Seq 还原成发送顺序。
//
// 为什么需要它：多 lane 会把相邻帧交替写到 P2P 与 relay 两条通道，两条路的时延不同，
// 到达顺序必然交错。mcp 层的按 lane 排序只保证「同一 lane 内不乱、不漏帧」，它并不知道
// 帧与帧之间还有解码依赖——H.264/H.265 的 P 帧必须按发送顺序喂给 VideoDecoder，顺序错
// 了引用帧对不上，画面就直接花掉；JPEG 的 delta 帧同理，必须叠在前一张之上。
//
// 帧头 Seq 是被协助端在编码之后、入队之前分配的全局递增发送序号（与 lane 无关），
// 按它重排即可还原发送顺序。真正的丢帧由 mcp 层判 stream_incomplete，不依赖这里：
// 这里只负责顺序，等不到就跳，绝不为凑齐顺序而拖住画面。
type desktopFrameReorder struct {
	mu      sync.Mutex
	started bool
	next    uint64 // 下一条期望交付的发送序号
	pending map[uint64]frameRef

	firstAt      int64 // 第一帧到达的时间，用于首帧观察期
	delivered    bool  // 是否已经交付过数据帧（观察期只作用于它之前）
	deliveredKey bool  // 是否已交付过至少一个视频关键帧（H.264/H.265）

	skipped  int  // 连续跳过的次数
	degraded bool // 已判定只剩一条路，此后按到达顺序交付
	lastSeq  uint64

	// lastLateAt 是最后一次「被跳过的帧后来还是到了」的时刻。它不代表任何内容被交付
	// （那帧已被越过，照旧丢弃），但它是「那条路还活着」的直接证据：只有另一条路的
	// 帧才会迟到到这里。判断一条路是否真的消失就靠它——见 reorderSilence。
	lastLateAt int64

	// recoverHits / recoverFirstAt 记录降级期间连续出现的「倒序到达」次数与首次时刻。
	// 单次倒序不足以说明另一条路回来了——稀疏 lane 也会偶尔迟到一帧。要连续命中
	// recoverHits 次、且跨度够 reorderSilence，才恢复重排；期间出现一次正序到达就把
	// 计数清零。见 push 的降级分支。
	recoverHits    int
	recoverFirstAt int64
}

type frameRef struct {
	data []byte
	at   int64 // 到达毫秒时间戳
}

func newDesktopFrameReorder() *desktopFrameReorder {
	return &desktopFrameReorder{pending: make(map[uint64]frameRef)}
}

// isDegraded 报告重排是否已因「只剩一条路」而关闭。
func (r *desktopFrameReorder) isDegraded() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.degraded
}

// frameSeqOf 取帧头里的发送序号；不是合法桌面帧时返回 0,false。
func frameSeqOf(pkt []byte) (uint64, bool) {
	if len(pkt) < desktopFrameHeaderLen {
		return 0, false
	}
	if pkt[0] != 'R' || pkt[1] != 'A' || pkt[2] != 'T' || pkt[3] != 'F' {
		return 0, false
	}
	return binary.BigEndian.Uint64(pkt[8:16]), true
}

// isHeartbeatFrame 报告这一帧是否只是「画面没变」的保活帧：它没有 payload，不参与
// 解码顺序，任何时候原样透传都不会影响画面。
func isHeartbeatFrame(pkt []byte) bool {
	return len(pkt) == desktopFrameHeaderLen
}

// isVideoStreamFrame 报告这一帧是否为带 payload 的 H.264/H.265 视频帧。
func isVideoStreamFrame(pkt []byte) bool {
	if len(pkt) <= desktopFrameHeaderLen {
		return false
	}
	return pkt[5] == desktopCodecH264 || pkt[5] == desktopCodecH265
}

func isVideoPFrame(pkt []byte) bool {
	return isVideoStreamFrame(pkt) && (pkt[6]&desktopFlagKeyframe) == 0
}

func isVideoKeyframe(pkt []byte) bool {
	return isVideoStreamFrame(pkt) && (pkt[6]&desktopFlagKeyframe) != 0
}

// isCursorFrame 报告这一帧是不是 RATC 光标帧（见 agent/tools EncodeDesktopCursorFrame）。
// 光标帧有自己的 Seq（与画面帧的发送序号不是一套），也不参与画面解码顺序：把它按画面帧的
// 帧头去解析只会得到错误的序号。这里显式识别并透传，而不是依赖「长度 < 帧头 / 魔数不符，
// 于是解不出序号就原样放行」那条隐式兜底——否则日后有人改动 frameSeqOf 或帧头长度，
// 光标帧就会悄悄走进重排逻辑被打乱。前端 deskTakeCursor 另用 seq 单调兜住乱序/重复。
func isCursorFrame(pkt []byte) bool {
	return len(pkt) >= 4 && pkt[0] == 'R' && pkt[1] == 'A' && pkt[2] == 'T' && pkt[3] == 'C'
}

// push 收下一帧，返回当前可以按顺序交付的帧（可能为空）。
func (r *desktopFrameReorder) push(pkt []byte, now int64) [][]byte {
	if isCursorFrame(pkt) {
		// 光标帧不参与画面重排：它与 RATF 是两套序号，且不依赖任何前一帧。直接透传，
		// 既不用等缺口，也不会被当成迟到/重复帧丢掉（丢弃只影响重排器自己的状态）。
		return [][]byte{pkt}
	}
	seq, ok := frameSeqOf(pkt)
	if !ok {
		// 解不出序号的帧（理论上不该出现）原样放行，交给下游按码流自行处理。
		return [][]byte{pkt}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if isHeartbeatFrame(pkt) {
		// 保活帧是浏览器判断「流还活着」的依据，不能被扣住或当成迟到帧丢掉——画面
		// 静止时它可能是唯一的流量。顺带推动一次缓冲：画面停住时若有一帧正等着缺口
		// 补齐，全靠下一次到达来触发就太晚了。
		out := r.drainLocked(now)
		// 保活帧来自两条路、顺序不定：只允许把 lastSeq 单调往前推，且降级期间不动它
		// ——降级用的是「按到达顺序」的那套状态，lastSeq 是恢复重排时的起点，被一个
		// 迟到的心跳拉回去会导致起点落在已交付帧之前。
		if !r.degraded && seq > r.lastSeq {
			r.lastSeq = seq
		}
		return append(out, pkt)
	}
	if !r.started {
		r.started, r.firstAt, r.next, r.lastSeq, r.lastLateAt = true, now, seq, seq, now
		r.pending[seq] = frameRef{data: pkt, at: now}
		return r.drainLocked(now)
	}
	if r.degraded {
		if seq < r.lastSeq {
			// 若整条视频流至今尚未交付过任何关键帧，迟到的首帧 IDR 绝不能丢弃：
			// 前端在收到首个关键帧前会跳过所有 P 帧，丢掉它等于让画面一直僵住。
			if !r.deliveredKey && isVideoKeyframe(pkt) {
				r.deliveredKey = true
				return [][]byte{pkt}
			}
			// 出现倒序到达：另一条路可能回来了，也可能只是**稀疏**地送来一帧。
			//
			// 一次倒序不足以下结论。稀疏 lane（每几百毫秒才来一帧、且晚到）每来一帧都
			// 会触发一次倒序；若就此恢复，下一轮跳过又立刻降级，振荡照旧。要求连续
			// recoverHits 次倒序、且跨度不小于 reorderSilence，才认定它真的回来了。
			//
			// 这些帧都不缓冲也不交付：它们的序号已被更晚的帧越过，塞进 pending 只会
			// 在超时后倒序补发，正是重排要防的 P 帧乱序。
			if r.recoverHits == 0 {
				r.recoverFirstAt = now
			}
			r.recoverHits++
			if r.recoverHits >= recoverHits && now-r.recoverFirstAt >= reorderSilence {
				r.degraded, r.next, r.skipped, r.lastLateAt = false, r.lastSeq+1, 0, now
				r.recoverHits, r.recoverFirstAt = 0, 0
				log.Printf("desktop stream: 检测到倒序到达，重新启用帧重排")
			}
			return nil
		}
		if seq == r.lastSeq {
			return nil // 重复帧
		}
		// 正序到达：另一条路即便还活着也没在补洞，恢复计数作废。
		r.recoverHits = 0
		r.lastSeq = seq
		if isVideoKeyframe(pkt) {
			r.deliveredKey = true
		}
		return [][]byte{pkt}
	}
	if seq < r.next {
		if !r.delivered {
			// 首帧观察期内：两条路同时开跑，先到的未必是序号最小的那帧。把基准往前挪，
			// 而不是把它当迟到帧丢掉——那正是流的第一帧，往往还是关键帧。
			r.next = seq
		} else if !r.deliveredKey && isVideoKeyframe(pkt) {
			// 极端延迟下首帧观察期已过且此前仅交付了无用 P 帧：迟到的关键帧仍须立刻放行，
			// 让前端 VideoDecoder 完成初始化出画，而不是把唯一关键帧丢进黑洞。
			r.lastLateAt = now
			r.deliveredKey = true
			return [][]byte{pkt}
		} else {
			// 迟到帧：它后面那帧已经交付过了，再塞回去只会造成倒序。但它本身是「另一条
			// 路还在送」的证据——记下来，用来区分「路在抖」和「路没了」。
			r.lastLateAt = now
			return nil
		}
	}
	r.pending[seq] = frameRef{data: pkt, at: now}
	// 数据报丢帧恢复或回退可靠流后的新关键帧独立可解：流已开始交付且当前存在前序缺口时，
	// 直接跳过旧缺口交付该关键帧（及其后续连续帧），避免每次恢复都被 reorderDelay(150ms) 白冻。
	if r.delivered && seq > r.next && isVideoKeyframe(pkt) {
		for s := range r.pending {
			if s < seq {
				delete(r.pending, s)
			}
		}
		r.next = seq
	}
	return r.drainLocked(now)
}

// tick 在没有新帧到达时推进重排缓冲（放出等够时限、带缺口的那批帧）。
func (r *desktopFrameReorder) tick(now int64) [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.drainLocked(now)
}

func (r *desktopFrameReorder) drainLocked(now int64) [][]byte {
	var out [][]byte
	for {
		if f, ok := r.pending[r.next]; ok {
			if !r.delivered {
				hold := reorderFirstHold
				if isVideoPFrame(f.data) && reorderKeyframeHold > hold {
					hold = reorderKeyframeHold
				}
				if now-r.firstAt < hold {
					return out // 观察期没过，等另一条路的首帧/关键帧
				}
				r.delivered = true
				// 观察期结束：不要把首帧等待期算作另一条通道静默或后续帧的缺口等待时间，
				// 否则 1500ms 关键帧观察期内攒下的 P 帧会在关键帧刚到齐瞬间被判定超时连跳并误降级。
				r.lastLateAt = now
				for s, pf := range r.pending {
					if s != r.next {
						pf.at = now
						r.pending[s] = pf
					}
				}
			}
			delete(r.pending, r.next)
			out = append(out, f.data)
			if isVideoKeyframe(f.data) {
				r.deliveredKey = true
			}
			r.lastSeq = r.next
			r.next++
			r.skipped = 0 // 缺口真的被补齐了 = 另一条路还活着
			continue
		}
		if len(r.pending) == 0 {
			return out
		}
		if !r.delivered {
			if now-r.firstAt < reorderFirstHold {
				return out
			}
			// 观察期过了，等着的那帧就是起点：直接交付，后面的缺口照常处理。
			r.delivered = true
			continue
		}
		if !r.giveUpLocked(now) {
			return out
		}
		out = append(out, r.skipToEarliestLocked()...)
		r.skipped++
		if r.skipped >= reorderMaxSkips && now-r.lastLateAt >= reorderSilence {
			// 一直在跳过缺口、且另一条路已经静默得够久 = 它不再送帧了。剩下的按序放出，
			// 此后按到达顺序交付：单路到达顺序本就是发送顺序，再排只会让每帧白等满时限。
			//
			// 光数跳过次数不够：那条路只是时延在 reorderDelay 附近抖动时也会连续跳几次，
			// 但被跳过的帧随后仍会迟到到达（刷新 lastLateAt）。只凭次数降级，紧接着又会
			// 因「倒序 = 那条路回来了」而恢复，来回振荡，每次恢复还丢掉触发帧。
			r.degraded, r.recoverHits = true, 0
			log.Printf("desktop stream: 检测到只有一条通道在送帧，关闭帧重排")
			out = append(out, r.flushLocked()...)
			return out
		}
	}
}

// skipToEarliestLocked 放弃当前缺口，把序号最小的待发帧及其后续连续帧一起交付。
func (r *desktopFrameReorder) skipToEarliestLocked() [][]byte {
	var (
		earliest uint64
		first    = true
	)
	for s := range r.pending {
		if first || s < earliest {
			earliest, first = s, false
		}
	}
	f := r.pending[earliest]
	delete(r.pending, earliest)
	if isVideoKeyframe(f.data) {
		r.deliveredKey = true
	}
	r.lastSeq = earliest
	out := [][]byte{f.data}
	r.next = earliest + 1
	for {
		nf, ok := r.pending[r.next]
		if !ok {
			return out
		}
		delete(r.pending, r.next)
		if isVideoKeyframe(nf.data) {
			r.deliveredKey = true
		}
		r.lastSeq = r.next
		out = append(out, nf.data)
		r.next++
	}
}

// giveUpLocked 判断最早的待发帧是否已经等够时限。
func (r *desktopFrameReorder) giveUpLocked(now int64) bool {
	earliest := int64(-1)
	for _, f := range r.pending {
		if earliest < 0 || f.at < earliest {
			earliest = f.at
		}
	}
	return earliest >= 0 && now-earliest >= reorderDelay
}

// flush 调用结束时把还留着的帧按序交付，绝不把画面留在缓冲区里丢掉。
func (r *desktopFrameReorder) flush() [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.flushLocked()
}

func (r *desktopFrameReorder) flushLocked() [][]byte {
	seqs := make([]uint64, 0, len(r.pending))
	for s := range r.pending {
		seqs = append(seqs, s)
	}
	sort.Slice(seqs, func(i, j int) bool { return seqs[i] < seqs[j] })
	out := make([][]byte, 0, len(seqs))
	for _, s := range seqs {
		data := r.pending[s].data
		if isVideoKeyframe(data) {
			r.deliveredKey = true
		}
		out = append(out, data)
		r.lastSeq = s
		delete(r.pending, s)
	}
	return out
}
