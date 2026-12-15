package relay

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestRejectWindowThresholdCrossesOnce 校验：同一窗口内同一原因达到阈值只越界一次，
// 之后继续累计但不再重复告警；跨过窗口后计数清零、可再次告警。
func TestRejectWindowThresholdCrossesOnce(t *testing.T) {
	now := time.Unix(1000, 0)
	w := newRejectWindow(time.Minute, 3)
	w.now = func() time.Time { return now }

	// 前两次不到阈值。
	if crossed, count := w.note("code_invalid"); crossed || count != 1 {
		t.Fatalf("第1次: crossed=%v count=%d，期望 false/1", crossed, count)
	}
	if crossed, count := w.note("code_invalid"); crossed || count != 2 {
		t.Fatalf("第2次: crossed=%v count=%d，期望 false/2", crossed, count)
	}
	// 第3次越过阈值，告警一次。
	if crossed, count := w.note("code_invalid"); !crossed || count != 3 {
		t.Fatalf("第3次应告警: crossed=%v count=%d，期望 true/3", crossed, count)
	}
	// 第4次仍累计但不再告警（本窗口已告警过）。
	if crossed, count := w.note("code_invalid"); crossed || count != 4 {
		t.Fatalf("第4次不应重复告警: crossed=%v count=%d，期望 false/4", crossed, count)
	}
	// 不同原因独立计数。
	if crossed, count := w.note("blocked"); crossed || count != 1 {
		t.Fatalf("blocked 第1次: crossed=%v count=%d", crossed, count)
	}

	// 跨过窗口：时间前进超过窗口长度，计数清零、alarmed 清除，可再次告警。
	now = now.Add(2 * time.Minute)
	if crossed, count := w.note("code_invalid"); crossed || count != 1 {
		t.Fatalf("新窗口第1次: crossed=%v count=%d，期望 false/1（已清零）", crossed, count)
	}
	w.note("code_invalid")
	if crossed, count := w.note("code_invalid"); !crossed || count != 3 {
		t.Fatalf("新窗口第3次应再次告警: crossed=%v count=%d", crossed, count)
	}
}

// TestRejectWindowBoundedReasons 校验原因种类上限：超过上限的新原因被忽略，不撑爆 map。
func TestRejectWindowBoundedReasons(t *testing.T) {
	w := newRejectWindow(time.Minute, 1000)
	w.now = func() time.Time { return time.Unix(0, 0) }
	for i := 0; i < maxRejectReasons+50; i++ {
		w.note("reason-" + itoa(i))
	}
	if got := len(w.counters); got > maxRejectReasons {
		t.Fatalf("原因种类 %d 超过上限 %d", got, maxRejectReasons)
	}
}

// TestRejectWindowConcurrent 多 goroutine 并发 note/snapshot 不 panic、无数据竞争
// （-race 下验证）；计数与原因种类都收缩在各自的上界内。
func TestRejectWindowConcurrent(t *testing.T) {
	w := newRejectWindow(time.Minute, 100)
	w.now = func() time.Time { return time.Unix(0, 0) }

	var wg sync.WaitGroup
	var alarms atomic.Int64
	reasons := []string{"blocked", "code_invalid", "rate_limited_ip", "device_blocked"}
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			r := reasons[n%len(reasons)]
			for j := 0; j < 500; j++ {
				if crossed, _ := w.note(r); crossed {
					alarms.Add(1)
				}
				if j%50 == 0 {
					_ = w.snapshot()
				}
			}
		}(i)
	}
	wg.Wait()

	snap := w.snapshot()
	if len(snap) != len(reasons) {
		t.Fatalf("并发后原因种类 %d，期望 %d", len(snap), len(reasons))
	}
	for _, r := range reasons {
		if snap[r] != 2000 {
			t.Fatalf("原因 %q 并发计数=%d，期望 2000", r, snap[r])
		}
	}
	if got := alarms.Load(); got != int64(len(reasons)) {
		t.Fatalf("每原因应恰好告警一次，总计 %d，期望 %d", got, len(reasons))
	}
}

// TestRejectWindowNilSafe nil 接收者不 panic（服务器未装配时也要安全）。
func TestRejectWindowNilSafe(t *testing.T) {
	var w *rejectWindow
	if crossed, count := w.note("x"); crossed || count != 0 {
		t.Fatalf("nil 窗口应返回 false/0")
	}
	if w.snapshot() != nil {
		t.Fatal("nil 窗口 snapshot 应为 nil")
	}
}

// TestRejectWindowEvictsExpiredAndFiltersSnapshot 校验满表后过期桶会被回收腾出槽位，
// snapshot 不返回已过期桶，且时钟回拨时按新窗口重置而非卡死。
func TestRejectWindowEvictsExpiredAndFiltersSnapshot(t *testing.T) {
	now := time.Unix(1000, 0)
	w := newRejectWindow(time.Minute, 2)
	w.now = func() time.Time { return now }

	for i := 0; i < maxRejectReasons; i++ {
		w.note("old-" + itoa(i))
	}
	if got := len(w.snapshot()); got != maxRejectReasons {
		t.Fatalf("窗口内 snapshot 应为 %d 条，实际 %d", maxRejectReasons, got)
	}

	// 推进超过窗口长度：所有旧桶过期，snapshot 应为空，且新 reason 能回收过期桶后正常计数并告警。
	now = now.Add(2 * time.Minute)
	if got := len(w.snapshot()); got != 0 {
		t.Fatalf("过期后 snapshot 应为空，实际 %d 条", got)
	}
	if crossed, count := w.note("code_invalid"); crossed || count != 1 {
		t.Fatalf("过期后写入新原因应成功: crossed=%v count=%d", crossed, count)
	}
	if crossed, count := w.note("code_invalid"); !crossed || count != 2 {
		t.Fatalf("新原因达阈值应告警: crossed=%v count=%d", crossed, count)
	}

	// 时钟回拨：应按新窗口重置，不卡死在旧 alarmed 状态。
	now = now.Add(-30 * time.Second)
	if crossed, count := w.note("code_invalid"); crossed || count != 1 {
		t.Fatalf("时钟回拨后应重置为 1: crossed=%v count=%d", crossed, count)
	}
	if crossed, count := w.note("code_invalid"); !crossed || count != 2 {
		t.Fatalf("时钟回拨后新窗口达阈值应可再次告警: crossed=%v count=%d", crossed, count)
	}
}
