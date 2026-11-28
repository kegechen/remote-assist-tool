package relay

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/remote-assist/tool/internal/proto"
)

// 每会话中转流量计数的用例：计数器本身、开关、TCP 隧道与工具通道的计数点、快照里的 relay_bytes。

// trafficOf 返回连接所属会话的计数器（可能为 nil）。
func trafficOf(t *testing.T, sm *SessionManager, connID string) *trafficCounters {
	t.Helper()
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	session := sm.byConnID[connID]
	if session == nil {
		t.Fatalf("连接 %s 不在任何会话里", connID)
	}
	return session.traffic
}

// newTrafficServer 建一个 Server；enable 为 true 时在建会话之前打开计数。
func newTrafficServer(t *testing.T, enable bool) *Server {
	t.Helper()
	srv, err := NewServer(&Config{CodeTTL: ttl, CodeLength: 10})
	if err != nil {
		t.Fatal(err)
	}
	if enable {
		srv.EnableTrafficCounters()
	}
	return srv
}

// pairTraffic 在 srv 里建一对已配对的 share/help（经 handleMessage 走真实的 join 流程），
// 返回两端连接。不同的 code 与地址可在同一个 Server 里建多个互不相干的会话。
func pairTraffic(t *testing.T, srv *Server, code, shareAddr, helpAddr string) (share, help *ClientConn) {
	t.Helper()
	share = &ClientConn{ID: "share-" + code, Conn: &capturingConn{remoteAddr: shareAddr}, Type: connStateShare}
	if _, err := srv.sessions.CreateSession(code, share, ttl, "", hostOnly(shareAddr), 100, 1000); err != nil {
		t.Fatalf("CreateSession(%s): %v", code, err)
	}
	help = &ClientConn{ID: "help-" + code, Conn: &capturingConn{remoteAddr: helpAddr}}
	join, _ := proto.NewMessage(proto.MsgJoinRequest, &proto.JoinRequest{Code: code, Version: "1.0"})
	if srv.handleMessage(help, join) {
		t.Fatalf("join(%s) 不应关闭连接", code)
	}
	if help.Type != connStateHelp {
		t.Fatalf("join(%s) 后 help.Type=%q", code, help.Type)
	}
	return share, help
}

// tunnelFrame 构造载荷恰为 n 字节的 tunnel_data 帧（payload 是带引号的 JSON 字符串）。
func tunnelFrame(t *testing.T, n int) *proto.Message {
	t.Helper()
	msg, _ := proto.NewMessage(proto.MsgTunnelData, nil)
	msg.Payload = json.RawMessage(`"` + strings.Repeat("x", n-2) + `"`)
	if len(msg.Payload) != n {
		t.Fatalf("载荷长度 %d，期望 %d", len(msg.Payload), n)
	}
	return msg
}

func sendFrame(t *testing.T, srv *Server, from *ClientConn, msg *proto.Message) {
	t.Helper()
	if srv.handleMessage(from, msg) {
		t.Fatalf("%s 帧不应关闭连接", msg.Type)
	}
}

func TestTrafficCountersDirectionAndProtocol(t *testing.T) {
	var c trafficCounters
	c.addTCP(true, 100)
	c.addTCP(true, 50)
	c.addTCP(false, 30)
	c.addUDP(true, 7)
	c.addUDP(false, 3)
	// 非正数不计。
	c.addTCP(true, 0)
	c.addTCP(false, -5)
	c.addUDP(true, 0)
	c.addUDP(false, -1)

	got := c.load()
	want := trafficBytes{TCPUp: 150, TCPDown: 30, UDPUp: 7, UDPDown: 3}
	if got != want {
		t.Fatalf("load=%+v，期望 %+v", got, want)
	}
	if got.isZero() || got.udpTotal() != 10 {
		t.Fatalf("isZero=%v udpTotal=%d", got.isZero(), got.udpTotal())
	}
	wantView := RelayBytesView{Up: 157, Down: 33, TCPUp: 150, TCPDown: 30, UDPUp: 7, UDPDown: 3}
	if v := got.view(); v != wantView {
		t.Fatalf("view=%+v，期望 %+v", v, wantView)
	}
	if !(trafficBytes{}).isZero() {
		t.Fatal("零值应报告为空")
	}
}

func TestTrafficCountersNilSafe(t *testing.T) {
	var c *trafficCounters
	c.addTCP(true, 10)
	c.addTCP(false, 10)
	c.addUDP(true, 10)
	c.addUDP(false, 10)
	if got := c.load(); !got.isZero() {
		t.Fatalf("nil 计数器 load=%+v，期望零值", got)
	}
}

// 多个 goroutine 同时在两个方向、两种协议上累加，同时有读：总数精确，且 -race 干净。
func TestTrafficCountersConcurrent(t *testing.T) {
	const workers, perWorker = 8, 2000
	var c trafficCounters
	stop := make(chan struct{})
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			select {
			case <-stop:
				return
			default:
				_ = c.load()
			}
		}
	}()
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				c.addTCP(w%2 == 0, 3)
				c.addUDP(w%2 == 0, 5)
			}
		}(w)
	}
	wg.Wait()
	close(stop)
	<-readerDone
	half := uint64(workers / 2 * perWorker)
	want := trafficBytes{TCPUp: half * 3, TCPDown: half * 3, UDPUp: half * 5, UDPDown: half * 5}
	if got := c.load(); got != want {
		t.Fatalf("load=%+v，期望 %+v", got, want)
	}
}

// 开关默认关闭；开启后新建的会话才带计数器，开启之前建的会话保持没有。
func TestTrafficCountersOnlyAllocatedWhenEnabled(t *testing.T) {
	sm := NewSessionManager()
	early := &ClientConn{ID: "early-share", Conn: &addrConn{addr: "198.51.100.1:1"}}
	s1, err := sm.CreateSession("EARLY00001", early, ttl, "", "198.51.100.1", 100, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if s1.traffic != nil {
		t.Fatal("开关关闭时会话不应带计数器")
	}

	sm.EnableTrafficCounters()
	late := &ClientConn{ID: "late-share", Conn: &addrConn{addr: "198.51.100.2:1"}}
	s2, err := sm.CreateSession("LATE000001", late, ttl, "", "198.51.100.2", 100, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if s2.traffic == nil {
		t.Fatal("开关开启后新建的会话应带计数器")
	}
	if s1.traffic != nil {
		t.Fatal("开启之前建的会话不应被补上计数器")
	}
	// 经注册流程建的（createPendingSession）同样受开关控制。
	pending := &ClientConn{ID: "pending-share", Conn: &addrConn{addr: "198.51.100.3:1"}}
	s3, err := sm.createPendingSession("PEND000001", pending, ttl, "", "198.51.100.3", 100, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if s3.traffic == nil {
		t.Fatal("createPendingSession 开启后应带计数器")
	}
}

func TestServerEnableTrafficCountersReachesSessions(t *testing.T) {
	off := newTrafficServer(t, false)
	share, _ := pairTraffic(t, off, "SRVOFF0001", "203.0.113.1:1000", "203.0.113.2:2000")
	if trafficOf(t, off.sessions, share.ID) != nil {
		t.Fatal("默认不应分配计数器")
	}
	on := newTrafficServer(t, true)
	share, _ = pairTraffic(t, on, "SRVON00001", "203.0.113.1:1000", "203.0.113.2:2000")
	if trafficOf(t, on.sessions, share.ID) == nil {
		t.Fatal("Server.EnableTrafficCounters 后应分配计数器")
	}
}

// TCP 隧道数据与工具通道帧按发送方计入上 / 下行：share 发出记上行，help 发出记下行。
func TestTunnelAndToolFramesCountedByDirection(t *testing.T) {
	srv := newTrafficServer(t, true)
	share, help := pairTraffic(t, srv, "TRAFDIR001", "203.0.113.1:1000", "203.0.113.2:2000")

	sendFrame(t, srv, share, tunnelFrame(t, 100))
	sendFrame(t, srv, share, tunnelFrame(t, 50))
	sendFrame(t, srv, help, tunnelFrame(t, 30))

	var wantUp, wantDown uint64 = 150, 30
	toolFrames := []struct {
		from *ClientConn
		typ  proto.MessageType
	}{
		{help, proto.MsgToolHello},
		{share, proto.MsgToolHelloAck},
		{help, proto.MsgToolReq},
		{share, proto.MsgToolResp},
		{share, proto.MsgToolStream},
		{help, proto.MsgToolCancel},
	}
	for _, f := range toolFrames {
		msg, _ := proto.NewMessage(f.typ, map[string]string{"k": string(f.typ)})
		sendFrame(t, srv, f.from, msg)
		if f.from == share {
			wantUp += uint64(len(msg.Payload))
		} else {
			wantDown += uint64(len(msg.Payload))
		}
	}

	want := trafficBytes{TCPUp: wantUp, TCPDown: wantDown}
	if got := trafficOf(t, srv.sessions, share.ID).load(); got != want {
		t.Fatalf("会话计数=%+v，期望 %+v", got, want)
	}
	// 转发本身不受影响：对端确实收到了帧。
	if share.Conn.(*capturingConn).buf.Len() == 0 || help.Conn.(*capturingConn).buf.Len() == 0 {
		t.Fatal("两端都应收到对端转来的帧")
	}
}

// 帧在成功找到对端之前不计：share 单独在线（没有 help）时转发不发生，也不计。
func TestFramesWithoutPeerNotCounted(t *testing.T) {
	srv := newTrafficServer(t, true)
	share := &ClientConn{ID: "lonely", Conn: &capturingConn{remoteAddr: "203.0.113.9:1"}, Type: connStateShare}
	if _, err := srv.sessions.CreateSession("LONELY0001", share, ttl, "", "203.0.113.9", 100, 1000); err != nil {
		t.Fatal(err)
	}
	sendFrame(t, srv, share, tunnelFrame(t, 64))
	tool, _ := proto.NewMessage(proto.MsgToolReq, map[string]string{"k": "v"})
	sendFrame(t, srv, share, tool)
	if got := trafficOf(t, srv.sessions, share.ID).load(); !got.isZero() {
		t.Fatalf("没有对端时不应计数: %+v", got)
	}

	// 不属于任何会话的连接：不转发、不计数、不崩溃。
	ghost := &ClientConn{ID: "ghost", Conn: &capturingConn{remoteAddr: "203.0.113.10:1"}, Type: connStateShare}
	srv.handleTunnelData(ghost, tunnelFrame(t, 64).Payload)
	srv.forwardToPeer(ghost, tool)
}

// 多个会话互不串：每个会话只记自己的流量。
func TestTrafficCountedPerSession(t *testing.T) {
	srv := newTrafficServer(t, true)
	shareA, helpA := pairTraffic(t, srv, "SESSA00001", "203.0.113.1:1000", "203.0.113.2:2000")
	shareB, helpB := pairTraffic(t, srv, "SESSB00001", "203.0.113.3:1000", "203.0.113.4:2000")

	sendFrame(t, srv, shareA, tunnelFrame(t, 100))
	sendFrame(t, srv, helpA, tunnelFrame(t, 10))
	sendFrame(t, srv, shareB, tunnelFrame(t, 1000))
	sendFrame(t, srv, helpB, tunnelFrame(t, 200))

	if got, want := trafficOf(t, srv.sessions, shareA.ID).load(), (trafficBytes{TCPUp: 100, TCPDown: 10}); got != want {
		t.Fatalf("会话 A=%+v，期望 %+v", got, want)
	}
	if got, want := trafficOf(t, srv.sessions, shareB.ID).load(), (trafficBytes{TCPUp: 1000, TCPDown: 200}); got != want {
		t.Fatalf("会话 B=%+v，期望 %+v", got, want)
	}
	if trafficOf(t, srv.sessions, shareA.ID) != trafficOf(t, srv.sessions, helpA.ID) {
		t.Fatal("同一会话的两端应共用一组计数器")
	}
}

// 开关关闭：照常转发，会话没有计数器，快照里 relay_bytes 恒为零；热路径不多出内存分配。
func TestTrafficDisabledForwardsWithoutCounters(t *testing.T) {
	srv := newTrafficServer(t, false)
	share, help := pairTraffic(t, srv, "OFF0000001", "203.0.113.1:1000", "203.0.113.2:2000")
	sendFrame(t, srv, share, tunnelFrame(t, 100))
	sendFrame(t, srv, help, tunnelFrame(t, 40))
	if trafficOf(t, srv.sessions, share.ID) != nil {
		t.Fatal("关闭时不应有计数器")
	}
	if help.Conn.(*capturingConn).buf.Len() == 0 || share.Conn.(*capturingConn).buf.Len() == 0 {
		t.Fatal("关闭计数不应影响转发")
	}
	views := srv.SessionsSnapshot()
	if len(views) != 1 || views[0].RelayBytes != (RelayBytesView{}) {
		t.Fatalf("关闭时 relay_bytes 应为零值: %+v", views)
	}
}

// 开启计数不增加转发路径上的内存分配次数（对比同样的转发，一次开、一次关）。
//
// 只在非 race 下验证：AllocsPerRun 在 race 插桩下有本底抖动（同一段代码的测量值在两次运行间
// 可差 1 次，见 blocklist 包对度量型用例的同样处理），会间歇性假失败；分配计数这个断言本身
// 与 race 检测无关。
func TestTrafficCountingAddsNoAllocations(t *testing.T) {
	if raceEnabled {
		t.Skip("AllocsPerRun 在 race 插桩下有本底抖动，分配计数只在非 race 下验证")
	}
	allocsPerForward := func(enable bool, code string) float64 {
		srv := newTrafficServer(t, enable)
		// 用丢弃写入的连接，免得缓冲区增长的分配混进来。
		share := &ClientConn{ID: "a-share", Conn: &addrConn{addr: "203.0.113.1:1000"}, Type: connStateShare}
		if _, err := srv.sessions.CreateSession(code, share, ttl, "", "203.0.113.1", 100, 1000); err != nil {
			t.Fatal(err)
		}
		help := &ClientConn{ID: "a-help", Conn: &addrConn{addr: "203.0.113.2:2000"}}
		if _, err := srv.sessions.JoinSession(code, help); err != nil {
			t.Fatal(err)
		}
		payload := tunnelFrame(t, 256).Payload
		tool, _ := proto.NewMessage(proto.MsgToolReq, map[string]string{"k": "v"})
		return testing.AllocsPerRun(200, func() {
			srv.handleTunnelData(share, payload)
			srv.handleTunnelData(help, payload)
			srv.forwardToPeer(share, tool)
		})
	}
	off := allocsPerForward(false, "ALLOCOFF01")
	on := allocsPerForward(true, "ALLOCON001")
	if on != off {
		t.Fatalf("开启计数后每轮分配 %.0f 次，关闭时 %.0f 次，应相同", on, off)
	}
}

// findPeerTraffic 一次查找同时给出对端、计数器与发送方身份。
func TestFindPeerTraffic(t *testing.T) {
	srv := newTrafficServer(t, true)
	share, help := pairTraffic(t, srv, "FINDPEER01", "203.0.113.1:1000", "203.0.113.2:2000")
	ctr := trafficOf(t, srv.sessions, share.ID)

	peer, got, fromShare := srv.sessions.findPeerTraffic(share.ID)
	if peer != help || got != ctr || !fromShare {
		t.Fatalf("share 侧: peer=%v ctr==%v fromShare=%v", peer == help, got == ctr, fromShare)
	}
	peer, got, fromShare = srv.sessions.findPeerTraffic(help.ID)
	if peer != share || got != ctr || fromShare {
		t.Fatalf("help 侧: peer=%v ctr==%v fromShare=%v", peer == share, got == ctr, fromShare)
	}
	if peer, got, _ = srv.sessions.findPeerTraffic("nobody"); peer != nil || got != nil {
		t.Fatalf("未知连接: peer=%v ctr=%v", peer, got)
	}
	// 与 FindPeer 对同一连接给出同样的对端。
	if srv.sessions.FindPeer(share.ID) != help || srv.sessions.FindPeer(help.ID) != share {
		t.Fatal("FindPeer 结果不一致")
	}
}

// 快照 relay_bytes：四项与上 / 下行合计；全零时保持零值。
func TestSnapshotRelayBytes(t *testing.T) {
	srv := newTrafficServer(t, true)
	share, help := pairTraffic(t, srv, "SNAPBYTE01", "203.0.113.1:1000", "203.0.113.2:2000")
	if v := onlyView(t, srv.SessionsSnapshot()); v.RelayBytes != (RelayBytesView{}) {
		t.Fatalf("没有流量时应为零值: %+v", v.RelayBytes)
	}

	sendFrame(t, srv, share, tunnelFrame(t, 120))
	sendFrame(t, srv, help, tunnelFrame(t, 45))
	ctr := trafficOf(t, srv.sessions, share.ID)
	ctr.addUDP(true, 7)
	ctr.addUDP(false, 11)

	want := RelayBytesView{Up: 127, Down: 56, TCPUp: 120, TCPDown: 45, UDPUp: 7, UDPDown: 11}
	if v := onlyView(t, srv.SessionsSnapshot()); v.RelayBytes != want {
		t.Fatalf("relay_bytes=%+v，期望 %+v", v.RelayBytes, want)
	}
	// 快照是值拷贝：之后的流量不改已取出的快照。
	before := onlyView(t, srv.SessionsSnapshot())
	sendFrame(t, srv, share, tunnelFrame(t, 10))
	if before.RelayBytes != want {
		t.Fatal("已取出的快照被后续流量改动")
	}
	if after := onlyView(t, srv.SessionsSnapshot()); after.RelayBytes.TCPUp != 130 || after.RelayBytes.Up != 137 {
		t.Fatalf("后续流量未反映: %+v", after.RelayBytes)
	}
}
