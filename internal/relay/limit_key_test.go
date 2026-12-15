package relay

import (
	"strings"
	"testing"

	"github.com/remote-assist/tool/internal/relay/blocklist"
)

// limitKey 决定按来源计费的限制怎么分桶。默认（不聚合）必须与改动前完全一致：
// 键就是原样的 host。开启聚合后，同一 /64 内的不同地址必须落进同一桶。

func TestLimitKeyDefaultIsRawHost(t *testing.T) {
	s := &Server{}
	for _, host := range []string{"203.0.113.9", "2001:db8:1:2:aaaa::1", "2001:db8:1:2:bbbb::2"} {
		if got := s.limitKey(host); got != host {
			t.Errorf("默认应原样返回，limitKey(%q)=%q", host, got)
		}
	}
	// nil config 也必须安全（Server 零值可用）。
	s2 := &Server{config: nil}
	if got := s2.limitKey("203.0.113.9"); got != "203.0.113.9" {
		t.Errorf("nil config 下 limitKey=%q", got)
	}
}

func TestLimitKeyAggregatesIPv6To64(t *testing.T) {
	s := &Server{config: &Config{AggregateIPv6Limits: true}}

	a := s.limitKey("2001:db8:1:2:aaaa::1")
	b := s.limitKey("2001:db8:1:2:ffff::9")
	if a != b {
		t.Fatalf("同一 /64 的两个地址应落同一桶: %q vs %q", a, b)
	}
	if a != "2001:db8:1:2::/64" {
		t.Errorf("聚合键应为前缀形式，实际 %q", a)
	}
	// 不同 /64 必须分开。
	if c := s.limitKey("2001:db8:1:3::1"); c == a {
		t.Errorf("不同 /64 不应合并: %q", c)
	}
}

func TestLimitKeyKeepsIPv4(t *testing.T) {
	s := &Server{config: &Config{AggregateIPv6Limits: true}}
	for _, host := range []string{"203.0.113.9", "198.51.100.7"} {
		if got := s.limitKey(host); got != host {
			t.Errorf("IPv4 不应聚合，limitKey(%q)=%q", host, got)
		}
	}
}

// 特殊前缀（Teredo / NAT64 / 链路本地）在 blocklist 里是按单地址跟踪的，
// 限流键也必须保持单地址，不能把整段并成一个桶。
func TestLimitKeyKeepsSpecialPrefixes(t *testing.T) {
	s := &Server{config: &Config{AggregateIPv6Limits: true}}
	cases := []string{
		"2001:0:4136:e378:8000:63bf:3fff:fdd2", // Teredo（2001:0::/32）
		"64:ff9b::192.0.2.4",                   // NAT64（64:ff9b::/96）
		"fe80::1",                              // 链路本地（fe80::/10）
	}
	for _, host := range cases {
		// 期望值取 blocklist 的规范形式（大小写与 IPv4 内嵌写法会被归一），
		// 关键是不带 /64 前缀。
		want, err := blocklist.KeyOf(host)
		if err != nil {
			t.Fatalf("测试用例本身无法解析 %q: %v", host, err)
		}
		if strings.Contains(want, "/") {
			t.Fatalf("测试用例 %q 应属单地址前缀，但 KeyOf 给出了 %q", host, want)
		}
		if got := s.limitKey(host); got != want {
			t.Errorf("特殊前缀应按单地址跟踪，limitKey(%q)=%q，期望 %q", host, got, want)
		}
	}
}

// 解析不了的值回退原值：既不能放行（返回空串会让所有解析失败的来源共用一个桶，
// 等于把无关键合并），也不能拒绝。
func TestLimitKeyFallsBackOnParseError(t *testing.T) {
	s := &Server{config: &Config{AggregateIPv6Limits: true}}
	for _, host := range []string{"", "not-an-ip", "host.example.com", "[2001:db8:1:2::1]"} {
		if got := s.limitKey(host); got != host {
			t.Errorf("解析失败应回退原值，limitKey(%q)=%q", host, got)
		}
	}
}

// IPv4-mapped IPv6（::ffff:192.0.2.1）与原生 IPv4 落同一桶；带 zone 的链路本地地址剥 zone 后仍按单地址。
func TestLimitKeyIPv4MappedAndZone(t *testing.T) {
	s := &Server{config: &Config{AggregateIPv6Limits: true}}
	if got := s.limitKey("::ffff:192.0.2.1"); got != "192.0.2.1" {
		t.Errorf("IPv4-mapped IPv6 应归一为 IPv4，实际 %q", got)
	}
	if got := s.limitKey("fe80::1%eth0"); got != "fe80::1" {
		t.Errorf("带 zone 的链路本地 IPv6 应按单地址 fe80::1 跟踪，实际 %q", got)
	}
}

// 连接槽的获取与释放必须用同一个键，否则计数会泄漏（按地址占、按前缀还）。
func TestConnSlotAccountingUsesSameKey(t *testing.T) {
	s := &Server{
		config:    &Config{AggregateIPv6Limits: true},
		limits:    DefaultLimits(),
		connPerIP: make(map[string]int),
	}
	s.limits.MaxConnectionsPerIP = 1

	if ok, _ := s.acquireConnSlotWithReason("2001:db8:1:2:aaaa::1"); !ok {
		t.Fatal("第一个连接应被接受")
	}
	// 同一 /64 的另一个地址必须被拦住。
	if ok, reason := s.acquireConnSlotWithReason("2001:db8:1:2:ffff::2"); ok {
		t.Fatal("同一 /64 的第二个连接应被拒绝")
	} else if reason != "rate_limited_ip" {
		t.Errorf("拒绝原因应为 rate_limited_ip，实际 %q", reason)
	}
	// 释放时用同一地址也要正确扣减（不能留残余）。
	s.releaseConnSlot("2001:db8:1:2:aaaa::1")
	if n := s.connPerIP["2001:db8:1:2::/64"]; n != 0 {
		t.Fatalf("释放后计数应为 0，实际 %d", n)
	}
	if s.connTotal != 0 {
		t.Fatalf("释放后 connTotal 应为 0，实际 %d", s.connTotal)
	}
	// 换个地址再过一次应当又能通过（说明桶确实清空了）。
	if ok, _ := s.acquireConnSlotWithReason("2001:db8:1:2:cccc::3"); !ok {
		t.Fatal("释放后应能重新占用")
	}
}
