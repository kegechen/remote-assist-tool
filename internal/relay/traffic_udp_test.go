package relay

import (
	"context"
	"net"
	"testing"
	"time"
)

// UDP 中转的计数入口：登记时判定一端是 share 还是 help，之后每包只调用返回的闭包。

// udpFixture 是一个 share / help 都在线、数据面已激活的会话。
type udpFixture struct {
	sm      *SessionManager
	srv     *Server
	session *TunnelSession
	share   *ClientConn
	help    *ClientConn
}

func newUDPFixture(t *testing.T, enable bool, shareAddr, helpAddr string) *udpFixture {
	t.Helper()
	sm := NewSessionManager()
	if enable {
		sm.EnableTrafficCounters()
	}
	share := &ClientConn{ID: "udp-share", Conn: &addrConn{addr: shareAddr}}
	session, err := sm.CreateSession("UDPCODE001", share, ttl, "", hostOnly(shareAddr), 100, 1000)
	if err != nil {
		t.Fatal(err)
	}
	help := &ClientConn{ID: "udp-help", Conn: &addrConn{addr: helpAddr}}
	if _, err := sm.JoinSession("UDPCODE001", help); err != nil {
		t.Fatal(err)
	}
	if !sm.ActivateDataPlane(session.ID, share.ID, help.ID) {
		t.Fatal("ActivateDataPlane")
	}
	return &udpFixture{sm: sm, srv: &Server{sessions: sm}, session: session, share: share, help: help}
}

// advertise 记录两端的地址通告（公网 / 内网地址）。
func (f *udpFixture) advertise(sharePublic, sharePrivate, helpPublic, helpPrivate string) {
	f.sm.UpdatePeerAddr(f.share.ID, sharePublic, sharePrivate, "", "", 0, false)
	f.sm.UpdatePeerAddr(f.help.ID, helpPublic, helpPrivate, "", "", 0, false)
}

func udpAddr(ip string, port int) *net.UDPAddr {
	return &net.UDPAddr{IP: net.ParseIP(ip), Port: port}
}

// 来源地址精确匹配、仅 IP 匹配：各自判成对应的一端，计数记到正确的方向；
// 另一端的角色参考在能判定时不起作用。
func TestUDPRelaySinkRoleByAddress(t *testing.T) {
	f := newUDPFixture(t, true, "198.51.100.1:1000", "203.0.113.2:2000")
	f.advertise("198.51.100.1:40000", "192.168.1.5:50000", "203.0.113.2:41000", "10.0.0.7:51000")

	cases := []struct {
		name  string
		from  *net.UDPAddr
		other int8
		want  int8
	}{
		{"share 公网地址精确", udpAddr("198.51.100.1", 40000), roleHelp, roleShare},
		{"help 公网地址精确", udpAddr("203.0.113.2", 41000), roleShare, roleHelp},
		{"share 内网地址精确", udpAddr("192.168.1.5", 50000), roleUnknown, roleShare},
		{"help 内网地址精确", udpAddr("10.0.0.7", 51000), roleUnknown, roleHelp},
		{"share 连接来源地址精确", udpAddr("198.51.100.1", 1000), roleHelp, roleShare},
		{"share 换了端口只匹配 IP", udpAddr("198.51.100.1", 9999), roleShare, roleShare},
		{"help 换了端口只匹配 IP", udpAddr("203.0.113.2", 9999), roleHelp, roleHelp},
	}
	var wantUp, wantDown uint64
	for _, c := range cases {
		sink, role := f.srv.udpRelaySink(f.session.ID, c.from, c.other)
		if sink == nil || role != c.want {
			t.Fatalf("%s: sink=%v role=%d，期望角色 %d", c.name, sink != nil, role, c.want)
		}
		sink(10)
		if c.want == roleShare {
			wantUp += 10
		} else {
			wantDown += 10
		}
		if got := f.session.traffic.load(); got.UDPUp != wantUp || got.UDPDown != wantDown {
			t.Fatalf("%s: 计数=%+v，期望 up=%d down=%d", c.name, got, wantUp, wantDown)
		}
	}
	// TCP 方向的计数不受影响。
	if got := f.session.traffic.load(); got.TCPUp != 0 || got.TCPDown != 0 {
		t.Fatalf("UDP 计数不应落到 TCP 项: %+v", got)
	}
}

// 两端在同一出口 IP 后面：地址（IP+端口）精确匹配优先；只能匹配 IP 时取另一端相反的角色，
// 另一端也未知时记为 share。
func TestUDPRelaySinkSameEgressIP(t *testing.T) {
	f := newUDPFixture(t, true, "198.51.100.1:1000", "198.51.100.1:2000")
	f.advertise("198.51.100.1:40000", "", "198.51.100.1:41000", "")

	if _, role := f.srv.udpRelaySink(f.session.ID, udpAddr("198.51.100.1", 41000), roleHelp); role != roleHelp {
		t.Fatalf("精确匹配 help 公网地址: role=%d，应忽略错误的参考", role)
	}
	if _, role := f.srv.udpRelaySink(f.session.ID, udpAddr("198.51.100.1", 40000), roleShare); role != roleShare {
		t.Fatalf("精确匹配 share 公网地址: role=%d", role)
	}
	for _, c := range []struct {
		other int8
		want  int8
	}{
		{roleShare, roleHelp},
		{roleHelp, roleShare},
		{roleUnknown, roleShare},
	} {
		sink, role := f.srv.udpRelaySink(f.session.ID, udpAddr("198.51.100.1", 7777), c.other)
		if sink == nil || role != c.want {
			t.Fatalf("同出口 IP 参考=%d: sink=%v role=%d，期望 %d", c.other, sink != nil, role, c.want)
		}
	}
}

// 没有开启计数（会话没有计数器）、会话不存在 / 已关闭、来源为空：直接返回 nil sink，
// 让 STUN 服务器完全不走计数分支。
func TestUDPRelaySinkNilWhenNotCounting(t *testing.T) {
	off := newUDPFixture(t, false, "198.51.100.1:1000", "203.0.113.2:2000")
	if off.session.traffic != nil {
		t.Fatal("前置：关闭时不应有计数器")
	}
	if sink, role := off.srv.udpRelaySink(off.session.ID, udpAddr("198.51.100.1", 1000), roleUnknown); sink != nil || role != roleUnknown {
		t.Fatalf("没有计数器: sink=%v role=%d", sink != nil, role)
	}

	on := newUDPFixture(t, true, "198.51.100.1:1000", "203.0.113.2:2000")
	from := udpAddr("198.51.100.1", 1000)
	if sink, _ := on.srv.udpRelaySink("missing", from, roleUnknown); sink != nil {
		t.Fatal("会话不存在时返回了 sink")
	}
	if sink, _ := on.srv.udpRelaySink(on.session.ID, nil, roleUnknown); sink != nil {
		t.Fatal("来源为空时返回了 sink")
	}
	if sink, _ := on.srv.udpRelaySink(on.session.ID, from, roleUnknown); sink == nil {
		t.Fatal("前置：开启后应返回 sink")
	}
	on.sm.mu.Lock()
	on.session.closed = true
	on.sm.mu.Unlock()
	if sink, _ := on.srv.udpRelaySink(on.session.ID, from, roleUnknown); sink != nil {
		t.Fatal("会话已关闭时返回了 sink")
	}

	// 开启之前建的会话没有计数器，开启之后也不补：同样返回 nil。
	sm := NewSessionManager()
	early := &ClientConn{ID: "early-share", Conn: &addrConn{addr: "198.51.100.1:1000"}}
	earlySession, err := sm.CreateSession("EARLYUDP01", early, ttl, "", "198.51.100.1", 100, 1000)
	if err != nil {
		t.Fatal(err)
	}
	sm.EnableTrafficCounters()
	if sink, _ := (&Server{sessions: sm}).udpRelaySink(earlySession.ID, from, roleUnknown); sink != nil {
		t.Fatal("开启之前建的会话返回了 sink")
	}
}

// UDP 中转计数进入快照 relay_bytes，与 TCP 计数互不干扰。
func TestUDPRelayBytesInSnapshot(t *testing.T) {
	f := newUDPFixture(t, true, "198.51.100.1:1000", "203.0.113.2:2000")
	shareSink, _ := f.srv.udpRelaySink(f.session.ID, udpAddr("198.51.100.1", 1000), roleUnknown)
	helpSink, _ := f.srv.udpRelaySink(f.session.ID, udpAddr("203.0.113.2", 2000), roleShare)
	shareSink(10)
	shareSink(5)
	helpSink(4)
	f.session.traffic.addTCP(true, 100)

	want := RelayBytesView{Up: 115, Down: 4, TCPUp: 100, TCPDown: 0, UDPUp: 15, UDPDown: 4}
	if v := onlyView(t, f.srv.SessionsSnapshot()); v.RelayBytes != want {
		t.Fatalf("relay_bytes=%+v，期望 %+v", v.RelayBytes, want)
	}
}

// 经真实的 STUN 服务器端到端：开启计数时按转发的载荷字节、按方向计入会话；
// 对端未登记而没有转发的包不计；没开启计数时照常转发、没有计数器。
func TestUDPRelayCountedThroughSTUNServer(t *testing.T) {
	for _, enable := range []bool{true, false} {
		name := "关闭计数"
		if enable {
			name = "开启计数"
		}
		t.Run(name, func(t *testing.T) { runUDPRelayThroughSTUN(t, enable) })
	}
}

func runUDPRelayThroughSTUN(t *testing.T, enable bool) {
	srv, err := NewServer(&Config{ListenAddr: "127.0.0.1:0", STUNListenAddr: "127.0.0.1:0", CodeTTL: ttl, CodeLength: 10})
	if err != nil {
		t.Fatal(err)
	}
	if enable {
		srv.EnableTrafficCounters()
	}
	share := &ClientConn{ID: "e2e-share", Conn: &addrConn{addr: "127.0.0.1:50001"}}
	session, err := srv.sessions.CreateSession("UDPE2E0001", share, ttl, "", "127.0.0.1", 100, 1000)
	if err != nil {
		t.Fatal(err)
	}
	help := &ClientConn{ID: "e2e-help", Conn: &addrConn{addr: "127.0.0.1:50002"}}
	if _, err := srv.sessions.JoinSession("UDPE2E0001", help); err != nil {
		t.Fatal(err)
	}
	if !srv.sessions.ActivateDataPlane(session.ID, share.ID, help.ID) {
		t.Fatal("ActivateDataPlane")
	}
	a, err := net.ListenUDP("udp4", udpAddr("127.0.0.1", 0))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := net.ListenUDP("udp4", udpAddr("127.0.0.1", 0))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	// 两端都在 127.0.0.1：靠通告的公网地址（IP+端口）精确区分。
	srv.sessions.UpdatePeerAddr(share.ID, a.LocalAddr().String(), "", "", "", 0, false)
	srv.sessions.UpdatePeerAddr(help.ID, b.LocalAddr().String(), "", "", "", 0, false)

	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- srv.StartWithContextReady(ctx, func() { close(ready) }) }()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("relay 没有就绪")
	}
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("relay 没有停止")
		}
	}()
	stunAddr := srv.stunServer.LocalAddr().(*net.UDPAddr)

	datagram := func(n int) []byte {
		pkt := append([]byte{0xFF, byte(len(session.ID))}, session.ID...)
		return append(pkt, make([]byte, n)...)
	}
	read := func(c *net.UDPConn, want int) {
		t.Helper()
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		buf := make([]byte, 2048)
		n, _, err := c.ReadFromUDP(buf)
		if err != nil || n != want {
			t.Fatalf("读到 %d 字节 err=%v，期望 %d 字节的转发包", n, err, want)
		}
	}
	// a（share）先发：b 尚未登记，没有转发，不应计数。
	if _, err := a.WriteToUDP(datagram(20), stunAddr); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond) // 让 a 先完成登记
	// b（help）发 30 字节：转给 a。a 再发 50 字节：转给 b。
	if _, err := b.WriteToUDP(datagram(30), stunAddr); err != nil {
		t.Fatal(err)
	}
	read(a, 30)
	if _, err := a.WriteToUDP(datagram(50), stunAddr); err != nil {
		t.Fatal(err)
	}
	read(b, 50)

	ctr := trafficOf(t, srv.sessions, share.ID)
	if !enable {
		if ctr != nil {
			t.Fatal("没开启计数时不应有计数器")
		}
		return
	}
	want := trafficBytes{UDPUp: 50, UDPDown: 30}
	deadline := time.Now().Add(5 * time.Second)
	for ctr.load() != want {
		if time.Now().After(deadline) {
			t.Fatalf("UDP 计数=%+v，期望 %+v", ctr.load(), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if v := onlyView(t, srv.SessionsSnapshot()); v.RelayBytes.UDPUp != 50 || v.RelayBytes.UDPDown != 30 || v.RelayBytes.Up != 50 || v.RelayBytes.Down != 30 {
		t.Fatalf("快照 relay_bytes=%+v", v.RelayBytes)
	}
}
