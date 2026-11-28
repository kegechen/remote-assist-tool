package extapi

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/remote-assist/tool/pkg/relayext"
)

// ---- 第 5 步：落盘降级与磁盘超限 ----

// TestDiskWriteFailureDegradesThenRecovers 磁盘写失败：活动段截回最后一条完整记录，
// 进入降级（spill_state=degraded），之后按只用内存处理（丢最旧记丢弃区间）；
// 60 秒重试点过后恢复落盘。
func TestDiskWriteFailureDegradesThenRecovers(t *testing.T) {
	dir := t.TempDir()
	cfg, fc := testCfg(dir, func(c *Config) { c.BufferBytes = 256; c.SpillBytes = 8 << 20 })
	l := mustOpen(t, cfg)
	boom := errors.New("injected disk failure")
	fail := func() error { return boom }
	l.failSeg.Store(&fail)

	for i := 0; i < 10; i++ {
		feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	}
	if info := l.Info(); info.SpillState != relayext.SpillDegraded {
		t.Fatalf("写失败后应进入降级: %q", info.SpillState)
	}
	if info := l.Info(); info.SpillBytes != 0 {
		t.Errorf("降级期间不应有事件落盘: %d", info.SpillBytes)
	}
	if drops := dropsOf(t, l); len(drops) == 0 {
		t.Error("降级期间内存超限应丢最旧并记丢弃区间")
	}

	// 重试点之前仍按内存处理。
	l.failSeg.Store(nil)
	fc.Advance(DefaultSpillRetry - time.Second)
	feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	if info := l.Info(); info.SpillBytes != 0 {
		t.Errorf("重试点之前不应恢复落盘: %d", info.SpillBytes)
	}

	// 重试点过后恢复：落盘成功，状态回到 ok。
	fc.Advance(2 * time.Second)
	feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	waitFor(t, func() bool { return l.Info().SpillBytes > 0 }, "重试点过后应恢复落盘")
	if info := l.Info(); info.SpillState != relayext.SpillOK {
		t.Errorf("恢复后 spill_state = %q", info.SpillState)
	}
}

// TestSpillCapDeletesOldestSegment 磁盘占用超过上限：删除最旧的段（活动段先轮换
// 再删），按类别精确记丢弃区间；事件序号只能向前删，保留的事件仍连续。
func TestSpillCapDeletesOldestSegment(t *testing.T) {
	dir := t.TempDir()
	cfg, _ := testCfg(dir, func(c *Config) {
		c.BufferBytes = 128
		c.SpillBytes = 2 << 10 // 2 KiB 落盘上限
		c.SegmentMax = 256
	})
	l := mustOpen(t, cfg)
	for i := 0; i < 60; i++ {
		feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	}
	l.mu.Lock()
	spill, runs := l.spillBytes, len(l.runs)
	l.mu.Unlock()
	if spill > cfg.SpillBytes+512 {
		t.Errorf("磁盘占用应回到上限附近: %d > %d", spill, cfg.SpillBytes)
	}
	if runs < 2 {
		t.Fatalf("应仍有多个存储块, runs=%d", runs)
	}

	// 被删掉的最老序号应有按类精确的丢弃区间；保留的事件仍连续。
	// （区间里有一条 relay_started，系统事件无类别、丢弃不计数。）
	drops := dropsOf(t, l)
	if len(drops) == 0 {
		t.Fatal("删段应记丢弃区间")
	}
	first := drops[0]
	if first.From != 1 {
		t.Errorf("最老的丢弃应从 seq=1 起: %+v", first)
	}
	if first.Partial {
		t.Error("删段记账条数精确，partial 应为 false")
	}
	if first.Counts.Conn != first.To-first.From {
		t.Errorf("丢弃计数 = %d, want %d", first.Counts.Conn, first.To-first.From)
	}
	evs := collectAll(t, l)
	if len(evs) == 0 || evs[0].Seq != first.To+1 {
		t.Errorf("保留事件应从丢弃区间之后开始: first=%d, want %d", evs[0].Seq, first.To+1)
	}
	for i := 1; i < len(evs); i++ {
		if evs[i].Seq != evs[i-1].Seq+1 {
			t.Fatalf("保留事件应连续: %d -> %d", evs[i-1].Seq, evs[i].Seq)
		}
	}
	// 段文件与读者视图一致：被删的段不再存在。
	l.mu.Lock()
	var segFirsts []uint64
	for _, r := range l.runs {
		if r.kind == runSeg {
			segFirsts = append(segFirsts, r.seg.first)
		}
	}
	l.mu.Unlock()
	for _, first := range segFirsts {
		if _, err := os.Stat(filepath.Join(dir, extDirName, segName(first))); err != nil {
			t.Errorf("保留的段文件应存在: %v", err)
		}
	}
}
