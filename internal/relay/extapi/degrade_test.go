package extapi

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/remote-assist/tool/pkg/relayext"
)

// ---- 第 4 步：三种纯内存降级 ----
//
// 磁盘上的任何问题都不致命：没有状态目录、启动时写 clean=false 失败、拿不到进程锁
// 三种情况下事件日志都退化为纯内存——换新 log_id、序号从 1 起，本进程不再碰元数据
// 与段文件（纯内存日志的序号与盘上日志无关，混写会让序号区间重叠）。接口照常可用。

// TestMemoryOnlyRestartsEachOpen 没有状态目录：不写任何文件，每次打开都是新日志。
func TestMemoryOnlyRestartsEachOpen(t *testing.T) {
	cfg, _ := testCfg("", nil)
	l := mustOpen(t, cfg)
	first := l.LogID()
	if info := l.Info(); info.SpillState != relayext.SpillOK {
		t.Errorf("纯内存日志的 spill_state = %q", info.SpillState)
	}
	feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	l.Close()

	l2, err := Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()
	if got := l2.LogID(); got == first {
		t.Error("纯内存日志每次打开应换新 log_id")
	}
	evs := collectAll(t, l2)
	if len(evs) != 1 || evs[0].Seq != 1 || evs[0].Type != relayext.EventRelayStarted {
		t.Fatalf("新日志应以 seq=1 的 relay_started 开始: %+v", evs)
	}
}

// TestLockedSecondInstancePureMemory 另一个实例持有进程锁：本实例退化为纯内存
// （spill_state=locked，新 log_id），不读也不写元数据与段文件。
func TestLockedSecondInstancePureMemory(t *testing.T) {
	dir := t.TempDir()
	craftMeta(t, dir, metaFile{
		Format: metaFormat, LogID: "aaae0000000000000000000000000004",
		ReservedUntil: 4096, Clean: true, NextSeq: 5,
	})
	lk, err := acquireFileLock(procLockPath(filepath.Join(dir, extDirName)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lk.Close() })

	cfg, _ := testCfg(dir, func(c *Config) { c.BufferBytes = 256; c.SpillBytes = 8 << 20 })
	l := mustOpen(t, cfg)
	if info := l.Info(); info.SpillState != relayext.SpillLocked {
		t.Errorf("拿不到锁的 spill_state = %q, want locked", info.SpillState)
	}
	if l.LogID() == "aaae0000000000000000000000000004" {
		t.Error("拿不到锁应换新 log_id")
	}
	evs := collectAll(t, l)
	if len(evs) != 1 || evs[0].Seq != 1 || evs[0].Type != relayext.EventRelayStarted {
		t.Fatalf("纯内存日志应以 seq=1 的 relay_started 开始: %+v", evs)
	}
	// 事件照常投递；内存超限不落盘（丢最旧），事件目录里不出现任何新文件。
	for i := 0; i < 30; i++ {
		feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	}
	if drops := dropsOf(t, l); len(drops) == 0 {
		t.Error("不落盘时内存超限应记丢弃区间")
	}
	if _, err := os.Stat(filepath.Join(dir, extDirName, "seg-00000000000000000001.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("纯内存状态不应写段文件: %v", err)
	}
	m, err := readMeta(filepath.Join(dir, extDirName, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !m.Clean || m.LogID != "aaae0000000000000000000000000004" || m.NextSeq != 5 {
		t.Errorf("元数据不应被碰: %+v", m)
	}
}

// TestMetaErrorDegradesToPureMemory 启动写 clean=false 失败（旧元数据还是上次正常
// 关停的 clean=true）：换新 log_id、序号从 1 起，不再碰元数据与段文件；
// spill_state=meta_error。下次启动磁盘恢复后按旧元数据回到原日志，两个 log_id 内
// 各自序号不重叠。
func TestMetaErrorDegradesToPureMemory(t *testing.T) {
	dir := t.TempDir()
	craftMeta(t, dir, metaFile{
		Format: metaFormat, LogID: "aaae0000000000000000000000000005",
		ReservedUntil: 4096, Clean: true, NextSeq: 5,
	})
	// 临时文件位置被目录占住，原子改名写必然失败。
	if err := os.MkdirAll(filepath.Join(dir, extDirName, "meta.json.tmp"), 0o700); err != nil {
		t.Fatal(err)
	}

	cfg, _ := testCfg(dir, func(c *Config) { c.BufferBytes = 256; c.SpillBytes = 8 << 20 })
	l := mustOpen(t, cfg)
	if info := l.Info(); info.SpillState != relayext.SpillMetaError {
		t.Errorf("写元数据失败的 spill_state = %q, want meta_error", info.SpillState)
	}
	if l.LogID() == "aaae0000000000000000000000000005" {
		t.Error("写元数据失败应换新 log_id")
	}
	evs := collectAll(t, l)
	if len(evs) != 1 || evs[0].Seq != 1 || evs[0].Type != relayext.EventRelayStarted {
		t.Fatalf("纯内存日志应以 seq=1 的 relay_started 开始: %+v", evs)
	}
	for i := 0; i < 30; i++ {
		feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	}
	if _, err := os.Stat(filepath.Join(dir, extDirName, "seg-00000000000000000001.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("纯内存状态不应写段文件: %v", err)
	}
	m, err := readMeta(filepath.Join(dir, extDirName, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !m.Clean || m.LogID != "aaae0000000000000000000000000005" || m.NextSeq != 5 {
		t.Errorf("元数据不应被碰: %+v", m)
	}
	l.Close()

	// 磁盘恢复（临时目录挪开）后重新打开：按旧元数据回到原日志接着编。
	if err := os.Remove(filepath.Join(dir, extDirName, "meta.json.tmp")); err != nil {
		t.Fatal(err)
	}
	l2, err := Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()
	if l2.LogID() != "aaae0000000000000000000000000005" {
		t.Errorf("磁盘恢复后应回到原日志: %q", l2.LogID())
	}
	seq := feed(t, l2, relayext.EventConn, connEvent("192.0.2.10"))
	if seq != 6 { // relay_started 占用 next_seq=5，新事件接着编
		t.Errorf("原日志应从 next_seq 续编, got %d", seq)
	}
}
