//go:build windows

package relay

import "testing"

// TestProcRSSWindows 本平台能读到进程工作集：返回 ok 且数值在合理范围（几 MB 以上）。
func TestProcRSSWindows(t *testing.T) {
	rss, ok := procRSS()
	if !ok {
		t.Fatal("Windows 上应能读到工作集")
	}
	if rss < 1<<20 {
		t.Fatalf("rss = %d 字节，小得不像话", rss)
	}
	// 连读两次都成功且数值非零（不要求递增，只要求稳定可读）。
	if rss2, ok := procRSS(); !ok || rss2 == 0 {
		t.Fatalf("第二次读取失败：%d/%v", rss2, ok)
	}
}
