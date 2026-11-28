package extapi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/remote-assist/tool/pkg/relayext"
)

// ---- 第 2 步：元数据 ----

// readMetaOnDisk 读事件目录里的 meta.json。
func readMetaOnDisk(t *testing.T, dir string) metaFile {
	t.Helper()
	m, err := readMeta(filepath.Join(dir, extDirName, "meta.json"))
	if err != nil {
		t.Fatalf("read meta: %v", err)
	}
	return m
}

// metaWritesOf 读写入者的元数据写次数（mutex 下，与写入者同步）。注意计数在文件落盘
// 之前递增；断言「写已发生」要用 waitMetaFile 等文件内容。
func metaWritesOf(l *EventLog) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.metaWrites
}

// waitMetaFile 轮询等待 meta.json 满足条件（写入者异步写文件）。
func waitMetaFile(t *testing.T, dir string, ok func(metaFile) bool, msg string) {
	t.Helper()
	path := filepath.Join(dir, extDirName, "meta.json")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if m, err := readMeta(path); err == nil && ok(m) {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal(msg)
}

// TestOpenWritesCleanFalseMeta 打开磁盘日志后立即持久化 clean=false 并 fsync：
// 它成功之前不发任何事件——否则再崩溃一次会被当成上次正常关停而重用序号。
func TestOpenWritesCleanFalseMeta(t *testing.T) {
	dir := t.TempDir()
	cfg, _ := testCfg(dir, func(c *Config) { c.SpillBytes = 8 << 20 })
	l := mustOpen(t, cfg)
	m := readMetaOnDisk(t, dir)
	if m.Format != metaFormat {
		t.Errorf("format = %d, want %d", m.Format, metaFormat)
	}
	if m.LogID != l.LogID() {
		t.Errorf("log_id = %q, want %q", m.LogID, l.LogID())
	}
	if m.Clean {
		t.Error("打开后元数据应是 clean=false")
	}
	if m.NextSeq != 1 || m.Acked != 0 || m.ReservedUntil != 4096 {
		t.Errorf("初始序号字段 = (next=%d acked=%d reserved=%d), want (1,0,4096)", m.NextSeq, m.Acked, m.ReservedUntil)
	}
	entries, err := os.ReadDir(filepath.Join(dir, extDirName))
	if err != nil {
		t.Fatal(err)
	}
	for _, de := range entries {
		if strings.HasSuffix(de.Name(), ".tmp") {
			t.Errorf("原子改名写不应残留临时文件: %s", de.Name())
		}
	}
}

// TestMetaWriteRateLimited 常规写限频：默认间隔内只写一次，时钟推进后允许再写。
func TestMetaWriteRateLimited(t *testing.T) {
	dir := t.TempDir()
	cfg, fc := testCfg(dir, func(c *Config) { c.SpillBytes = 8 << 20 })
	l := mustOpen(t, cfg)
	if base := metaWritesOf(l); base != 2 {
		t.Fatalf("打开应恰好立即写两次元数据（clean=false 与 relay_started 的预留块）, got %d", base)
	}
	for i := 0; i < 5; i++ {
		feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	}
	still := metaWritesOf(l)
	if still != 2 {
		t.Errorf("同一限频间隔内不应再写元数据: 2 -> %d", still)
	}
	fc.Advance(2 * DefaultMetaInterval)
	feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	waitMetaFile(t, dir, func(m metaFile) bool { return m.NextSeq >= 7 }, "时钟推进后应再写一次元数据（next_seq>=7）")
}

// TestMetaRoundTrip 原子改名写与读回一致；损坏与版本不认识按错误处理。
func TestMetaRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "meta.json")
	m := metaFile{
		Format:        metaFormat,
		LogID:         "9f2c4e6a8b0d1f3e5a7c9e1b3d5f7a9c",
		ReservedUntil: 4096,
		Acked:         3,
		Clean:         true,
		NextSeq:       7,
		LastTsMs:      1732770000500,
		Drops: []dropInterval{
			{From: 1, To: 2, Counts: relayext.DropCounts{Session: 1, Conn: 2}, FromTsMs: 10, ToTsMs: 20, Partial: true},
		},
		LateDrops: relayext.DroppedData{Counts: relayext.DropCounts{Traffic: 4}, FromTsMs: 30, ToTsMs: 40},
	}
	if err := writeMetaAtomic(path, &m, true); err != nil {
		t.Fatal(err)
	}
	got, err := readMeta(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, m) {
		t.Errorf("round trip mismatch:\n got %+v\nwant %+v", got, m)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Error("临时文件应已被改名掉")
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readMeta(path); err == nil {
		t.Error("损坏的元数据应报错")
	}
	m.Format = 99
	b, err := json.Marshal(&m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readMeta(path); err == nil {
		t.Error("版本不认识的元数据应报错")
	}
}

// TestDropIntervalsPersistToMeta 溢出丢弃的区间随限频写进元数据。
func TestDropIntervalsPersistToMeta(t *testing.T) {
	dir := t.TempDir()
	cfg, fc := testCfg(dir, func(c *Config) { c.BufferBytes = 256 })
	l := mustOpen(t, cfg)
	for i := 0; i < 30; i++ {
		feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	}
	fc.Advance(2 * DefaultMetaInterval)
	feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	l.mu.Lock()
	internal := append([]dropInterval(nil), l.drops...)
	l.mu.Unlock()
	if len(internal) == 0 {
		t.Fatal("内部应已记录丢弃区间")
	}
	waitMetaFile(t, dir, func(m metaFile) bool {
		return len(m.Drops) == len(internal) && m.Drops[len(m.Drops)-1].To == internal[len(internal)-1].To
	}, "丢弃区间应随限频写进元数据")
	m := readMetaOnDisk(t, dir)
	if !reflect.DeepEqual(m.Drops, internal) {
		t.Errorf("元数据丢弃区间 = %+v, want %+v", m.Drops, internal)
	}
}
