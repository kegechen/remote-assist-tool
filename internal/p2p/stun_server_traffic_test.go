package p2p

import (
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// newTrafficTestSTUN 建一个所有来源都准入的 STUNServer（relay 能力由测试直接调 handleRelayPacket 驱动）。
func newTrafficTestSTUN(t *testing.T) *STUNServer {
	t.Helper()
	s, err := NewSTUNServerWithValidator("127.0.0.1:0", func(string, net.IP) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

// readDatagram 在期限内读一个数据报，返回长度；读不到返回 -1。
func readDatagram(t *testing.T, c *net.UDPConn) int {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 2048)
	n, _, err := c.ReadFromUDP(buf)
	if err != nil {
		return -1
	}
	return n
}

// 中转流量按转发的载荷字节计入登记时判定的那一端；没有转发（对端未登记）的包不计。
// 角色判定每端只做一次，第二端的判定拿到第一端已判定的角色作参考。
func TestRelayTrafficSinkCountsForwardedBytesPerPeer(t *testing.T) {
	s := newTrafficTestSTUN(t)
	a := listenTestUDP(t)
	defer a.Close()
	b := listenTestUDP(t)
	defer b.Close()
	aAddr := a.LocalAddr().(*net.UDPAddr)
	bAddr := b.LocalAddr().(*net.UDPAddr)

	var up, down, resolves atomic.Int64
	var hints []int8
	s.SetRelayTrafficResolver(func(sessionID string, from *net.UDPAddr, otherRole int8) (func(int), int8) {
		resolves.Add(1)
		hints = append(hints, otherRole)
		if from.Port == aAddr.Port {
			return func(n int) { up.Add(int64(n)) }, 1
		}
		return func(n int) { down.Add(int64(n)) }, 2
	})

	s.handleRelayPacket(buildRelayDatagramForID("sess", 10), aAddr) // 对端未登记：不转发
	s.handleRelayPacket(buildRelayDatagramForID("sess", 20), bAddr) // 转发给 a
	s.handleRelayPacket(buildRelayDatagramForID("sess", 30), aAddr) // 转发给 b
	s.handleRelayPacket(buildRelayDatagramForID("sess", 5), aAddr)
	if up.Load() != 35 || down.Load() != 20 {
		t.Fatalf("up=%d down=%d，期望 35/20", up.Load(), down.Load())
	}
	if resolves.Load() != 2 {
		t.Fatalf("resolver 被调用 %d 次，期望每端一次", resolves.Load())
	}
	if hints[0] != 0 || hints[1] != 1 {
		t.Fatalf("另一端角色参考=%v，期望 [0 1]", hints)
	}
}

// 没有注入 resolver：行为与没有计数功能时一样，包照常转发。
func TestRelayWithoutTrafficResolverStillForwards(t *testing.T) {
	s := newTrafficTestSTUN(t)
	a := listenTestUDP(t)
	defer a.Close()
	b := listenTestUDP(t)
	defer b.Close()
	s.handleRelayPacket(buildRelayDatagramForID("x", 3), a.LocalAddr().(*net.UDPAddr))
	s.handleRelayPacket(buildRelayDatagramForID("x", 4), b.LocalAddr().(*net.UDPAddr))
	if s.relaySessionCount() != 1 {
		t.Fatal("没有建出 relay 会话")
	}
	if n := readDatagram(t, a); n != 4 {
		t.Fatalf("a 收到 %d 字节，期望 4", n)
	}
}

// resolver 返回 nil sink（该会话不计数）：包照常转发，且不再有任何计数动作。
func TestRelayTrafficNilSinkStillForwards(t *testing.T) {
	s := newTrafficTestSTUN(t)
	a := listenTestUDP(t)
	defer a.Close()
	b := listenTestUDP(t)
	defer b.Close()
	var resolves atomic.Int64
	s.SetRelayTrafficResolver(func(string, *net.UDPAddr, int8) (func(int), int8) {
		resolves.Add(1)
		return nil, 0
	})
	s.handleRelayPacket(buildRelayDatagramForID("nil-sink", 3), a.LocalAddr().(*net.UDPAddr))
	s.handleRelayPacket(buildRelayDatagramForID("nil-sink", 9), b.LocalAddr().(*net.UDPAddr))
	if n := readDatagram(t, a); n != 9 {
		t.Fatalf("a 收到 %d 字节，期望 9", n)
	}
	if resolves.Load() != 2 {
		t.Fatalf("resolver 被调用 %d 次，期望 2", resolves.Load())
	}
}

// 超过会话出口额度被丢弃的包没有转发，不计入。
func TestRelayTrafficNotCountedWhenRateLimited(t *testing.T) {
	limits := DefaultLimits()
	limits.RelayBytesPerSession = 1 // 每秒补 1 字节，测试期间可视为不补
	limits.RelayBytesBurstSession = 100
	s, err := NewSTUNServerWithValidatorAndLimits("127.0.0.1:0", func(string, net.IP) bool { return true }, limits)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	a := listenTestUDP(t)
	defer a.Close()
	b := listenTestUDP(t)
	defer b.Close()
	var sent atomic.Int64
	s.SetRelayTrafficResolver(func(string, *net.UDPAddr, int8) (func(int), int8) {
		return func(n int) { sent.Add(int64(n)) }, 1
	})
	aAddr, bAddr := a.LocalAddr().(*net.UDPAddr), b.LocalAddr().(*net.UDPAddr)
	s.handleRelayPacket(buildRelayDatagramForID("limited", 1), aAddr)   // 对端未登记
	s.handleRelayPacket(buildRelayDatagramForID("limited", 100), bAddr) // 用满突发额度，转发
	s.handleRelayPacket(buildRelayDatagramForID("limited", 100), bAddr) // 超额，丢弃
	s.handleRelayPacket(buildRelayDatagramForID("limited", 100), bAddr) // 超额，丢弃
	if got := sent.Load(); got != 100 {
		t.Fatalf("计入 %d 字节，期望只有转发出去的 100", got)
	}
}

// 已登记的一端换了端口（同 IP）：重新判定一次，之后的包记到新的入口上。
func TestRelayTrafficResolverRerunOnPortChange(t *testing.T) {
	s := newTrafficTestSTUN(t)
	a := listenTestUDP(t)
	defer a.Close()
	b := listenTestUDP(t)
	defer b.Close()
	a2 := listenTestUDP(t) // 与 a 同 IP、不同端口：模拟对称 NAT 换了映射
	defer a2.Close()
	aAddr, bAddr, a2Addr := a.LocalAddr().(*net.UDPAddr), b.LocalAddr().(*net.UDPAddr), a2.LocalAddr().(*net.UDPAddr)

	var generation atomic.Int64
	var gen1, gen2 atomic.Int64
	var hints []int8
	s.SetRelayTrafficResolver(func(_ string, from *net.UDPAddr, otherRole int8) (func(int), int8) {
		g := generation.Add(1)
		hints = append(hints, otherRole)
		if g <= 2 { // a、b 的首次登记
			return func(n int) { gen1.Add(int64(n)) }, int8(g)
		}
		return func(n int) { gen2.Add(int64(n)) }, 1
	})
	s.handleRelayPacket(buildRelayDatagramForID("rebind", 1), aAddr)
	s.handleRelayPacket(buildRelayDatagramForID("rebind", 1), bAddr) // 转发给 a（登记第一端）
	// 两端都登记后，从同 IP 的新端口发包：按「仅 IP 匹配」顶替第一个端点并重新判定。
	s.handleRelayPacket(buildRelayDatagramForID("rebind", 40), a2Addr)
	if got := generation.Load(); got != 3 {
		t.Fatalf("resolver 共被调用 %d 次，期望换端口时再调一次（共 3 次）", got)
	}
	if hints[2] != 2 {
		t.Fatalf("换端口时另一端角色参考=%d，期望 2", hints[2])
	}
	if gen2.Load() != 40 {
		t.Fatalf("换端口之后的字节应记到新入口，得到 %d", gen2.Load())
	}
	if gen1.Load() != 1 {
		t.Fatalf("旧入口只应有换端口之前 b 发出的 1 字节，得到 %d", gen1.Load())
	}
}

// 有 resolver 时，每个转发的包不比没有 resolver 时多出内存分配。
func TestRelayTrafficSinkAddsNoAllocations(t *testing.T) {
	allocs := func(withSink bool, sid string) float64 {
		s := newTrafficTestSTUN(t)
		a := listenTestUDP(t)
		defer a.Close()
		b := listenTestUDP(t)
		defer b.Close()
		if withSink {
			var total atomic.Int64
			s.SetRelayTrafficResolver(func(string, *net.UDPAddr, int8) (func(int), int8) {
				return func(n int) { total.Add(int64(n)) }, 1
			})
		}
		aAddr, bAddr := a.LocalAddr().(*net.UDPAddr), b.LocalAddr().(*net.UDPAddr)
		pkt := buildRelayDatagramForID(sid, 64)
		s.handleRelayPacket(pkt, aAddr)
		s.handleRelayPacket(pkt, bAddr)
		return testing.AllocsPerRun(200, func() { s.handleRelayPacket(pkt, aAddr) })
	}
	without := allocs(false, "alloc-off")
	with := allocs(true, "alloc-on")
	if with > without {
		t.Fatalf("有 resolver 时每包分配 %.0f 次，没有时 %.0f 次", with, without)
	}
}
