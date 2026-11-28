package extapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/relay"
	"github.com/remote-assist/tool/pkg/relayext"
)

// ---- 第 8 步：写入者收尾与 Open 时限 ----
//
// 关停（存储侧，方案 §4.6.6 第 3–5 步）：封口并追加最终事件 → 唤醒挂起的长轮询，最近
// 有过读取时最多等一会儿让确认追到 head → 写入者收尾：内存里剩下的事件落盘，落不了盘
// 的按类记精确丢弃区间；有状态目录、持锁且元数据可写时写 clean=true 并 fsync，否则
// 不写任何文件。

// shutdownNow 以不限时的 ctx 关停。
func shutdownNow(t *testing.T, l *EventLog) {
	t.Helper()
	if err := l.Shutdown(context.Background(), relay.FinalBatch{}); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}

// startedOf 解析 relay_started 的数据。
func startedOf(t *testing.T, ev relayext.Event) relayext.RelayStartedData {
	t.Helper()
	if ev.Type != relayext.EventRelayStarted {
		t.Fatalf("应为 relay_started: %+v", ev)
	}
	var d relayext.RelayStartedData
	if err := json.Unmarshal(ev.Data, &d); err != nil {
		t.Fatal(err)
	}
	return d
}

// TestShutdownSpillsMemoryAndMarksClean 开启落盘：内存里剩下的事件全部落盘，元数据
// clean=true、next_seq 接着 head，并释放进程锁；下次打开沿用日志，旧事件全部可读、
// 没有缺口，relay_started 标记上次正常关停。
func TestShutdownSpillsMemoryAndMarksClean(t *testing.T) {
	dir := t.TempDir()
	cfg, _ := testCfg(dir, func(c *Config) { c.SpillBytes = 8 << 20 })
	l := mustOpen(t, cfg)
	logID := l.LogID()
	for i := 0; i < 5; i++ {
		feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	}
	shutdownNow(t, l)
	info := l.Info()
	head := info.Head // relay_started + 5 条 + relay_stopping
	if head != 7 || info.MemBytes != 0 || info.SpillBytes == 0 {
		t.Fatalf("收尾后内存应全部落盘: %+v", info)
	}
	m := readMetaOnDisk(t, dir)
	if !m.Clean || m.NextSeq != head+1 || len(m.Drops) != 0 {
		t.Fatalf("收尾元数据 = %+v", m)
	}

	// 不调 Close：收尾本身就应释放进程锁，下次打开能拿到锁并沿用日志。
	l2 := mustOpen(t, cfg)
	if l2.LogID() != logID || l2.Info().SpillState != relayext.SpillOK {
		t.Fatalf("应沿用原日志: %q %+v", l2.LogID(), l2.Info())
	}
	page, err := l2.Events(logID, 0, 1000, 0)
	if err != nil {
		t.Fatal(err)
	}
	if page.Gap != nil || len(page.Events) != int(head)+1 {
		t.Fatalf("旧事件应全部可读且无缺口: gap=%+v n=%d", page.Gap, len(page.Events))
	}
	if page.Events[head-1].Type != relayext.EventRelayStopping {
		t.Errorf("旧日志应以 relay_stopping 结尾: %+v", page.Events[head-1])
	}
	started := startedOf(t, page.Events[head])
	if started.PrevClean == nil || !*started.PrevClean || !started.LogContinued {
		t.Errorf("应标记上次正常关停: %+v", started)
	}
}

// TestShutdownWithoutSpillRecordsExactDrops 有状态目录但不落盘：内存里剩下的事件按类
// 记精确丢弃区间（partial=false）并写 clean=true。下次打开：从头读到的是精确缺口；
// 上次已追平的消费方看不到任何缺口。
func TestShutdownWithoutSpillRecordsExactDrops(t *testing.T) {
	dir := t.TempDir()
	cfg, _ := testCfg(dir, nil) // SpillBytes = 0
	l := mustOpen(t, cfg)
	logID := l.LogID()
	for i := 0; i < 5; i++ {
		feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	}
	shutdownNow(t, l)
	head := l.Info().Head
	m := readMetaOnDisk(t, dir)
	if !m.Clean || m.NextSeq != head+1 {
		t.Fatalf("收尾元数据 = %+v", m)
	}
	if len(m.Drops) != 1 || m.Drops[0].From != 1 || m.Drops[0].To != head ||
		m.Drops[0].Counts.Conn != 5 || m.Drops[0].Partial {
		t.Fatalf("内存剩余事件应记成一段精确丢弃区间: %+v", m.Drops)
	}

	l2 := mustOpen(t, cfg)
	page, err := l2.Events(logID, 0, 1000, 0)
	if err != nil {
		t.Fatal(err)
	}
	if page.Gap == nil || page.Gap.From != 1 || page.Gap.To != head || page.Gap.Partial || page.Gap.Counts.Conn != 5 {
		t.Fatalf("从头读应得到精确缺口: %+v", page.Gap)
	}
	page, err = l2.Events(logID, head, 1000, 0)
	if err != nil {
		t.Fatal(err)
	}
	if page.Gap != nil || len(page.Events) != 1 || page.Events[0].Seq != head+1 {
		t.Fatalf("已追平的消费方不应看到缺口: gap=%+v events=%+v", page.Gap, page.Events)
	}
}

// TestShutdownDegradedTriesSpillOnce 落盘降级中关停：收尾时不等重试点，先尝试一次
// 落盘；成功则内存剩余事件全部进段，收尾不新增丢弃区间。
func TestShutdownDegradedTriesSpillOnce(t *testing.T) {
	dir := t.TempDir()
	cfg, _ := testCfg(dir, func(c *Config) { c.BufferBytes = 512; c.SpillBytes = 8 << 20 })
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
	if st := l.Info().SpillState; st != relayext.SpillDegraded {
		t.Fatalf("应已进入落盘降级: %q", st)
	}
	l.failSeg.Store(nil) // 磁盘恢复，但重试点未到（假时钟不动）
	// 先单独封口：封口追加的事件仍按降级处理（溢出丢最旧），之后的丢弃区间才是基准。
	l.Seal(relay.FinalBatch{})
	before := dropsOf(t, l)
	if len(before) == 0 {
		t.Fatal("降级期间应有丢弃区间")
	}
	shutdownNow(t, l)
	if info := l.Info(); info.MemBytes != 0 {
		t.Fatalf("收尾应把内存剩余事件落盘: %+v", info)
	}
	m := readMetaOnDisk(t, dir)
	if !m.Clean {
		t.Fatal("应写 clean=true")
	}
	if len(m.Drops) != len(before) {
		t.Fatalf("落盘成功不应新增丢弃区间: before=%+v after=%+v", before, m.Drops)
	}
	// 重开后从最后一段丢弃之后读到 relay_stopping，序号连续。
	head := l.Info().Head
	l2 := mustOpen(t, cfg)
	after := before[len(before)-1].To
	page, err := l2.Events(logID, after, 1000, 0)
	if err != nil {
		t.Fatal(err)
	}
	if page.Gap != nil || len(page.Events) == 0 || page.Events[0].Seq != after+1 {
		t.Fatalf("降级后的剩余事件应已落盘: gap=%+v events=%+v", page.Gap, page.Events)
	}
	var sawStopping bool
	for _, ev := range page.Events {
		if ev.Seq == head && ev.Type == relayext.EventRelayStopping {
			sawStopping = true
		}
	}
	if !sawStopping {
		t.Errorf("应读到 seq=%d 的 relay_stopping: %+v", head, page.Events)
	}
}

// TestShutdownDegradedSpillFailureRecordsExactDrops 降级中关停且落盘仍失败：剩余事件
// 按类记精确丢弃区间，clean=true 照写；盘上保留的与丢弃区间合起来覆盖全部序号，
// 不留没记账的空洞。
func TestShutdownDegradedSpillFailureRecordsExactDrops(t *testing.T) {
	dir := t.TempDir()
	cfg, _ := testCfg(dir, func(c *Config) { c.BufferBytes = 512; c.SpillBytes = 8 << 20 })
	l := mustOpen(t, cfg)
	logID := l.LogID()
	const total = 20
	for i := 0; i < total/2; i++ {
		feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	}
	boom := errors.New("injected disk failure")
	fail := func() error { return boom }
	l.failSeg.Store(&fail)
	for i := 0; i < total/2; i++ {
		feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	}
	shutdownNow(t, l)
	head := l.Info().Head
	m := readMetaOnDisk(t, dir)
	if !m.Clean || m.NextSeq != head+1 {
		t.Fatalf("收尾元数据 = %+v", m)
	}
	if len(m.Drops) == 0 || m.Drops[len(m.Drops)-1].To != head {
		t.Fatalf("剩余事件应记进丢弃区间直到 head: %+v", m.Drops)
	}
	var dropped uint64
	for _, d := range m.Drops {
		if d.Partial {
			t.Fatalf("关停时的丢弃条数精确，不应 partial: %+v", d)
		}
		dropped += d.Counts.Conn
	}

	l2 := mustOpen(t, cfg)
	var onDisk uint64
	var cursor uint64
	for cursor < head {
		page, err := l2.Events(logID, cursor, 1000, 0)
		if err != nil {
			t.Fatal(err)
		}
		if page.Gap != nil {
			if page.Gap.Partial {
				t.Fatalf("缺口不应 partial: %+v", page.Gap)
			}
			cursor = page.Gap.To
			continue
		}
		if len(page.Events) == 0 {
			t.Fatalf("游标 %d 之后既无事件也无缺口", cursor)
		}
		for _, ev := range page.Events {
			if ev.Seq <= head && ev.Type == relayext.EventConn {
				onDisk++
			}
		}
		cursor = page.Events[len(page.Events)-1].Seq
	}
	if onDisk+dropped != total {
		t.Fatalf("盘上 %d 条 + 丢弃 %d 条 应等于投递的 %d 条", onDisk, dropped, total)
	}
}

// TestShutdownPureMemoryWritesNothing 纯内存状态（拿不到锁、启动写元数据失败）关停：
// 不写任何文件。
func TestShutdownPureMemoryWritesNothing(t *testing.T) {
	t.Run("locked", func(t *testing.T) {
		dir := t.TempDir()
		evDir := filepath.Join(dir, extDirName)
		if err := os.MkdirAll(evDir, 0o700); err != nil {
			t.Fatal(err)
		}
		lk, err := acquireFileLock(procLockPath(evDir))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = lk.Close() })
		cfg, _ := testCfg(dir, func(c *Config) { c.SpillBytes = 8 << 20 })
		l := mustOpen(t, cfg)
		feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
		shutdownNow(t, l)
		if _, err := os.Stat(filepath.Join(evDir, "meta.json")); !os.IsNotExist(err) {
			t.Fatalf("纯内存状态关停不应写元数据: %v", err)
		}
		if segs := segPaths(t, dir); len(segs) != 0 {
			t.Fatalf("纯内存状态关停不应写段文件: %v", segs)
		}
	})
	t.Run("meta error", func(t *testing.T) {
		dir := t.TempDir()
		craftMeta(t, dir, metaFile{
			Format: metaFormat, LogID: "aaae0000000000000000000000000006",
			ReservedUntil: 4096, Clean: true, NextSeq: 5,
		})
		mp := filepath.Join(dir, extDirName, "meta.json")
		orig, err := os.ReadFile(mp)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dir, extDirName, "meta.json.tmp"), 0o700); err != nil {
			t.Fatal(err)
		}
		cfg, _ := testCfg(dir, func(c *Config) { c.SpillBytes = 8 << 20 })
		l := mustOpen(t, cfg)
		feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
		// 磁盘在关停前恢复也不能写：纯内存日志的 log_id 与序号和盘上日志无关。
		if err := os.Remove(filepath.Join(dir, extDirName, "meta.json.tmp")); err != nil {
			t.Fatal(err)
		}
		shutdownNow(t, l)
		got, err := os.ReadFile(mp)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, orig) {
			t.Fatalf("元数据不应被改写:\n%s", got)
		}
		if segs := segPaths(t, dir); len(segs) != 0 {
			t.Fatalf("纯内存状态关停不应写段文件: %v", segs)
		}
	})
}

// TestShutdownWaitsForAckAfterRecentRead 最近有过读取：封口后等确认追到 head 再收尾，
// 确认到达即继续；收尾元数据带上这次确认。
func TestShutdownWaitsForAckAfterRecentRead(t *testing.T) {
	dir := t.TempDir()
	cfg, _ := testCfg(dir, func(c *Config) { c.AckWait = 5 * time.Second })
	l := mustOpen(t, cfg)
	logID := l.LogID()
	feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	if _, err := l.Events(logID, 0, 1000, 0); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- l.Shutdown(context.Background(), relay.FinalBatch{}) }()
	// 消费方读到尾部（含 relay_stopping）后确认。
	var head uint64
	waitFor(t, func() bool {
		page, err := l.Events(logID, 0, 1000, 0)
		if err != nil || len(page.Events) == 0 {
			return false
		}
		last := page.Events[len(page.Events)-1]
		head = last.Seq
		return last.Type == relayext.EventRelayStopping
	}, "应能读到 relay_stopping")
	select {
	case err := <-done:
		t.Fatalf("确认追上 head 之前不应收尾: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	start := time.Now()
	if err := l.Ack(logID, head); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("确认到达后应立即收尾")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("确认到达后收尾太慢: %v", elapsed)
	}
	if m := readMetaOnDisk(t, dir); !m.Clean || m.Acked != head {
		t.Fatalf("收尾元数据应带上确认: %+v", m)
	}
}

// TestShutdownAckWaitBounds 等确认的边界：没有最近读取不等；读取已超过最近读取判定
// 时长不等；有最近读取但一直不确认，最多等 AckWait，之后照常收尾。
func TestShutdownAckWaitBounds(t *testing.T) {
	t.Run("never read", func(t *testing.T) {
		cfg, _ := testCfg(t.TempDir(), func(c *Config) { c.AckWait = 10 * time.Second })
		l := mustOpen(t, cfg)
		start := time.Now()
		shutdownNow(t, l)
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Errorf("没有读者时不应等确认: %v", elapsed)
		}
	})
	t.Run("stale read", func(t *testing.T) {
		cfg, fc := testCfg(t.TempDir(), func(c *Config) { c.AckWait = 10 * time.Second })
		l := mustOpen(t, cfg)
		if _, err := l.Events(l.LogID(), 0, 10, 0); err != nil {
			t.Fatal(err)
		}
		fc.Advance(DefaultRecentRead + time.Second)
		start := time.Now()
		shutdownNow(t, l)
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Errorf("读取早已过期时不应等确认: %v", elapsed)
		}
	})
	t.Run("no ack", func(t *testing.T) {
		dir := t.TempDir()
		cfg, _ := testCfg(dir, func(c *Config) { c.AckWait = 150 * time.Millisecond })
		l := mustOpen(t, cfg)
		if _, err := l.Events(l.LogID(), 0, 10, 0); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		shutdownNow(t, l)
		elapsed := time.Since(start)
		if elapsed < 150*time.Millisecond || elapsed > 3*time.Second {
			t.Errorf("一直不确认应等满 AckWait 后收尾: %v", elapsed)
		}
		if m := readMetaOnDisk(t, dir); !m.Clean {
			t.Fatal("等确认超时也要照常收尾")
		}
	})
	t.Run("deadline", func(t *testing.T) {
		dir := t.TempDir()
		cfg, _ := testCfg(dir, func(c *Config) { c.AckWait = 10 * time.Second })
		l := mustOpen(t, cfg)
		if _, err := l.Events(l.LogID(), 0, 10, 0); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		start := time.Now()
		_ = l.Shutdown(ctx, relay.FinalBatch{})
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Errorf("总 deadline 应截断等确认: %v", elapsed)
		}
		waitMetaFile(t, dir, func(m metaFile) bool { return m.Clean }, "deadline 到了也不跳过写盘收尾")
	})
}

// TestShutdownReleasesLongPolls 关停唤醒挂起的长轮询（读到尾部的 relay_stopping）；
// 收尾之后新的长轮询立即返回，不拖住 HTTP 关停。
func TestShutdownReleasesLongPolls(t *testing.T) {
	cfg, _ := testCfg("", func(c *Config) { c.AckWait = 100 * time.Millisecond })
	l := mustOpen(t, cfg)
	logID := l.LogID()
	head := l.Info().Head
	got := make(chan relayext.EventsPage, 1)
	go func() {
		page, _ := l.Events(logID, head, 10, 10*time.Second)
		got <- page
	}()
	time.Sleep(50 * time.Millisecond)
	shutdownNow(t, l)
	select {
	case page := <-got:
		if len(page.Events) == 0 || page.Events[len(page.Events)-1].Type != relayext.EventRelayStopping {
			t.Fatalf("挂起的长轮询应读到 relay_stopping: %+v", page.Events)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("关停应唤醒挂起的长轮询")
	}
	start := time.Now()
	if _, err := l.Events(logID, l.Info().Head, 10, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("收尾之后的长轮询应立即返回: %v", elapsed)
	}
}

// TestShutdownCarriesUnissuedDropsToNextStart 预留失败停发期间关停：从未拿到序号的
// 生产端丢弃来不及补发 dropped，写进元数据的 late_drops；下次启动在 relay_started
// 之前补发，不漏账也不超发序号。
func TestShutdownCarriesUnissuedDropsToNextStart(t *testing.T) {
	dir := t.TempDir()
	cfg, _ := testCfg(dir, func(c *Config) { c.ReserveBlock = 8 })
	l := mustOpen(t, cfg)
	logID := l.LogID()
	for l.Info().Head < 7 {
		feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	}
	boom := errors.New("injected meta failure")
	fail := func() error { return boom }
	l.failMeta.Store(&fail)
	s := l.Sink()
	for i := 0; i < 3; i++ {
		s.Conn(connEvent("198.51.100.7"))
	}
	waitFor(t, func() bool { return l.Info().Dropped.Conn == 3 }, "停发期的事件应计入生产端丢弃")
	l.failMeta.Store(nil) // 磁盘恢复，但预留重试点未到（假时钟不动）
	shutdownNow(t, l)
	m := readMetaOnDisk(t, dir)
	if !m.Clean || m.NextSeq != 8 || m.LateDrops.Counts.Conn != 3 {
		t.Fatalf("未补发的丢弃应写进 late_drops: %+v", m)
	}

	l2 := mustOpen(t, cfg)
	page, err := l2.Events(logID, 7, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Events) < 2 || page.Events[0].Seq != 8 || page.Events[0].Type != relayext.EventDropped {
		t.Fatalf("下次启动应先补发 dropped: %+v", page.Events)
	}
	var d relayext.DroppedData
	if err := json.Unmarshal(page.Events[0].Data, &d); err != nil {
		t.Fatal(err)
	}
	if d.Counts.Conn != 3 {
		t.Errorf("补发的 dropped 计数 = %+v", d.Counts)
	}
	startedOf(t, page.Events[1])
}

// ---- Open 存储初始化时限 ----

// blockInitDisk 让下一次 Open 的磁盘初始化在拿到进程锁之后卡住，直到返回的函数被调用。
// 测试结束时放开并等被放弃的初始化释放进程锁（否则临时目录删不掉）。
func blockInitDisk(t *testing.T, dir string) (release func()) {
	t.Helper()
	ch := make(chan struct{})
	initDiskHook = func() { <-ch }
	var once bool
	release = func() {
		if !once {
			once = true
			close(ch)
		}
	}
	t.Cleanup(func() {
		initDiskHook = nil
		release()
		waitLockFree(t, dir)
	})
	return release
}

// waitLockFree 等事件目录的进程锁可以拿到。
func waitLockFree(t *testing.T, dir string) {
	t.Helper()
	waitFor(t, func() bool {
		lk, err := acquireFileLock(procLockPath(filepath.Join(dir, extDirName)))
		if err != nil {
			return false
		}
		_ = lk.Close()
		return true
	}, "被放弃的初始化应释放进程锁")
}

// TestOpenTimeoutFallsBackToMemory 存储初始化超过时限：本进程退化为纯内存
// （spill_state=meta_error、新 log_id），接口照常；卡住的初始化稍后完成时释放进程锁。
func TestOpenTimeoutFallsBackToMemory(t *testing.T) {
	dir := t.TempDir()
	release := blockInitDisk(t, dir)
	cfg, _ := testCfg(dir, func(c *Config) { c.OpenTimeout = 50 * time.Millisecond; c.SpillBytes = 8 << 20 })
	start := time.Now()
	l := mustOpen(t, cfg)
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("Open 应在时限后返回: %v", elapsed)
	}
	initDiskHook = nil
	if st := l.Info().SpillState; st != relayext.SpillMetaError {
		t.Fatalf("超时应退化为纯内存: %q", st)
	}
	evs := collectAll(t, l)
	if len(evs) != 1 || evs[0].Seq != 1 || evs[0].Type != relayext.EventRelayStarted {
		t.Fatalf("纯内存日志应以 seq=1 的 relay_started 开始: %+v", evs)
	}
	feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))

	// 卡住的初始化仍持有进程锁：另一个实例拿不到锁。
	l2 := mustOpen(t, cfg)
	if st := l2.Info().SpillState; st != relayext.SpillLocked {
		t.Fatalf("卡住的初始化应仍持锁: %q", st)
	}
	l2.Close()

	// 放开后，被放弃的初始化完成并释放锁，之后的实例能正常用磁盘。
	release()
	waitFor(t, func() bool {
		l3, err := Open(context.Background(), cfg)
		if err != nil {
			return false
		}
		ok := l3.Info().SpillState == relayext.SpillOK
		l3.Close()
		return ok
	}, "被放弃的初始化完成后应释放进程锁")
	shutdownNow(t, l)
	if segs := segPaths(t, dir); len(segs) != 0 {
		t.Fatalf("超时退化的纯内存日志不应写段文件: %v", segs)
	}
}

// TestOpenCanceledContextFails 启动被取消（ctx 结束）时 Open 返回错误，不装事件日志。
func TestOpenCanceledContextFails(t *testing.T) {
	dir := t.TempDir()
	blockInitDisk(t, dir)
	cfg, _ := testCfg(dir, nil)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	l, err := Open(ctx, cfg)
	if err == nil {
		l.Close()
		t.Fatal("ctx 取消时 Open 应返回错误")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("错误应包装 ctx 的取消原因: %v", err)
	}
}
