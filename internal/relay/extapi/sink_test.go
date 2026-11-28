package extapi

import (
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/relay"
	"github.com/remote-assist/tool/pkg/relayext"
)

// ---- 第 6 步：生产端 sink 与封口 ----

// TestSealOrderFinalDroppedStopping 封口五步的固定顺序：常规事件 → Final 的最终会话
// 与流量事件 → dropped（生产端丢弃计数）→ relay_stopping。
func TestSealOrderFinalDroppedStopping(t *testing.T) {
	cfg, _ := testCfg("", nil)
	l := mustOpen(t, cfg)
	sink := l.Sink()
	for i := 0; i < 3; i++ {
		sink.Conn(connEvent("192.0.2.10"))
	}
	waitFor(t, func() bool { return l.Info().Head >= 4 }, "常规事件应全部发出")
	// 生产端丢弃计数（队列满丢弃的模拟）：封口时应补发一条 dropped。
	for i := 0; i < 2; i++ {
		l.recordProducerDrop(classConn)
	}
	sink.Final(relay.FinalBatch{
		Sessions: []relayext.SessionEventData{{
			Kind:    relayext.SessionKindClosed,
			Session: relayext.SessionRecord{SessionID: "s1"},
		}},
		Traffic: &relayext.TrafficEventData{Minute: 1732770000},
	})
	evs := collectAll(t, l)
	wantTypes := []string{
		relayext.EventRelayStarted,
		relayext.EventConn, relayext.EventConn, relayext.EventConn,
		relayext.EventSession, relayext.EventTraffic,
		relayext.EventDropped, relayext.EventRelayStopping,
	}
	if len(evs) != len(wantTypes) {
		t.Fatalf("want %d events, got %d: %+v", len(wantTypes), len(evs), evs)
	}
	for i, want := range wantTypes {
		if evs[i].Type != want {
			t.Fatalf("event %d: type = %q, want %q", i, evs[i].Type, want)
		}
	}
	var dropped relayext.DroppedData
	if err := json.Unmarshal(evs[6].Data, &dropped); err != nil {
		t.Fatal(err)
	}
	if dropped.Counts.Conn != 2 {
		t.Errorf("dropped 应补记 2 条 conn: %+v", dropped.Counts)
	}
	var stopping relayext.RelayStoppingData
	if err := json.Unmarshal(evs[7].Data, &stopping); err != nil {
		t.Fatal(err)
	}
	if stopping.AtMs != 1732770000000 {
		t.Errorf("relay_stopping.at_ms = %d, want 假时钟时刻", stopping.AtMs)
	}
	var sess relayext.SessionEventData
	if err := json.Unmarshal(evs[4].Data, &sess); err != nil {
		t.Fatal(err)
	}
	if sess.Session.SessionID != "s1" || sess.Kind != relayext.SessionKindClosed {
		t.Errorf("最终会话事件数据 = %+v", sess)
	}
}

// TestSealedDeliveriesAreLateDrops 封口之后的常规投递不占序号，按类计入迟到丢弃
// 并记首尾时刻；/v1/info 可见。
func TestSealedDeliveriesAreLateDrops(t *testing.T) {
	cfg, fc := testCfg("", nil)
	l := mustOpen(t, cfg)
	sink := l.Sink()
	sink.Conn(connEvent("192.0.2.10"))
	waitFor(t, func() bool { return l.Info().Head >= 2 }, "常规事件应发出")
	sink.Final(relay.FinalBatch{})
	head := l.Info().Head // relay_stopping 已占序号
	fc.Advance(5 * time.Second)

	sink.Conn(connEvent("192.0.2.11"))
	sink.Conn(connEvent("192.0.2.12"))
	sink.Session(relayext.SessionEventData{
		Kind:    relayext.SessionKindClosed,
		Session: relayext.SessionRecord{SessionID: "s1"},
	})
	sink.Traffic(relayext.TrafficEventData{Minute: 1732770060})
	late := l.Info().LateDrops
	if late.Counts.Conn != 2 || late.Counts.Session != 1 || late.Counts.Traffic != 1 {
		t.Errorf("迟到丢弃计数 = %+v", late.Counts)
	}
	if late.FromTsMs != 1732770005000 || late.ToTsMs != 1732770005000 {
		t.Errorf("迟到丢弃首尾时刻 = (%d, %d), want 假时钟时刻", late.FromTsMs, late.ToTsMs)
	}
	if got := l.Info().Head; got != head {
		t.Errorf("封口后的投递不应占序号: head %d -> %d", head, got)
	}
	evs := collectAll(t, l)
	if evs[len(evs)-1].Type != relayext.EventRelayStopping {
		t.Errorf("封口后日志应以 relay_stopping 结尾: %+v", evs[len(evs)-1])
	}
}

// TestSealWithConcurrentDelivery 封口与投递并发：封口前入队的全部进日志（或按生产
// 端丢弃计数补发 dropped），封口后的进迟到丢弃；总账闭合，日志以 relay_stopping 结尾。
func TestSealWithConcurrentDelivery(t *testing.T) {
	cfg, _ := testCfg("", func(c *Config) { c.QueueDepth = 8; c.BufferBytes = 64 << 20 })
	l := mustOpen(t, cfg)
	sink := l.Sink()
	const workers = 8
	var sent atomic.Int64
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				sink.Conn(connEvent("192.0.2.10"))
				sent.Add(1)
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	sink.Final(relay.FinalBatch{}) // 同步：返回时五步已全部完成
	close(stop)
	wg.Wait()

	info := l.Info()
	// 总账：投递总数 = 已发出的常规事件 + dropped 事件补记的生产端丢弃 + 迟到丢弃。
	// head 里除常规事件外还有 relay_started、dropped（有生产端丢弃时）与 relay_stopping。
	evs := collectAll(t, l)
	droppedConn, droppedEvents := uint64(0), 0
	for _, e := range evs {
		if e.Type == relayext.EventDropped {
			var d relayext.DroppedData
			if err := json.Unmarshal(e.Data, &d); err != nil {
				t.Fatal(err)
			}
			droppedConn += d.Counts.Conn
			droppedEvents++
		}
	}
	issued := info.Head - 2 - uint64(droppedEvents)
	// 总账：投递总数 = 已发出的常规事件 + dropped 事件补记的生产端丢弃 + 已计入但
	// 尚未补发的丢弃（写入者空闲时留在 Info().Dropped）+ 迟到丢弃。
	pending := info.Dropped.Conn
	total := issued + droppedConn + pending + info.LateDrops.Counts.Conn
	if want := uint64(sent.Load()); total != want {
		hist := map[string]int{}
		for _, e := range evs {
			hist[e.Type]++
		}
		t.Errorf("总账不闭合: 发出=%d 生产端丢弃=%d 未补发=%d 迟到=%d, 合计 %d != 投递 %d; head=%d 直方图=%v drops=%v",
			issued, droppedConn, pending, info.LateDrops.Counts.Conn, total, want, info.Head, hist, dropsOf(t, l))
	}
	if issued == 0 {
		t.Error("封口前应有事件进日志")
	}
	if info.LateDrops.Counts.Conn == 0 {
		t.Error("封口时正在投递的协程应有迟到丢弃")
	}
	last := evs[len(evs)-1]
	if last.Type != relayext.EventRelayStopping {
		t.Errorf("最后一条事件应是 relay_stopping: %+v", last)
	}
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
