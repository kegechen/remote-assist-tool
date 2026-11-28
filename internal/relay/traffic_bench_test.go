package relay

import "testing"

// BenchmarkTrafficCountAdd 转发一帧时计数本身的开销：会话计数器上一次原子加。
func BenchmarkTrafficCountAdd(b *testing.B) {
	b.Run("counters=nil", func(b *testing.B) {
		var ctr *trafficCounters // 没开启计数：只有一次 nil 判断
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			ctr.addTCP(i&1 == 0, 1024)
		}
	})
	b.Run("counters=set", func(b *testing.B) {
		ctr := &trafficCounters{}
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			ctr.addTCP(i&1 == 0, 1024)
		}
	})
}

// BenchmarkTrafficCountAddParallel 多条连接同时转发：没有全局计数器，各会话的计数器互不争用。
func BenchmarkTrafficCountAddParallel(b *testing.B) {
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		ctr := &trafficCounters{} // 每条连接所属的会话各有一组
		i := 0
		for pb.Next() {
			ctr.addTCP(i&1 == 0, 1024)
			i++
		}
	})
}

// BenchmarkFindPeerLookup 查对端时顺带取计数器与方向，不应比只查对端更慢。
func BenchmarkFindPeerLookup(b *testing.B) {
	sm := NewSessionManager()
	sm.EnableTrafficCounters()
	share := &ClientConn{ID: "s"}
	help := &ClientConn{ID: "h"}
	if _, err := sm.CreateSession("BENCHCODE1", share, ttl, "", "", 100, 1000); err != nil {
		b.Fatal(err)
	}
	if _, err := sm.JoinSession("BENCHCODE1", help); err != nil {
		b.Fatal(err)
	}
	b.Run("FindPeer", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = sm.FindPeer("s")
		}
	})
	b.Run("findPeerTraffic", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_, _, _ = sm.findPeerTraffic("s")
		}
	})
}
