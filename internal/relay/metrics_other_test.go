//go:build !linux && !windows

package relay

import "testing"

// TestProcRSSUnavailable 平台没实现时明确返回 ok=false（RSS 字段在快照里省略）。
func TestProcRSSUnavailable(t *testing.T) {
	rss, ok := procRSS()
	if ok {
		t.Fatalf("该平台不应提供 rss，得到 %d", rss)
	}
	if rss != 0 {
		t.Fatalf("不可用时数值应为 0，得到 %d", rss)
	}
}
