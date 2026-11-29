package extapi

import (
	"testing"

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
