package extapi

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestReadersConcurrentWithWriter 读者与写入者并发：写入者不停追加、落盘移块、轮换段、
// 溢出丢最旧，几个读者同时按游标翻页。读者在锁外读内存块与段文件，写入者对这些共享
// 数据（内存块的底层数组、段的提交偏移与最后序号）只能做读者看不见的修改，-race 下
// 不应报数据竞争；读到的每一页序号严格连续、跨页单调递增。
func TestReadersConcurrentWithWriter(t *testing.T) {
	for _, tc := range []struct {
		name  string
		spill int64
	}{
		{"spill to segments", 8 << 20},
		{"memory only overflow", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cfg, _ := testCfg(dir, func(c *Config) {
				c.BufferBytes = 2 << 10
				c.SpillBytes = tc.spill
				c.SegmentMax = 4 << 10
				c.QueueDepth = 64
			})
			l := mustOpen(t, cfg)
			logID := l.LogID()
			s := l.Sink()

			var stop atomic.Bool
			var wg sync.WaitGroup
			errs := make(chan string, 8)
			for r := 0; r < 3; r++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					var cursor uint64
					for !stop.Load() {
						page, err := l.Events(logID, cursor, 50, 0)
						if err != nil {
							errs <- err.Error()
							return
						}
						for i, ev := range page.Events {
							if ev.Seq <= cursor {
								errs <- "序号回退"
								return
							}
							if i > 0 && ev.Seq != page.Events[i-1].Seq+1 {
								errs <- "页内序号不连续"
								return
							}
						}
						if n := len(page.Events); n > 0 {
							cursor = page.Events[n-1].Seq
						} else if page.Gap != nil {
							cursor = page.Gap.To
						}
					}
				}()
			}
			deadline := time.Now().Add(300 * time.Millisecond)
			for time.Now().Before(deadline) {
				for i := 0; i < 50; i++ {
					s.Conn(connEvent("192.0.2.10"))
				}
				time.Sleep(time.Millisecond)
			}
			stop.Store(true)
			wg.Wait()
			close(errs)
			for e := range errs {
				t.Error(e)
			}
			if l.Info().Head < 100 {
				t.Fatalf("写入者应已发出足够多的事件: head=%d", l.Info().Head)
			}
		})
	}
}
