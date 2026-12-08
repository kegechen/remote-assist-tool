package gui

import (
	"encoding/binary"
	"log"
	"sort"
	"sync"
)

// desktopFrameHeaderLen 是帧头长度，与 tools.desktopFrameHeaderSize 一致。
// 这里只需要读前 16 字节，不必整帧解析，所以单独定一个常量、不引入 tools 包。
const desktopFrameHeaderLen = 36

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
	// reorderMaxSkips 连续「等不到缺口、只能跳过」的次数上限，达到就判定只剩一条路。
	//
	// 两条路都正常时，交错造成的缺口会被另一条路的下一帧补上，一次都不用跳；只有那条
	// 路不再送帧了，才会每帧都得跳。跳几次之后还在跳，说明它不会回来了。
	reorderMaxSkips = 4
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

	firstAt   int64 // 第一帧到达的时间，用于首帧观察期
	delivered bool  // 是否已经交付过数据帧（观察期只作用于它之前）

	skipped  int  // 连续跳过的次数
	degraded bool // 已判定只剩一条路，此后按到达顺序交付
	lastSeq  uint64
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

// push 收下一帧，返回当前可以按顺序交付的帧（可能为空）。
func (r *desktopFrameReorder) push(pkt []byte, now int64) [][]byte {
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
		r.started, r.firstAt, r.next, r.lastSeq = true, now, seq, seq
		r.pending[seq] = frameRef{data: pkt, at: now}
		return r.drainLocked(now)
	}
	if r.degraded {
		if seq < r.lastSeq {
			// 又出现倒序到达 = 另一条路回来了。恢复重排，否则交错到达的 P 帧会乱序
			// 交给解码器，画面花掉。从当前已知的最新序号之后接着排，并把连续跳缺口
			// 计数清零——否则恢复后第一次真丢帧就会让计数越线，重排立刻又被关掉。
			//
			// 触发恢复的这帧不再缓冲：它的序号已被交付过的更大序号越过，塞进 pending
			// 只会在超时后倒序补发，正是重排要防的 P 帧乱序。丢弃它是唯一安全的处理。
			// 判据是「倒序到达」，它也可能来自重复帧（出口写失败重发、UDP 重传），
			// 日志措辞别把话说死。
			r.degraded, r.next, r.skipped = false, r.lastSeq+1, 0
			log.Printf("desktop stream: 检测到倒序到达，重新启用帧重排")
			return nil
		}
		if seq == r.lastSeq {
			return nil // 重复帧
		}
		r.lastSeq = seq
		return [][]byte{pkt}
	}
	if seq < r.next {
		if !r.delivered {
			// 首帧观察期内：两条路同时开跑，先到的未必是序号最小的那帧。把基准往前挪，
			// 而不是把它当迟到帧丢掉——那正是流的第一帧，往往还是关键帧。
			r.next = seq
		} else {
			return nil // 迟到帧：它后面那帧已经交付过了，再塞回去只会造成倒序
		}
	}
	r.pending[seq] = frameRef{data: pkt, at: now}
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
				if now-r.firstAt < reorderFirstHold {
					return out // 观察期没过，等另一条路的首帧
				}
				r.delivered = true
			}
			delete(r.pending, r.next)
			out = append(out, f.data)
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
		if r.skipped >= reorderMaxSkips {
			// 一直在跳过缺口 = 那条路不再送帧。剩下的按序放出，此后按到达顺序交付：
			// 单路到达顺序本就是发送顺序，再排只会让每帧白等满时限。
			r.degraded = true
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
	r.lastSeq = earliest
	out := [][]byte{f.data}
	r.next = earliest + 1
	for {
		nf, ok := r.pending[r.next]
		if !ok {
			return out
		}
		delete(r.pending, r.next)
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
		out = append(out, r.pending[s].data)
		r.lastSeq = s
		delete(r.pending, s)
	}
	return out
}
