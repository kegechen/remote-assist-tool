package relay

// 进程指标：按需读取一次，供扩展接口的 GET /v1/status 使用。
// 不起常驻 goroutine，也不做周期性采样：每次请求现算。
// Go 堆用 runtime/metrics 读取（ReadMemStats 会停顿所有 goroutine），RSS 的平台差异
// 放在按平台分文件的 procRSS 里。

import (
	"runtime"
	"runtime/metrics"
	"time"

	"github.com/remote-assist/tool/pkg/relayext"
)

// goHeapMetric 是要读取的 Go 堆指标名：已分配但尚未被回收的对象字节数。
const goHeapMetric = "/memory/classes/heap/objects:bytes"

// ProcessStatus 按需计算一份进程指标快照。now 可由调用方注入（便于单测），
// 用于时间戳与 uptime；零值表示用当前时刻。uptime 从 Server 创建时刻算起。
func (s *Server) ProcessStatus(now time.Time) relayext.Status {
	if now.IsZero() {
		now = time.Now()
	}
	st := relayext.Status{
		TsMs:       now.UnixMilli(),
		Goroutines: runtime.NumGoroutine(),
	}
	s.connMu.Lock()
	st.Conns = s.connTotal
	s.connMu.Unlock()
	st.Sessions = s.sessions.GetActiveSessions()
	// metrics.Read 会往 sample 里写结果，sample 每次现配，避免并发调用互相覆盖。
	sample := []metrics.Sample{{Name: goHeapMetric}}
	metrics.Read(sample)
	if v := sample[0].Value; v.Kind() == metrics.KindUint64 {
		st.GoHeap = v.Uint64()
	}
	if rss, ok := procRSS(); ok {
		st.RSS = &rss
	}
	if !s.startedAt.IsZero() {
		st.UptimeSec = int64(now.Sub(s.startedAt) / time.Second)
	}
	// 惰性判断暂停状态：到期就清除，不需要额外的计时器。
	st.JoinsPaused = s.JoinsPaused()
	return st
}
