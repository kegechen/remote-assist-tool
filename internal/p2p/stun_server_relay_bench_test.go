package p2p

import (
	"net"
	"sync/atomic"
	"testing"
)

// UDP 中转转发路径的基准：一个已登记两端的会话，从一端收包转给另一端（真实 UDP 写出到本机
// 回环）。resolver=none 是没有注入计数（relay 没开启计数时就是这样），resolver=sink 是
// 每包转发之后多调一次计数入口。

// enableBenchSink 注入一个只做原子加的计数入口。
func enableBenchSink(b *testing.B, s *STUNServer) {
	b.Helper()
	var total atomic.Int64
	s.SetRelayTrafficResolver(func(string, *net.UDPAddr, int8) (func(int), int8) {
		return func(n int) { total.Add(int64(n)) }, 1
	})
}

func benchListenUDP(b *testing.B) *net.UDPConn {
	b.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { conn.Close() })
	return conn
}

func benchRelayForward(b *testing.B, withSink bool) {
	limits := DefaultLimits()
	// 放开字节额度：基准量的是转发路径，不是限流丢弃。
	limits.RelayBytesPerSession = 1 << 40
	limits.RelayBytesBurstSession = 1 << 40
	limits.RelayBytesGlobal = 1 << 40
	limits.RelayBytesBurstGlobal = 1 << 40
	s, err := NewSTUNServerWithValidatorAndLimits("127.0.0.1:0", func(string, net.IP) bool { return true }, limits)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(s.Close)
	if withSink {
		enableBenchSink(b, s)
	}
	a, peer := benchListenUDP(b), benchListenUDP(b)
	aAddr, peerAddr := a.LocalAddr().(*net.UDPAddr), peer.LocalAddr().(*net.UDPAddr)
	pkt := buildRelayDatagramForID("bench-relay", 512)
	s.handleRelayPacket(pkt, aAddr)
	s.handleRelayPacket(pkt, peerAddr)
	b.SetBytes(512)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.handleRelayPacket(pkt, aAddr)
	}
}

// BenchmarkUDPRelayForward 一个中转包的转发开销。
func BenchmarkUDPRelayForward(b *testing.B) {
	b.Run("resolver=none", func(b *testing.B) { benchRelayForward(b, false) })
	b.Run("resolver=sink", func(b *testing.B) { benchRelayForward(b, true) })
}
