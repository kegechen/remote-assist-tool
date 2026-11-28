package blocklist

import (
	"testing"
	"time"
)

// 列表查询（Query）的用例与规模计时。查询接口是扩展接口专用代码，不属于连接热路径。

func TestQueryFiltersAndPaging(t *testing.T) {
	clk := newFakeClock()
	l := openMem(t, clk)
	hit(l, "198.51.100.80", KindProtoDecode, 10)
	if _, err := l.Ban("198.51.100.81", time.Hour, false, "a", ""); err != nil {
		t.Fatal(err)
	}
	if err := l.Allow("198.51.100.82", 0, true, "a", ""); err != nil {
		t.Fatal(err)
	}
	hit(l, "198.51.100.83", KindJoinFailed, 1)
	l.ObserveConnect("198.51.100.84")
	count := func(f Filter) int { return len(l.Query(f).Entries) }
	if n := count(Filter{Status: "banned"}); n != 2 {
		t.Errorf("banned=%d", n)
	}
	if n := count(Filter{Status: "banned", Reason: "auto"}); n != 1 {
		t.Errorf("banned auto=%d", n)
	}
	if n := count(Filter{Status: "banned", Reason: "manual"}); n != 1 {
		t.Errorf("banned manual=%d", n)
	}
	if n := count(Filter{Status: "allowlisted"}); n != 1 {
		t.Errorf("allowlisted=%d", n)
	}
	if n := count(Filter{Status: "suspect"}); n != 1 {
		t.Errorf("suspect=%d", n)
	}
	// all 不含从无违规、无处置的普通连接条目；tracked 含全部
	if n := count(Filter{Status: "all"}); n != 4 {
		t.Errorf("all=%d", n)
	}
	if n := count(Filter{Status: "tracked"}); n != 5 {
		t.Errorf("tracked=%d", n)
	}
	// 服务端分页：Total 是过滤后的总数，Offset/Limit 只截取一页。
	p1 := l.Query(Filter{Status: "all", Limit: 2})
	p2 := l.Query(Filter{Status: "all", Offset: 2, Limit: 2})
	p3 := l.Query(Filter{Status: "all", Offset: 4, Limit: 2})
	if len(p1.Entries) != 2 || p1.Total != 4 || len(p2.Entries) != 2 || len(p3.Entries) != 0 || p3.Total != 4 {
		t.Errorf("分页不对: p1=%d/%d p2=%d p3=%d", len(p1.Entries), p1.Total, len(p2.Entries), len(p3.Entries))
	}
	seen := map[string]bool{}
	for _, e := range append(p1.Entries, p2.Entries...) {
		if seen[e.IP] {
			t.Errorf("分页重复返回 %s", e.IP)
		}
		seen[e.IP] = true
	}
	if l.Query(Filter{Status: "all", Limit: 100000}).Limit != MaxPageLimit {
		t.Errorf("limit 应被限制为 %d", MaxPageLimit)
	}
	// 列表只返回摘要：事件数而非事件明细。
	for _, e := range p1.Entries {
		if e.IP == "198.51.100.80" && (e.EventCount != 10 || e.Verdict == "") {
			t.Errorf("摘要字段不对: %+v", e)
		}
	}
}

// TestScaleQueryTiming 规模下列表接口单页必须远低于人眼可感知的延迟。阈值留了 10 倍以上余量，
// 避免慢机器上误报。
func TestScaleQueryTiming(t *testing.T) {
	if testing.Short() {
		t.Skip("规模测试")
	}
	l := newScaleList(t)
	defer l.Close()

	start := time.Now()
	p := l.Query(Filter{Status: "all", Limit: DefaultPageLimit})
	queryAll := time.Since(start)
	if p.Total != scaleTracked || len(p.Entries) != DefaultPageLimit {
		t.Fatalf("Query all total=%d entries=%d", p.Total, len(p.Entries))
	}
	start = time.Now()
	p = l.Query(Filter{Status: "banned", Limit: MaxPageLimit})
	queryBanned := time.Since(start)
	if p.Total != scaleBanned || len(p.Entries) != MaxPageLimit {
		t.Fatalf("Query banned total=%d entries=%d", p.Total, len(p.Entries))
	}
	t.Logf("规模 %d 跟踪 / %d 封禁：Query(all, 50) %s；Query(banned, 200) %s", scaleTracked, scaleBanned, queryAll, queryBanned)
	if queryAll > 200*time.Millisecond || queryBanned > 200*time.Millisecond {
		t.Fatalf("列表查询过慢: all=%s banned=%s", queryAll, queryBanned)
	}
}

func BenchmarkQueryAllPage(b *testing.B) {
	l := newScaleList(b)
	defer l.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		l.Query(Filter{Status: "all", Limit: DefaultPageLimit})
	}
}

func BenchmarkQueryBannedPage(b *testing.B) {
	l := newScaleList(b)
	defer l.Close()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		l.Query(Filter{Status: "banned", Limit: DefaultPageLimit})
	}
}
