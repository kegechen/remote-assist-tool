package extapi

import (
	"errors"
	"testing"
	"time"

	"github.com/remote-assist/tool/pkg/relayext"
)

// ---- 第 7 步：读取与确认 ----

// TestEventsPagePaging 基本读取：after 之后的事件、内部序号连续、gap 为 null、
// limit 生效；boot_id 是配置里的值。
func TestEventsPagePaging(t *testing.T) {
	cfg, _ := testCfg("", nil)
	l := mustOpen(t, cfg)
	for i := 0; i < 5; i++ {
		feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	}
	logID := l.LogID()
	page, err := l.Events(logID, 0, 3, 0)
	if err != nil {
		t.Fatal(err)
	}
	if page.LogID != logID || page.BootID != "0123456789abcdef0123456789abcdef" {
		t.Errorf("页标识 = (%q, %q)", page.LogID, page.BootID)
	}
	if len(page.Events) != 3 || page.Events[0].Seq != 1 || page.Events[2].Seq != 3 {
		t.Fatalf("want seq 1..3, got %+v", page.Events)
	}
	if page.Gap != nil {
		t.Errorf("无缺口时 gap 应为 null: %+v", page.Gap)
	}
	if page.Head != 6 || page.First != 1 {
		t.Errorf("first/head = %d/%d, want 1/6", page.First, page.Head)
	}
	page, err = l.Events(logID, 3, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Events) != 3 || page.Events[0].Seq != 4 {
		t.Fatalf("after=3 应返回 seq 4..6: %+v", page.Events)
	}
	for i := 1; i < len(page.Events); i++ {
		if page.Events[i].Seq != page.Events[i-1].Seq+1 {
			t.Fatalf("页内序号应连续: %+v", page.Events)
		}
	}
}

// TestEventsRejectsWrongLogIDAndBeyondHead log_id 不符或 after 越过头都返回
// log_reset（409），响应数据带当前 log_id / first / head；确认同理。
func TestEventsRejectsWrongLogIDAndBeyondHead(t *testing.T) {
	cfg, _ := testCfg("", nil)
	l := mustOpen(t, cfg)
	feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	logID := l.LogID()

	_, err := l.Events("wrong", 0, 10, 0)
	var reset *ResetError
	if !errors.As(err, &reset) {
		t.Fatalf("log_id 不符应返回 ResetError: %v", err)
	}
	if reset.LogID != logID {
		t.Errorf("ResetError.LogID = %q, want %q", reset.LogID, logID)
	}
	_, err = l.Events(logID, l.Info().Head+1, 10, 0)
	if !errors.As(err, &reset) || reset.Head != l.Info().Head {
		t.Fatalf("after 越过头应返回 ResetError: %v", err)
	}
	if err := l.Ack("wrong", 1); !errors.As(err, &reset) {
		t.Fatalf("确认 log_id 不符应返回 ResetError: %v", err)
	}
	if err := l.Ack(logID, l.Info().Head+1); !errors.Is(err, ErrAckBeyondHead) {
		t.Fatalf("确认越过头应返回 ErrAckBeyondHead: %v", err)
	}
}

// TestEventsLeadingGapFromOverflow 内存溢出丢弃形成前导缺口：counts 精确、
// partial=false；after 落在丢弃区间内时缺口只与区间部分重叠，partial=true。
func TestEventsLeadingGapFromOverflow(t *testing.T) {
	cfg, _ := testCfg("", func(c *Config) { c.BufferBytes = 256 })
	l := mustOpen(t, cfg)
	for i := 0; i < 30; i++ {
		feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	}
	logID := l.LogID()
	page, err := l.Events(logID, 0, 1000, 0)
	if err != nil {
		t.Fatal(err)
	}
	if page.Gap == nil {
		t.Fatal("溢出后应有前导缺口")
	}
	drops := dropsOf(t, l)
	want := drops[0]
	if page.Gap.From != want.From || page.Gap.To != want.To {
		t.Errorf("缺口 = [%d,%d], want [%d,%d]", page.Gap.From, page.Gap.To, want.From, want.To)
	}
	if page.Gap.Partial {
		t.Error("条数精确的丢弃区间，partial 应为 false")
	}
	if page.Gap.Counts.Conn != want.Counts.Conn {
		t.Errorf("缺口计数 = %d, want %d", page.Gap.Counts.Conn, want.Counts.Conn)
	}
	if len(page.Events) == 0 || page.Events[0].Seq != want.To+1 {
		t.Fatalf("事件应从缺口之后开始: %+v", page.Events)
	}

	// after 落在丢弃区间内：缺口 [after+1, F'-1] 与区间部分重叠 → partial=true。
	mid := (want.From + want.To) / 2
	page, err = l.Events(logID, mid, 1000, 0)
	if err != nil {
		t.Fatal(err)
	}
	if page.Gap == nil || page.Gap.From != mid+1 || page.Gap.To != want.To {
		t.Fatalf("部分重叠缺口 = %+v, want [%d,%d]", page.Gap, mid+1, want.To)
	}
	if !page.Gap.Partial {
		t.Error("缺口只与丢弃区间部分重叠时 partial 应为 true")
	}
}

// TestEventsCrashGapIsPartial 崩溃恢复的缺口条数未知：partial=true。
func TestEventsCrashGapIsPartial(t *testing.T) {
	dir := t.TempDir()
	craftMeta(t, dir, metaFile{
		Format: metaFormat, LogID: "aaae0000000000000000000000000006",
		ReservedUntil: 100, Acked: 0, Clean: false, NextSeq: 100,
	})
	cfg, _ := testCfg(dir, nil)
	l := mustOpen(t, cfg)
	page, err := l.Events(l.LogID(), 0, 1000, 0)
	if err != nil {
		t.Fatal(err)
	}
	if page.Gap == nil || page.Gap.From != 1 || page.Gap.To != 99 || !page.Gap.Partial {
		t.Fatalf("崩溃缺口 = %+v, want [1,99] partial", page.Gap)
	}
	if len(page.Events) != 1 || page.Events[0].Seq != 100 || page.Events[0].Type != relayext.EventRelayStarted {
		t.Fatalf("事件应从 100 开始: %+v", page.Events)
	}
}

// TestEventsMidHoleTruncatesThenReports 中间空洞（落盘降级丢掉的磁盘尾与内存头之间）：
// 本次响应在空洞前截断、gap=null；以截断处为 after 再请求，空洞变成前导缺口。
func TestEventsMidHoleTruncatesThenReports(t *testing.T) {
	dir := t.TempDir()
	cfg, fc := testCfg(dir, func(c *Config) {
		c.BufferBytes = 256
		c.SpillBytes = 8 << 20
	})
	l := mustOpen(t, cfg)
	logID := l.LogID()
	for i := 0; i < 10; i++ {
		feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	}
	boom := errors.New("injected disk failure")
	fail := func() error { return boom }
	l.failSeg.Store(&fail)
	for i := 0; i < 10; i++ {
		feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	}
	l.failSeg.Store(nil)
	fc.Advance(DefaultSpillRetry + time.Second)
	for i := 0; i < 10; i++ {
		feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	}

	page, err := l.Events(logID, 0, 1000, 0)
	if err != nil {
		t.Fatal(err)
	}
	// 第一段是磁盘段：事件在中间空洞前截断，gap=null。
	segLast := uint64(0)
	{
		l.mu.Lock()
		for _, r := range l.runs {
			if r.kind == runSeg && segLast == 0 {
				segLast = r.seg.last
			}
		}
		l.mu.Unlock()
	}
	if segLast == 0 {
		t.Fatal("应已有事件落盘")
	}
	if page.Gap != nil {
		t.Errorf("中间空洞应截断而非报 gap: %+v", page.Gap)
	}
	if len(page.Events) == 0 || page.Events[len(page.Events)-1].Seq != segLast {
		t.Fatalf("事件应在空洞前截断 (截断处 %d): %+v", segLast, page.Events)
	}
	for i := 1; i < len(page.Events); i++ {
		if page.Events[i].Seq != page.Events[i-1].Seq+1 {
			t.Fatalf("截断前序号应连续: %+v", page.Events)
		}
	}

	// 以截断处为 after 再请求：空洞成为前导缺口，counts 精确、partial=false。
	page, err = l.Events(logID, segLast, 1000, 0)
	if err != nil {
		t.Fatal(err)
	}
	if page.Gap == nil || page.Gap.From != segLast+1 {
		t.Fatalf("截断处之后应有前导缺口: %+v", page.Gap)
	}
	if page.Gap.Partial {
		t.Error("降级丢弃的条数精确，partial 应为 false")
	}
	if page.Gap.Counts.Conn != page.Gap.To-page.Gap.From+1 {
		t.Errorf("缺口计数 = %d, want %d", page.Gap.Counts.Conn, page.Gap.To-page.Gap.From+1)
	}
	if len(page.Events) == 0 || page.Events[0].Seq != page.Gap.To+1 {
		t.Fatalf("事件应从缺口之后开始: %+v", page.Events)
	}
}

// TestEventsWaitWakesOnNewEvent 没有新事件时挂起，写入者发出新事件后立即返回。
func TestEventsWaitWakesOnNewEvent(t *testing.T) {
	cfg, _ := testCfg("", nil)
	l := mustOpen(t, cfg)
	logID := l.LogID()
	done := make(chan relayext.EventsPage, 1)
	errCh := make(chan error, 1)
	go func() {
		page, err := l.Events(logID, l.Info().Head, 10, 5*time.Second)
		if err != nil {
			errCh <- err
			return
		}
		done <- page
	}()
	time.Sleep(50 * time.Millisecond)
	feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	select {
	case page := <-done:
		if len(page.Events) != 1 {
			t.Fatalf("唤醒后应返回新事件: %+v", page.Events)
		}
	case err := <-errCh:
		t.Fatal(err)
	case <-time.After(3 * time.Second):
		t.Fatal("新事件应唤醒挂起的长轮询")
	}
}

// TestEventsWaitTimesOut 没有新事件时按 wait 超时返回空页。
func TestEventsWaitTimesOut(t *testing.T) {
	cfg, _ := testCfg("", nil)
	l := mustOpen(t, cfg)
	start := time.Now()
	page, err := l.Events(l.LogID(), l.Info().Head, 10, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Events) != 0 {
		t.Fatalf("超时应返回空页: %+v", page.Events)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("wait 超时不应久等: %v", elapsed)
	}
}

// TestAckTrimsMemoryAndDeletesSegments 确认推进游标：确认过的内存条目释放、
// 整段已确认的段文件删除（活动段先轮换再删）；部分确认不动段文件，段里已确认的
// 事件仍可读；重复确认与更小的序号是无操作。
func TestAckTrimsMemoryAndDeletesSegments(t *testing.T) {
	dir := t.TempDir()
	cfg, _ := testCfg(dir, func(c *Config) { c.BufferBytes = 128; c.SpillBytes = 8 << 20 })
	l := mustOpen(t, cfg)
	logID := l.LogID()
	for i := 0; i < 20; i++ {
		feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	}
	info := l.Info()
	if info.SpillBytes == 0 {
		t.Fatal("应有事件落盘")
	}
	head := info.Head
	if err := l.Ack(logID, 2); err != nil {
		t.Fatal(err)
	}
	if got := l.Info().Acked; got != 2 {
		t.Fatalf("acked = %d, want 2", got)
	}
	if err := l.Ack(logID, 1); err != nil { // 小于已确认：无操作
		t.Fatal(err)
	}
	if got := l.Info().Acked; got != 2 {
		t.Fatalf("更小的确认应无操作: %d", got)
	}
	// 部分确认：段只在整段都已确认时才删，段文件与读取结果都不变。
	if remaining := segPaths(t, dir); len(remaining) == 0 {
		t.Fatal("部分确认不应删除段文件")
	}
	page, err := l.Events(logID, 0, 1000, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Events) == 0 || page.Events[0].Seq != 1 || page.Gap != nil {
		t.Fatalf("部分确认后段内事件仍应可读: gap=%+v events=%+v", page.Gap, page.Events)
	}

	if err := l.Ack(logID, head); err != nil {
		t.Fatal(err)
	}
	info = l.Info()
	if info.Acked != head || info.MemBytes != 0 || info.SpillBytes != 0 {
		t.Fatalf("全部确认后应释放干净: %+v", info)
	}
	if remaining := segPaths(t, dir); len(remaining) != 0 {
		t.Errorf("整段确认后段文件应删除, 还剩 %v", remaining)
	}
	// 再确认同一序号是无操作。
	if err := l.Ack(logID, head); err != nil {
		t.Fatal(err)
	}
}

// TestCrashReattachedSegmentKeepsSeqContiguous 崩溃恢复让序号跳到预留上限后，重开接上
// 的活动段对不上第一条落盘记录：有记录的段要封存、空段（崩溃前刚轮换、只剩半行）要
// 删掉，都从以该记录序号命名的新段写起。否则段内出现空洞或段名谎报首序号，读者以
// 截断处为 after 再请求时既拿不到事件也拿不到缺口，永远卡住。
func TestCrashReattachedSegmentKeepsSeqContiguous(t *testing.T) {
	half := []byte(`{"seq":5,"ts_ms":173277000`)
	for _, tc := range []struct {
		name      string
		emptyLast bool
	}{
		{"last segment has records", false},
		{"last segment empty", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			var stale string
			if tc.emptyLast {
				craftSegment(t, dir, 1, []uint64{1, 2, 3, 4}, nil)
				stale = craftSegment(t, dir, 5, nil, half)
			} else {
				craftSegment(t, dir, 1, []uint64{1, 2, 3, 4}, half)
			}
			craftMeta(t, dir, metaFile{
				Format: metaFormat, LogID: "aaae0000000000000000000000000002",
				ReservedUntil: 4096, Clean: false, NextSeq: 5,
			})
			cfg, _ := testCfg(dir, func(c *Config) { c.BufferBytes = 128; c.SpillBytes = 8 << 20 })
			l := mustOpen(t, cfg)
			logID := l.LogID()
			for i := 0; i < 5; i++ {
				feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
			}
			if l.Info().SpillBytes == 0 {
				t.Fatal("应有事件落盘")
			}
			for _, p := range segPaths(t, dir) {
				if stale != "" && p == stale {
					t.Errorf("对不上首序号的空段应删除: %s", p)
				}
			}
			page, err := l.Events(logID, 0, 1000, 0)
			if err != nil {
				t.Fatal(err)
			}
			if len(page.Events) != 4 || page.Events[3].Seq != 4 || page.Gap != nil {
				t.Fatalf("第一页应在崩溃区间前截断: gap=%+v events=%+v", page.Gap, page.Events)
			}
			page, err = l.Events(logID, 4, 1000, 0)
			if err != nil {
				t.Fatal(err)
			}
			if page.Gap == nil || page.Gap.From != 5 || page.Gap.To != 4095 || !page.Gap.Partial {
				t.Fatalf("崩溃区间应作为前导缺口上报: %+v", page.Gap)
			}
			if len(page.Events) == 0 || page.Events[0].Seq != 4096 {
				t.Fatalf("缺口之后应从 relay_started (4096) 开始: %+v", page.Events)
			}
			for i := 1; i < len(page.Events); i++ {
				if page.Events[i].Seq != page.Events[i-1].Seq+1 {
					t.Fatalf("序号应连续: %+v", page.Events)
				}
			}
		})
	}
}
