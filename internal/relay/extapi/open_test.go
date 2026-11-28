package extapi

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/remote-assist/tool/pkg/relayext"
)

// ---- 第 3 步：序号预留与启动恢复 ----

// craftMeta 写一份元数据文件。
func craftMeta(t *testing.T, dir string, m metaFile) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, extDirName), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeMetaAtomic(filepath.Join(dir, extDirName, "meta.json"), &m, false); err != nil {
		t.Fatal(err)
	}
}

// craftSegment 写一个段文件：seqs 各一条连接事件（完整行），extra 追加在尾部
// （构造崩溃残留的半行）。
func craftSegment(t *testing.T, dir string, first uint64, seqs []uint64, extra []byte) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, extDirName), 0o700); err != nil {
		t.Fatal(err)
	}
	var b []byte
	for _, seq := range seqs {
		line, err := buildLine(seq, 1732770000000+int64(seq), "00000000000000000000000000000000", relayext.EventConn, connEvent("192.0.2.10"))
		if err != nil {
			t.Fatal(err)
		}
		b = append(b, line...)
	}
	b = append(b, extra...)
	path := filepath.Join(dir, extDirName, segName(first))
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// segPaths 列出事件目录里的段文件。
func segPaths(t *testing.T, dir string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, extDirName, "seg-*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return matches
}

// TestFreshDirStartsNewLog 全新目录：拿进程锁（.lock 在）、写 clean=false 元数据、
// relay_started 是第一条事件（prev_clean 为 null、log_continued 为 false）、
// 首次发号前预留块已持久化。
func TestFreshDirStartsNewLog(t *testing.T) {
	dir := t.TempDir()
	cfg, _ := testCfg(dir, func(c *Config) { c.SpillBytes = 8 << 20 })
	l := mustOpen(t, cfg)
	if _, err := os.Stat(filepath.Join(dir, extDirName, ".lock")); err != nil {
		t.Fatalf("事件目录应持有进程锁文件: %v", err)
	}
	evs := collectAll(t, l)
	if len(evs) != 1 || evs[0].Type != relayext.EventRelayStarted || evs[0].Seq != 1 {
		t.Fatalf("首条事件应是 seq=1 的 relay_started: %+v", evs)
	}
	var started relayext.RelayStartedData
	if err := json.Unmarshal(evs[0].Data, &started); err != nil {
		t.Fatal(err)
	}
	if started.Version != "v9.9.9-test" || started.StartedAtMs != 1732770000000 {
		t.Errorf("relay_started 数据 = %+v", started)
	}
	if started.PrevClean != nil {
		t.Errorf("全新日志的 prev_clean 应为 null: %v", *started.PrevClean)
	}
	if started.LogContinued {
		t.Error("全新日志不应标记沿用")
	}
	feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	waitMetaFile(t, dir, func(m metaFile) bool { return m.ReservedUntil == 4096 }, "首次发号前应持久化预留块")
}

// TestCleanTrueContinuesLog 上次正常关停：沿用 log_id 与 next_seq，段文件原样保留，
// relay_started 标记 prev_clean=true、log_continued=true，新事件接着编。
func TestCleanTrueContinuesLog(t *testing.T) {
	dir := t.TempDir()
	craftSegment(t, dir, 1, []uint64{1, 2, 3, 4}, nil)
	craftMeta(t, dir, metaFile{
		Format: metaFormat, LogID: "aaae0000000000000000000000000001",
		ReservedUntil: 4096, Acked: 2, Clean: true, NextSeq: 5, LastTsMs: 1732770000400,
	})
	cfg, fc := testCfg(dir, func(c *Config) { c.SpillBytes = 8 << 20 })
	l := mustOpen(t, cfg)
	if got := l.LogID(); got != "aaae0000000000000000000000000001" {
		t.Errorf("log_id = %q, want 沿用", got)
	}
	evs := collectAll(t, l)
	if len(evs) != 5 {
		t.Fatalf("应保留 4 条旧事件加 relay_started, got %d", len(evs))
	}
	if evs[4].Seq != 5 || evs[4].Type != relayext.EventRelayStarted {
		t.Fatalf("relay_started 应为 seq=5: %+v", evs[4])
	}
	var started relayext.RelayStartedData
	if err := json.Unmarshal(evs[4].Data, &started); err != nil {
		t.Fatal(err)
	}
	if started.PrevClean == nil || !*started.PrevClean || !started.LogContinued {
		t.Errorf("正常关停后应标记 prev_clean=true、log_continued=true: %+v", started)
	}
	seq := feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	if seq != 6 {
		t.Errorf("新事件应接着编 seq=6, got %d", seq)
	}
	fc.Advance(2 * DefaultMetaInterval)
	feed(t, l, relayext.EventConn, connEvent("192.0.2.10")) // seq=7，限频到期后的第一条事件触发元数据写
	waitMetaFile(t, dir, func(m metaFile) bool {
		return !m.Clean && m.NextSeq == 8 && m.ReservedUntil == 4096 && m.Acked == 2
	}, "恢复后元数据应是 clean=false 且 next_seq 接着编")
}

// TestCrashRecoveryPartialGap 上次崩溃：截掉段尾半行；L = max(acked, 盘上最后序号)；
// next_seq 跳到 reserved_until；[L+1, reserved_until-1] 记 partial 丢弃区间；
// relay_started 标记 prev_clean=false。
func TestCrashRecoveryPartialGap(t *testing.T) {
	dir := t.TempDir()
	path := craftSegment(t, dir, 1, []uint64{1, 2, 3, 4}, []byte(`{"seq":5,"ts_ms":173277000`))
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	craftMeta(t, dir, metaFile{
		Format: metaFormat, LogID: "aaae0000000000000000000000000002",
		ReservedUntil: 100, Acked: 40, Clean: false, NextSeq: 57, LastTsMs: 1732770000500,
	})
	cfg, fc := testCfg(dir, func(c *Config) { c.SpillBytes = 8 << 20 })
	l := mustOpen(t, cfg)

	st2, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st2.Size() >= st.Size() {
		t.Errorf("崩溃残留的半行应被截掉: %d -> %d", st.Size(), st2.Size())
	}
	l.mu.Lock()
	drops := append([]dropInterval(nil), l.drops...)
	head := l.head
	l.mu.Unlock()
	if len(drops) != 1 || drops[0].From != 41 || drops[0].To != 99 || !drops[0].Partial {
		t.Fatalf("应记 partial 缺口 [41,99]: %+v", drops)
	}
	if drops[0].FromTsMs != 1732770000500 {
		t.Errorf("缺口起始时刻应取 last_ts_ms: %d", drops[0].FromTsMs)
	}
	if head != 100 {
		t.Errorf("head 应为 reserved_until = 100（含 relay_started）, got %d", head)
	}
	evs := collectAll(t, l)
	if len(evs) != 5 || evs[4].Seq != 100 || evs[4].Type != relayext.EventRelayStarted {
		t.Fatalf("relay_started 应为 seq=100: %+v", evs)
	}
	var started relayext.RelayStartedData
	if err := json.Unmarshal(evs[4].Data, &started); err != nil {
		t.Fatal(err)
	}
	if started.PrevClean == nil || *started.PrevClean || !started.LogContinued {
		t.Errorf("崩溃后应标记 prev_clean=false、log_continued=true: %+v", started)
	}
	seq := feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	if seq != 101 {
		t.Errorf("恢复后新事件应从 101 续编, got %d", seq)
	}
	fc.Advance(2 * DefaultMetaInterval)
	feed(t, l, relayext.EventConn, connEvent("192.0.2.10")) // seq=102，限频到期后的第一条事件触发元数据写
	waitMetaFile(t, dir, func(m metaFile) bool {
		return m.NextSeq == 103 && m.ReservedUntil == 4196 && !m.Clean
	}, "崩溃恢复后元数据应跳过可能已发出的序号")
}

// TestMissingMetaStartsFreshLog 元数据缺失或损坏：换新 log_id、序号从 1 起、删除旧段。
func TestMissingMetaStartsFreshLog(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, extDirName), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, extDirName, "meta.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	craftSegment(t, dir, 1, []uint64{1, 2, 3}, nil)
	cfg, _ := testCfg(dir, func(c *Config) { c.SpillBytes = 8 << 20 })
	l := mustOpen(t, cfg)
	if remaining := segPaths(t, dir); len(remaining) != 0 {
		t.Errorf("旧段文件应被删除, 还剩 %v", remaining)
	}
	evs := collectAll(t, l)
	if len(evs) != 1 || evs[0].Seq != 1 || evs[0].Type != relayext.EventRelayStarted {
		t.Fatalf("新日志应以 seq=1 的 relay_started 开始: %+v", evs)
	}
	if l.LogID() == "aaae0000000000000000000000000002" {
		t.Error("应换新 log_id")
	}
}

// TestReserveBlockExtendsBeforeCrossing 发出 >= reserved_until 的序号前先把新预留块
// 写进元数据。
func TestReserveBlockExtendsBeforeCrossing(t *testing.T) {
	dir := t.TempDir()
	cfg, _ := testCfg(dir, func(c *Config) { c.SpillBytes = 16 << 20 })
	l := mustOpen(t, cfg)
	for i := 0; i < 4096; i++ {
		feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	}
	waitMetaFile(t, dir, func(m metaFile) bool { return m.ReservedUntil == 8192 }, "越过预留块前应先持久化下一块")
	if drops := dropsOf(t, l); len(drops) != 0 {
		t.Errorf("预留不应产生丢弃: %+v", drops)
	}
}

// TestReserveFailureStopsIssuingThenReplaysDrops 预留写失败：停发 >= reserved_until
// 的序号（事件按生产端丢弃计数），重试间隔过后恢复并补发一条 dropped。
func TestReserveFailureStopsIssuingThenReplaysDrops(t *testing.T) {
	dir := t.TempDir()
	cfg, fc := testCfg(dir, func(c *Config) { c.SpillBytes = 8 << 20 })
	l := mustOpen(t, cfg)

	// 注入前先成功预留一格（打开时 relay_started 用掉 seq=1，预留块从 4096 起跳到
	// 8192）。以下直接驱动内部状态（此时写入者空闲、无并发）。
	if !l.reserveFor(l.reserved) {
		t.Fatal("注入前的预留应成功")
	}
	boom := errors.New("injected meta failure")
	fail := func() error { return boom }
	l.failMeta.Store(&fail)

	stopAt := l.reserved
	l.mu.Lock()
	l.nextSeq = stopAt
	l.head = stopAt - 1
	l.mu.Unlock()
	if l.reserveFor(l.nextSeq) {
		t.Fatal("注入失败后的边界预留应停发")
	}

	// 停发期内投递：事件按生产端丢弃计数（计数在限频补发失败后放回，不丢账），
	// 不发出新序号。
	for i := 0; i < 5; i++ {
		l.ch <- intakeMsg{typ: relayext.EventConn, data: connEvent("192.0.2.10")}
	}
	waitFor(t, func() bool { return l.Info().Dropped.Conn == 5 }, "停发期事件应按生产端丢弃计数且不丢账")
	if info := l.Info(); info.Head != stopAt-1 {
		t.Fatalf("停发期内不应发出新序号, head = %d", info.Head)
	}

	// 重试间隔过后恢复：dropped 补记停发期的 5 条，之后新事件正常发号。新事件与
	// dropped 谁先拿到序号取决于处理顺序，两种顺序都合法。
	l.failMeta.Store(nil)
	fc.Advance(DefaultReserveRetry + time.Second)
	l.ch <- intakeMsg{typ: relayext.EventConn, data: connEvent("192.0.2.10")}
	waitFor(t, func() bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.head >= stopAt+1
	}, "恢复后应补发 dropped 并发出新事件")
	evs := collectAll(t, l)
	if len(evs) != 3 || evs[0].Type != relayext.EventRelayStarted || evs[0].Seq != 1 {
		t.Fatalf("应发出 relay_started、dropped、conn 共 3 条: %+v", evs)
	}
	assertDropped := func(e relayext.Event, seq uint64) relayext.DroppedData {
		t.Helper()
		if e.Type != relayext.EventDropped || e.Seq != seq {
			t.Fatalf("dropped 应为 seq=%d: %+v", seq, e)
		}
		var d relayext.DroppedData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		if d.Counts.Conn != 5 {
			t.Errorf("dropped 应补记 5 条 conn: %+v", d.Counts)
		}
		return d
	}
	assertConn := func(e relayext.Event, seq uint64) {
		t.Helper()
		if e.Type != relayext.EventConn || e.Seq != seq {
			t.Fatalf("新事件应为 seq=%d 的 conn: %+v", seq, e)
		}
	}
	if evs[1].Type == relayext.EventDropped {
		assertDropped(evs[1], stopAt)
		assertConn(evs[2], stopAt+1)
	} else {
		assertConn(evs[1], stopAt)
		assertDropped(evs[2], stopAt+1)
	}
}

// TestLateDropsReplayedBeforeStarted 元数据里记着上次进程的迟到丢弃时，本次启动在
// relay_started 之前补发一条 dropped 并清零。
func TestLateDropsReplayedBeforeStarted(t *testing.T) {
	dir := t.TempDir()
	craftMeta(t, dir, metaFile{
		Format: metaFormat, LogID: "aaae0000000000000000000000000003",
		ReservedUntil: 4096, Clean: true, NextSeq: 1,
		LateDrops: relayext.DroppedData{
			Counts:   relayext.DropCounts{Conn: 2, Traffic: 1},
			FromTsMs: 1732770001000, ToTsMs: 1732770002000,
		},
	})
	cfg, fc := testCfg(dir, func(c *Config) { c.SpillBytes = 8 << 20 })
	l := mustOpen(t, cfg)
	evs := collectAll(t, l)
	if len(evs) != 2 || evs[0].Type != relayext.EventDropped || evs[0].Seq != 1 {
		t.Fatalf("应先补发 dropped(seq=1): %+v", evs)
	}
	var dropped relayext.DroppedData
	if err := json.Unmarshal(evs[0].Data, &dropped); err != nil {
		t.Fatal(err)
	}
	if dropped.Counts.Conn != 2 || dropped.Counts.Traffic != 1 || dropped.FromTsMs != 1732770001000 {
		t.Errorf("dropped 数据 = %+v", dropped)
	}
	if evs[1].Type != relayext.EventRelayStarted || evs[1].Seq != 2 {
		t.Errorf("relay_started 应为 seq=2: %+v", evs[1])
	}
	fc.Advance(2 * DefaultMetaInterval)
	feed(t, l, relayext.EventConn, connEvent("192.0.2.10")) // seq=3，限频到期后的第一条事件触发元数据写
	waitMetaFile(t, dir, func(m metaFile) bool { return m.LateDrops.Counts.Conn == 0 }, "补发后 late_drops 应清零")
}

// TestLockReleasedOnClose Close 释放进程锁，同一目录可立即重新打开。Close 不做收尾
// （那是关停收尾接口的职责），所以重开按崩溃恢复继续原 log_id：序号从预留块续编，
// 不与原序号重叠。
func TestLockReleasedOnClose(t *testing.T) {
	dir := t.TempDir()
	cfg, _ := testCfg(dir, func(c *Config) { c.SpillBytes = 8 << 20 })
	l := mustOpen(t, cfg)
	feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	logID := l.LogID()
	l.Close()

	l2, err := Open(context.Background(), cfg)
	if err != nil {
		t.Fatalf("释放锁后应能重新打开: %v", err)
	}
	defer l2.Close()
	if got := l2.LogID(); got != logID {
		t.Errorf("重开应沿用 log_id: %q vs %q", got, logID)
	}
	// 未落盘的事件随进程丢失；崩溃恢复把 [last+1, reserved-1] 记为 partial 缺口，
	// relay_started 从 reserved_until=4096 续编——原序号不被重用。
	evs := collectAll(t, l2)
	if len(evs) != 1 || evs[0].Type != relayext.EventRelayStarted || evs[0].Seq != 4096 {
		t.Fatalf("重开应按崩溃恢复从预留块续编: %+v", evs)
	}
	if drops := dropsOf(t, l2); len(drops) == 0 || !drops[0].Partial {
		t.Errorf("崩溃恢复应记 partial 缺口: %+v", drops)
	}
}
