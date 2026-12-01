package extapi

import (
	"context"
	"testing"
	"time"

	"github.com/remote-assist/tool/pkg/relayext"
)

// TestDiskCapDeletionForgetsReaderOffset 落盘超限删段时必须清理读者偏移缓存；
// offsetCache 以 *segRun 为 key，与 applyAck 的删段路径保持一致。
func TestDiskCapDeletionForgetsReaderOffset(t *testing.T) {
	cfg, _ := testCfg(t.TempDir(), func(c *Config) {
		c.BufferBytes = 128
		c.SpillBytes = 256
		c.SegmentMax = 64
		c.KeepDropIntervals = 64
	})
	l := mustOpen(t, cfg)
	for i := 0; i < 40; i++ {
		feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	}

	// 给一个将被超限清理的段直接注入偏移缓存，确保覆盖的是缓存本身而非读取时机。
	l.mu.Lock()
	var victim *segRun
	for _, r := range l.runs {
		if r.kind == runSeg {
			victim = r.seg
			break
		}
	}
	l.mu.Unlock()
	if victim == nil {
		t.Fatal("应已有磁盘段")
	}
	l.rememberOffset(victim, victim.last, int64(64))

	// 继续写入，触发磁盘容量上限删段。
	for i := 0; i < 80; i++ {
		feed(t, l, relayext.EventConn, connEvent("192.0.2.10"))
	}

	l.cacheMu.Lock()
	_, cached := l.offsetCache[offsetKey{victim}]
	l.cacheMu.Unlock()
	if cached {
		t.Fatal("超限删段后仍缓存已删除段的读者偏移")
	}
}

// TestLongPollWaitChReusesBroadcastChannel 长轮询超时或取消后不应累积未释放的唤醒通道：
// 无新事件期间 waitCh 复用同一个广播通道；新事件或关停调用 wakeReaders 后关闭旧通道并换新。
func TestLongPollWaitChReusesBroadcastChannel(t *testing.T) {
	cfg, _ := testCfg("", nil)
	l := mustOpen(t, cfg)
	head := l.Info().Head
	logID := l.LogID()

	l.mu.Lock()
	ch1 := l.waitCh()
	l.mu.Unlock()

	for i := 0; i < 16; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := l.EventsContext(ctx, logID, head, 10, 5*time.Second); err != nil {
			t.Fatalf("EventsContext: %v", err)
		}
	}

	l.mu.Lock()
	ch2 := l.waitCh()
	l.mu.Unlock()
	if ch1 != ch2 {
		t.Fatal("无新事件期间多次长轮询应复用同一广播通道，不应逐次新建并累积")
	}

	feed(t, l, relayext.EventConn, connEvent("192.0.2.11"))
	select {
	case <-ch1:
	default:
		t.Fatal("新事件写入后旧广播通道应已关闭")
	}
	l.mu.Lock()
	ch3 := l.waitCh()
	l.mu.Unlock()
	if ch3 == ch1 {
		t.Fatal("wakeReaders 之后应换用新的广播通道")
	}
}

// TestNonceCachePruneClearsPoppedEntries 过期清理后，队列被弹出的底层槽位应清零，
// 不保留已过期 nonce 的字符串引用。
func TestNonceCachePruneClearsPoppedEntries(t *testing.T) {
	c := newNonceCache(time.Second, 16)
	t0 := time.UnixMilli(1732770000000)
	if err := c.add("expired-nonce-1", t0); err != nil {
		t.Fatal(err)
	}
	if err := c.add("expired-nonce-2", t0); err != nil {
		t.Fatal(err)
	}
	backing := c.order[:cap(c.order)]

	if err := c.add("fresh-nonce", t0.Add(2*time.Second)); err != nil {
		t.Fatal(err)
	}
	if backing[0].nonce != "" && backing[0].nonce != "fresh-nonce" {
		t.Fatalf("已过期槽位仍保留旧 nonce 引用: %q", backing[0].nonce)
	}
	if backing[1].nonce != "" {
		t.Fatalf("已过期槽位仍保留旧 nonce 引用: %q", backing[1].nonce)
	}
}
