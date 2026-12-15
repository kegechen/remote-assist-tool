package relay

import (
	"sync"
	"time"
)

// rejectWindow 按「拒绝原因」统计一段时间窗内的拒绝次数，用于发现异常拒绝模式
// （例如协助码枚举、被大量黑名单命中），达到阈值时**只告警、不自动封禁**。
//
// 设计取舍：
//   - 内存滑动窗口：每个原因一个固定时间窗（tumbling window）计数器，窗满即清零重计。
//     相比「每原因存一条时间戳环形缓冲」，固定窗内存恒定、实现简单、无逐条分配；
//     代价是窗口边界处计数会「跳一下」，但对「告警」这个用途精度足够。
//   - 只告警不封禁：封禁有误伤风险（共享 NAT 下正常用户被连带），G13 明确只做观测。
//     每次窗口内首次越过阈值时打一条告警日志，并记录越过的峰值，避免刷屏。
//   - 原因集合来自调用方传入的 reason 字符串（join 拒绝的 reason 枚举、黑名单的 "blocked"
//     等），数量有限；map 键随原因自然增长，无界风险极低，但仍对未知原因做了上限保护。
type rejectWindow struct {
	mu        sync.Mutex
	window    time.Duration
	threshold int
	counters  map[string]*rejectBucket
	// alarmed 记录本窗口内已告警过的原因，避免同一窗口重复告警刷屏；窗口滚动时清除。
	alarmed map[string]bool
	now     func() time.Time // 可注入的时钟，便于单测
}

type rejectBucket struct {
	count       int
	windowStart time.Time
}

// maxRejectReasons 是原因种类上限。正常只有十余种；给 256 兜底，防止被构造出大量
// 不同 reason 撑爆 map（reason 来自内部枚举，正常不可被外部直接控制，这里仅防御性限制）。
const maxRejectReasons = 256

func newRejectWindow(window time.Duration, threshold int) *rejectWindow {
	if window <= 0 {
		window = 5 * time.Minute
	}
	if threshold <= 0 {
		threshold = 200
	}
	return &rejectWindow{
		window:    window,
		threshold: threshold,
		counters:  make(map[string]*rejectBucket),
		alarmed:   make(map[string]bool),
		now:       time.Now,
	}
}

// note 记一次拒绝，返回 (是否恰好在本窗口越过阈值, 本窗口该原因的累计次数)。
// 第二个返回值让调用方能引用「当前窗口累计」，首个为 true 表示应该打一条告警日志。
func (w *rejectWindow) note(reason string) (crossed bool, count int) {
	if w == nil {
		return false, 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()

	b := w.counters[reason]
	expired := b != nil && (now.Sub(b.windowStart) >= w.window || now.Sub(b.windowStart) < 0)
	if b == nil || expired {
		if b == nil && len(w.counters) >= maxRejectReasons {
			// 先回收已过期桶（含时钟回拨桶），防止历史低频原因长期占满槽位导致新原因永久丢弃。
			for k, cur := range w.counters {
				d := now.Sub(cur.windowStart)
				if d >= w.window || d < 0 {
					delete(w.counters, k)
					delete(w.alarmed, k)
				}
			}
			if len(w.counters) >= maxRejectReasons {
				// 当前有效原因种类仍达上限：新原因直接忽略（不计数、不告警），也不写到其他原因的桶上，
				// 保证 map 有界且各原因计数互不污染。
				return false, 0
			}
		}
		if b == nil {
			b = &rejectBucket{}
			w.counters[reason] = b
		}
		// 新窗口：清零计数、清除告警标记。
		b.count = 0
		b.windowStart = now
		delete(w.alarmed, reason)
	}
	b.count++
	if b.count >= w.threshold && !w.alarmed[reason] {
		w.alarmed[reason] = true
		return true, b.count
	}
	return false, b.count
}

// snapshot 返回当前有效窗口内各原因的计数副本（供测试/排障读取），跳过已过期桶。
func (w *rejectWindow) snapshot() map[string]int {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	now := w.now()
	out := make(map[string]int, len(w.counters))
	for k, b := range w.counters {
		d := now.Sub(b.windowStart)
		if d >= w.window || d < 0 {
			continue
		}
		out[k] = b.count
	}
	return out
}
