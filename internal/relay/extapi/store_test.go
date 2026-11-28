package extapi

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/remote-assist/tool/pkg/relayext"
)

// ---- 测试基础设施 ----

// fakeClock 可手动推进的假时钟：测试不真等任何时长。
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock { return &fakeClock{now: time.UnixMilli(1732770000000)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// testCfg 构造测试配置（假时钟），mut 为 nil 时不额外修改。
func testCfg(dir string, mutate func(*Config)) (Config, *fakeClock) {
	fc := newFakeClock()
	cfg := Config{
		StateDir:    dir,
		BufferBytes: 1 << 20,
		SpillBytes:  0,
		Version:     "v9.9.9-test",
		BootID:      "0123456789abcdef0123456789abcdef",
		StartedAtMs: 1732770000000,
		Clock:       fc.Now,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	return cfg, fc
}

// mustOpen 打开事件日志并在测试结束时收尾。
func mustOpen(t *testing.T, cfg Config) *EventLog {
	t.Helper()
	l, err := Open(context.Background(), cfg)
	if err != nil {
		t.Fatalf("open event log: %v", err)
	}
	t.Cleanup(l.Close)
	return l
}

// feed 投递一条测试事件并等写入者处理完。
func feed(t *testing.T, l *EventLog, typ string, data any) uint64 {
	t.Helper()
	l.mu.Lock()
	before := l.head
	l.mu.Unlock()
	l.ch <- intakeMsg{typ: typ, data: data}
	seq := before + 1
	waitFor(t, func() bool {
		l.mu.Lock()
		defer l.mu.Unlock()
		return l.head >= seq
	}, "写入者应处理投递的事件")
	return seq
}

func waitFor(t *testing.T, fn func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal(msg)
}

// connEvent 构造一条连接事件数据。
func connEvent(ip string) relayext.ConnEventData {
	return relayext.ConnEventData{IP: ip, Outcome: relayext.ConnOutcomeScanned}
}

// collectAll 按序读出仍保留的全部事件（内存块直读，磁盘段经读者句柄）。
func collectAll(t *testing.T, l *EventLog) []relayext.Event {
	t.Helper()
	l.mu.Lock()
	runs := make([]run, len(l.runs))
	copy(runs, l.runs)
	l.mu.Unlock()
	var out []relayext.Event
	for _, r := range runs {
		switch r.kind {
		case runMem:
			for _, e := range r.entries {
				var ev relayext.Event
				if err := json.Unmarshal(e.line, &ev); err != nil {
					t.Fatalf("decode memory entry: %v", err)
				}
				out = append(out, ev)
			}
		case runSeg:
			f, size, err := r.seg.acquire()
			if err != nil {
				t.Fatalf("acquire segment: %v", err)
			}
			data := make([]byte, size)
			if _, err := io.ReadFull(f, data); err != nil {
				r.seg.release(f)
				t.Fatalf("read segment: %v", err)
			}
			r.seg.release(f)
			for _, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
				var ev relayext.Event
				if err := json.Unmarshal([]byte(line), &ev); err != nil {
					t.Fatalf("decode segment line: %v", err)
				}
				out = append(out, ev)
			}
		}
	}
	return out
}

// dropsOf 取当前丢弃区间副本。
func dropsOf(t *testing.T, l *EventLog) []dropInterval {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]dropInterval(nil), l.drops...)
}

// ---- 第 1 步：存储核心 ----

// TestIssueEventsAssignSequentialSeqs 常规投递拿到连续序号，信封字段完整；
// 打开时先发 relay_started。
func TestIssueEventsAssignSequentialSeqs(t *testing.T) {
	cfg, _ := testCfg("", nil)
	l := mustOpen(t, cfg)
	evs := collectAll(t, l)
	if len(evs) != 1 || evs[0].Type != relayext.EventRelayStarted || evs[0].Seq != 1 {
		t.Fatalf("首条事件应是 seq=1 的 relay_started: %+v", evs)
	}
	for i := 0; i < 5; i++ {
		feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	}
	evs = collectAll(t, l)
	if len(evs) != 6 {
		t.Fatalf("want 6 events, got %d", len(evs))
	}
	for i, ev := range evs[1:] {
		if ev.Seq != uint64(i+2) {
			t.Errorf("event %d: seq = %d, want %d", i, ev.Seq, i+2)
		}
		if ev.Boot != "0123456789abcdef0123456789abcdef" {
			t.Errorf("event %d: boot = %q", i, ev.Boot)
		}
		if ev.Type != relayext.EventConn {
			t.Errorf("event %d: type = %q", i, ev.Type)
		}
		if ev.TsMs != 1732770000000 {
			t.Errorf("event %d: ts_ms = %d, want 假时钟时刻", i, ev.TsMs)
		}
		var d relayext.ConnEventData
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatalf("decode data: %v", err)
		}
		if d.IP != "192.0.2.10" || d.Outcome != relayext.ConnOutcomeScanned {
			t.Errorf("event %d: data = %+v", i, d)
		}
	}
	l.mu.Lock()
	first, head := l.firstRetained(), l.head
	l.mu.Unlock()
	if first != 1 || head != 6 {
		t.Errorf("first/head = %d/%d, want 1/6", first, head)
	}
}

// TestBufferOverflowWithoutSpillDropsOldest 不落盘时内存超限丢最旧并记丢弃区间：
// 保留事件仍连续，丢弃的序号恰被区间覆盖，条数与类别精确、partial=false。
func TestBufferOverflowWithoutSpillDropsOldest(t *testing.T) {
	cfg, _ := testCfg("", func(c *Config) { c.BufferBytes = 256 })
	l := mustOpen(t, cfg)
	for i := 0; i < 30; i++ {
		feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	}
	evs := collectAll(t, l)
	if len(evs) == 0 {
		t.Fatal("应保留最近的事件")
	}
	for i := 1; i < len(evs); i++ {
		if evs[i].Seq != evs[i-1].Seq+1 {
			t.Fatalf("保留事件应连续: %d -> %d", evs[i-1].Seq, evs[i].Seq)
		}
	}
	drops := dropsOf(t, l)
	if len(drops) == 0 {
		t.Fatal("应记录丢弃区间")
	}
	if drops[0].From != 1 || drops[0].To != evs[0].Seq-1 {
		t.Errorf("丢弃区间 = [%d,%d], want [1,%d]", drops[0].From, drops[0].To, evs[0].Seq-1)
	}
	want := drops[0].To - drops[0].From + 1 - 1 // relay_started 是系统事件，丢弃不计数
	got := drops[0].Counts.Conn + drops[0].Counts.Session + drops[0].Counts.Traffic
	if got != want {
		t.Errorf("丢弃计数 = %d, want %d", got, want)
	}
	if drops[0].Counts.Conn != want {
		t.Errorf("丢弃应全计在 conn 类: %+v", drops[0].Counts)
	}
	if drops[0].Partial {
		t.Error("内存溢出的丢弃条数精确，partial 应为 false")
	}
	if drops[0].FromTsMs == 0 || drops[0].ToTsMs == 0 {
		t.Errorf("丢弃区间应带产生时刻: %+v", drops[0])
	}
}

// TestBufferOverflowSpillsToSegment 落盘开启时超限把最旧一批移进段文件：
// 保留事件全量连续（1..head），内存占用回到上限内，段文件按首序号命名。
func TestBufferOverflowSpillsToSegment(t *testing.T) {
	dir := t.TempDir()
	cfg, _ := testCfg(dir, func(c *Config) { c.BufferBytes = 256; c.SpillBytes = 8 << 20 })
	l := mustOpen(t, cfg)
	for i := 0; i < 30; i++ {
		feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	}
	evs := collectAll(t, l)
	if len(evs) != 31 {
		t.Fatalf("落盘后事件应全量保留（含 relay_started）, got %d", len(evs))
	}
	for i := 0; i < 30; i++ {
		if evs[i].Seq != uint64(i+1) {
			t.Fatalf("保留事件应连续: events[%d].Seq = %d", i, evs[i].Seq)
		}
	}
	if drops := dropsOf(t, l); len(drops) != 0 {
		t.Errorf("落盘开启时不应有丢弃: %+v", drops)
	}
	l.mu.Lock()
	mem, spill := l.memBytes, l.spillBytes
	l.mu.Unlock()
	if mem > 256+512 {
		t.Errorf("内存占用应回到上限附近: %d", mem)
	}
	if spill <= 0 {
		t.Error("应有事件移进磁盘段")
	}
	entries, err := os.ReadDir(filepath.Join(dir, "ext-events"))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, de := range entries {
		name := de.Name()
		if strings.HasPrefix(name, "seg-") && strings.HasSuffix(name, ".jsonl") {
			found = true
			if name != "seg-00000000000000000001.jsonl" {
				t.Errorf("段文件名应含 20 位首序号: %s", name)
			}
		}
	}
	if !found {
		t.Fatal("应存在段文件")
	}
}

// TestSegmentRotationBySizeLimit 单段到上限轮换：产生多个段文件、每段不超过上限加一行。
func TestSegmentRotationBySizeLimit(t *testing.T) {
	dir := t.TempDir()
	cfg, _ := testCfg(dir, func(c *Config) {
		c.BufferBytes = 128
		c.SpillBytes = 8 << 20
		c.SegmentMax = 256
	})
	l := mustOpen(t, cfg)
	for i := 0; i < 40; i++ {
		feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	}
	evs := collectAll(t, l)
	if len(evs) != 41 || evs[40].Seq != 41 {
		t.Fatalf("轮换后事件应全量连续（含 relay_started）, got %d", len(evs))
	}
	matches, err := filepath.Glob(filepath.Join(dir, "ext-events", "seg-*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) < 2 {
		t.Fatalf("应轮换出多个段文件, got %d", len(matches))
	}
	for _, p := range matches {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if st.Size() > 256+512 {
			t.Errorf("段 %s 超过轮换上限: %d", p, st.Size())
		}
	}
}

// TestSegmentRefcountDeletion 段的删除推迟到最后一个读者释放为止
// （Windows 上不依赖 FILE_SHARE_DELETE）。
func TestSegmentRefcountDeletion(t *testing.T) {
	dir := t.TempDir()
	sf, err := openSegment(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	line, err := buildLine(1, 1732770000000, "boot", relayext.EventConn, connEvent("192.0.2.10"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sf.append(entry{seq: 1, ts: 1732770000000, cls: classConn, line: line}); err != nil {
		t.Fatal(err)
	}
	path := sf.run.path
	f, _, err := sf.run.acquire()
	if err != nil {
		t.Fatal(err)
	}
	_ = sf.close() // 关掉活动段的写句柄（Windows 上打开的句柄会挡住删除）
	sf.run.markDelete()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("读者持有期间段文件不应被删除: %v", err)
	}
	sf.run.release(f)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("最后一个读者释放后段文件应被删除: %v", err)
	}
}

// TestEventsDirPermissionsUnix 事件目录 0700（Windows 继承数据目录 DACL，跳过）。
func TestEventsDirPermissionsUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 上目录权限由数据目录的受保护 DACL 继承")
	}
	dir := t.TempDir()
	cfg, _ := testCfg(dir, func(c *Config) { c.SpillBytes = 8 << 20 })
	l := mustOpen(t, cfg)
	_ = l
	st, err := os.Stat(filepath.Join(dir, "ext-events"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o700 {
		t.Errorf("事件目录权限 = %o, want 700", st.Mode().Perm())
	}
}

// TestCloseStopsWriter Close 之后写入者退出。
func TestCloseStopsWriter(t *testing.T) {
	cfg, _ := testCfg("", nil)
	l, err := Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	l.Close()
	l.Close() // 幂等
	select {
	case <-l.doneCh:
	default:
		t.Fatal("Close 后写入者应退出")
	}
}
