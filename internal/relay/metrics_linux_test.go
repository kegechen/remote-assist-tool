//go:build linux

package relay

import "testing"

// TestProcRSSLinux 本平台能读到 /proc/self/statm 的常驻页数：返回 ok 且数值在合理范围。
func TestProcRSSLinux(t *testing.T) {
	rss, ok := procRSS()
	if !ok {
		t.Fatal("Linux 上应能读到常驻内存")
	}
	if rss < 1<<20 {
		t.Fatalf("rss = %d 字节，小得不像话", rss)
	}
}
