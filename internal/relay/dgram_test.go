package relay

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/quictransport"
)

// dialQUICDgram 与 dialQUIC 相同，但同时返回底层 quictransport.DatagramConn 供数据报收发。
func dialQUICDgram(t *testing.T, addr string) (*lineConn, quictransport.DatagramConn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	qc, err := quic.DialAddr(ctx, addr, quictransport.TLSConfig(&tls.Config{InsecureSkipVerify: true}), quictransport.ClientConfig())
	if err != nil {
		t.Fatal(err)
	}
	st, err := qc.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c := quictransport.NewClientConn(qc, st)
	t.Cleanup(func() { c.Close() })
	dc, ok := any(c).(quictransport.DatagramConn)
	if !ok || !dc.SupportsDatagram() {
		t.Fatal("QUIC 连接应支持数据报")
	}
	return &lineConn{Conn: c, r: bufio.NewReader(c)}, dc
}

// dialTCPRelay 走 TCP+TLS 连 relay（不支持数据报），用于验证 TCP 会话不会拿到 Datagram=true。
func dialTCPRelay(t *testing.T, addr string) *lineConn {
	t.Helper()
	c, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", addr, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return &lineConn{Conn: c, r: bufio.NewReader(c)}
}

func recvDatagram(t *testing.T, dc quictransport.DatagramConn, wait time.Duration) ([]byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	return dc.ReceiveDatagram(ctx)
}

// QUIC 两端都声明 quic_datagram 时：relay 在 JoinResponse/SessionReady 里通告
// Datagram=true 并真的把数据报从一端转发到另一端（双向）。
func TestRelayForwardsQUICDatagramBetweenPeers(t *testing.T) {
	_, addr := startQUICRelay(t, nil)
	caps := []string{proto.CapQuicDatagram}

	share, shareDC := dialQUICDgram(t, addr)
	share.send(t, proto.MsgRegisterRequest, &proto.RegisterRequest{Version: "v2.0.0-test", Caps: caps})
	var reg proto.RegisterResponse
	share.recv(t, proto.MsgRegisterResponse, &reg)
	if reg.Code == "" {
		t.Fatal("注册未拿到协助码")
	}
	if !containsCap(reg.Caps, proto.RelayCapDgramFwd) {
		t.Fatalf("RegisterResponse.Caps 缺 %q: %v", proto.RelayCapDgramFwd, reg.Caps)
	}
	if reg.Datagram {
		t.Fatal("首次注册（还没有 help）不应通告 Datagram=true")
	}

	help, helpDC := dialQUICDgram(t, addr)
	help.send(t, proto.MsgJoinRequest, &proto.JoinRequest{Code: reg.Code, Version: "v2.0.0-test", Caps: caps})
	var join proto.JoinResponse
	help.recv(t, proto.MsgJoinResponse, &join)
	if !join.Success {
		t.Fatalf("加入失败: %+v", join)
	}
	if !join.Datagram || !containsCap(join.Caps, proto.RelayCapDgramFwd) {
		t.Fatalf("JoinResponse 应通告 Datagram=true 与 relay caps: %+v", join)
	}
	var ready proto.SessionReady
	share.recv(t, proto.MsgSessionReady, &ready)
	if !ready.Datagram || !containsCap(ready.Caps, proto.RelayCapDgramFwd) {
		t.Fatalf("SessionReady 应通告 Datagram=true 与 relay caps: %+v", ready)
	}

	// share → help
	msg := []byte("video-shard-from-share")
	if err := shareDC.SendDatagram(msg); err != nil {
		t.Fatalf("share SendDatagram: %v", err)
	}
	got, err := recvDatagram(t, helpDC, 3*time.Second)
	if err != nil {
		t.Fatalf("help 未收到数据报: %v", err)
	}
	if string(got) != string(msg) {
		t.Fatalf("help 收到 %q，期望 %q", got, msg)
	}
	// 桌面分片实际尺寸（deskfec.HeaderSize+ShardPayloadSize = 1028B）：必须能原样穿过 relay
	// 转发而不触发 DatagramTooLarge（验证关 PMTUD 后 1280 MTU 的余量够用）。
	big := make([]byte, 1028)
	for i := range big {
		big[i] = byte(i * 3)
	}
	if err := shareDC.SendDatagram(big); err != nil {
		t.Fatalf("share SendDatagram(1028B): %v", err)
	}
	got, err = recvDatagram(t, helpDC, 3*time.Second)
	if err != nil {
		t.Fatalf("help 未收到 1028B 数据报: %v", err)
	}
	if string(got) != string(big) {
		t.Fatalf("1028B 数据报内容不符（%d 字节）", len(got))
	}
	// help → share（反方向同样转发，后续反馈若走数据报也能用）
	back := []byte("report-from-help")
	if err := helpDC.SendDatagram(back); err != nil {
		t.Fatalf("help SendDatagram: %v", err)
	}
	got, err = recvDatagram(t, shareDC, 3*time.Second)
	if err != nil {
		t.Fatalf("share 未收到反向数据报: %v", err)
	}
	if string(got) != string(back) {
		t.Fatalf("share 收到 %q，期望 %q", got, back)
	}
}

// 任一端未声明 quic_datagram：Datagram=false，且 relay 不转发（另一端收不到）。
func TestRelayDropsDatagramWhenPeerDidNotDeclare(t *testing.T) {
	_, addr := startQUICRelay(t, nil)

	share, shareDC := dialQUICDgram(t, addr)
	share.send(t, proto.MsgRegisterRequest, &proto.RegisterRequest{Version: "v2.0.0-test", Caps: []string{proto.CapQuicDatagram}})
	var reg proto.RegisterResponse
	share.recv(t, proto.MsgRegisterResponse, &reg)

	// help 不声明 caps（模拟旧客户端）。
	help, helpDC := dialQUICDgram(t, addr)
	help.send(t, proto.MsgJoinRequest, &proto.JoinRequest{Code: reg.Code, Version: "v1.9.0"})
	var join proto.JoinResponse
	help.recv(t, proto.MsgJoinResponse, &join)
	if join.Datagram {
		t.Fatal("help 未声明 quic_datagram 时 JoinResponse.Datagram 必须为 false")
	}
	var ready proto.SessionReady
	share.recv(t, proto.MsgSessionReady, &ready)
	if ready.Datagram {
		t.Fatal("help 未声明 quic_datagram 时 SessionReady.Datagram 必须为 false")
	}
	// share 硬发一条：relay 应丢弃（收不到，不报错不断连）。
	if err := shareDC.SendDatagram([]byte("should-be-dropped")); err != nil {
		t.Fatalf("share SendDatagram: %v", err)
	}
	if got, err := recvDatagram(t, helpDC, 400*time.Millisecond); err == nil {
		t.Fatalf("未声明数据报的对端不应收到转发，却收到 %q", got)
	}
	// 连接本身仍健康：help 再发一条心跳能收到回包（丢弃不等于断连）。
	help.send(t, proto.MsgHeartbeat, &proto.Heartbeat{Timestamp: time.Now().Unix()})
	help.recv(t, proto.MsgHeartbeat, &proto.Heartbeat{})
}

// 一端走 TCP（无数据报能力）时，即使声明了 quic_datagram，会话也不满足数据报条件。
func TestRelayDatagramRequiresBothQUIC(t *testing.T) {
	srv, qaddr := startQUICRelay(t, nil)
	taddr := srv.Addr().String()

	share, _ := dialQUICDgram(t, qaddr)
	share.send(t, proto.MsgRegisterRequest, &proto.RegisterRequest{Version: "v2.0.0-test", Caps: []string{proto.CapQuicDatagram}})
	var reg proto.RegisterResponse
	share.recv(t, proto.MsgRegisterResponse, &reg)

	help := dialTCPRelay(t, taddr)
	help.send(t, proto.MsgJoinRequest, &proto.JoinRequest{Code: reg.Code, Version: "v2.0.0-test", Caps: []string{proto.CapQuicDatagram}})
	var join proto.JoinResponse
	help.recv(t, proto.MsgJoinResponse, &join)
	if !join.Success {
		t.Fatalf("加入失败: %+v", join)
	}
	if join.Datagram {
		t.Fatal("TCP 的 help 连接不能用数据报，JoinResponse.Datagram 应为 false")
	}
	var ready proto.SessionReady
	share.recv(t, proto.MsgSessionReady, &ready)
	if ready.Datagram {
		t.Fatal("TCP 的 help 连接不能用数据报，SessionReady.Datagram 应为 false")
	}
}

// 令牌桶单元测试：超速时丢弃、不报错；令牌随经过时间恢复。
func TestDgramLimiterShape(t *testing.T) {
	t0 := time.Unix(100, 0)
	l := newDgramLimiter(t0)
	// 突发额度内 1200B 的包能过。
	ok := 0
	for i := 0; i < dgramBurstPPS; i++ {
		if l.allow(100, t0) {
			ok++
		}
	}
	if ok != dgramBurstPPS {
		t.Fatalf("突发期应放行 %d 包，实际 %d", dgramBurstPPS, ok)
	}
	if l.allow(100, t0) {
		t.Fatal("突发额度耗尽后同一时刻应丢弃")
	}
	// 1 秒后恢复 ratePPS 的额度（用包数判定，字节额度也恢复）。
	later := t0.Add(time.Second)
	ok = 0
	for i := 0; i < dgramRatePPS+10; i++ {
		if l.allow(100, later) {
			ok++
		}
	}
	if ok < dgramRatePPS-1 || ok > dgramRatePPS+1 {
		t.Fatalf("1 秒后应恢复约 %d 包额度，实际 %d", dgramRatePPS, ok)
	}
	// 超大字节请求即使包额度够也拒（字节桶）。
	l2 := newDgramLimiter(t0)
	if l2.allow(dgramBurstBytes+1, t0) {
		t.Fatal("超过字节桶容量的包必须拒绝")
	}
}

func containsCap(caps []string, want string) bool {
	for _, c := range caps {
		if c == want {
			return true
		}
	}
	return false
}

// 防御：客户端声明的 caps 是任意 JSON，超长数组不能无界扫描；未知串忽略。
func TestClientDeclaresDgramBounds(t *testing.T) {
	var many []string
	for i := 0; i < 100; i++ {
		many = append(many, "unknown")
	}
	if clientDeclaresDgram(many) {
		t.Fatal("未知能力串不应被 recognise 为 quic_datagram")
	}
	// 声明在扫描上限之外（>32 条之后）也不认：防止用超长数组拖 CPU/骗过判据。
	late := append(append([]string{}, many...), proto.CapQuicDatagram)
	if clientDeclaresDgram(late) {
		t.Fatal("超过上限位置的能力声明不应生效")
	}
}

var _ = json.Marshal

// relay 2.0 转发 help→share 的 MsgDeskReport（普通工具消息白名单，AAD 由两端自行保护）。
func TestRelayForwardsDeskReport(t *testing.T) {
	_, addr := startQUICRelay(t, nil)
	share, _ := dialQUICDgram(t, addr)
	share.send(t, proto.MsgRegisterRequest, &proto.RegisterRequest{Version: "v2.0.0-test"})
	var reg proto.RegisterResponse
	share.recv(t, proto.MsgRegisterResponse, &reg)
	help, _ := dialQUICDgram(t, addr)
	help.send(t, proto.MsgJoinRequest, &proto.JoinRequest{Code: reg.Code, Version: "v2.0.0-test"})
	var join proto.JoinResponse
	help.recv(t, proto.MsgJoinResponse, &join)
	var ready proto.SessionReady
	share.recv(t, proto.MsgSessionReady, &ready)

	help.send(t, proto.MsgDeskReport, &proto.DeskReport{ID: 5, Body: []byte("ct")})
	var got proto.DeskReport
	share.recv(t, proto.MsgDeskReport, &got)
	if got.ID != 5 || string(got.Body) != "ct" {
		t.Fatalf("MsgDeskReport 未原样转发: %+v", got)
	}
}

// TestRelayDgramTrafficCounterAndUnreadyFlood 回归：
// 1) 转发的数据报字节必须计入会话流量计数器（udp）；
// 2) 未注册/未就绪连接持续轰炸数据报达到阈值时必须断开连接。
func TestRelayDgramTrafficCounterAndUnreadyFlood(t *testing.T) {
	srv, addr := startQUICRelay(t, nil)
	srv.EnableTrafficCounters()
	caps := []string{proto.CapQuicDatagram}

	share, shareDC := dialQUICDgram(t, addr)
	share.send(t, proto.MsgRegisterRequest, &proto.RegisterRequest{Version: "v2.0.0-test", Caps: caps})
	var reg proto.RegisterResponse
	share.recv(t, proto.MsgRegisterResponse, &reg)

	help, helpDC := dialQUICDgram(t, addr)
	help.send(t, proto.MsgJoinRequest, &proto.JoinRequest{Code: reg.Code, Version: "v2.0.0-test", Caps: caps})
	var join proto.JoinResponse
	help.recv(t, proto.MsgJoinResponse, &join)
	var ready proto.SessionReady
	share.recv(t, proto.MsgSessionReady, &ready)

	payload := make([]byte, 512)
	if err := shareDC.SendDatagram(payload); err != nil {
		t.Fatal(err)
	}
	if _, err := recvDatagram(t, helpDC, 3*time.Second); err != nil {
		t.Fatal(err)
	}
	var udpUp uint64
	srv.sessions.mu.RLock()
	for _, sess := range srv.sessions.sessions {
		if sess.Code == reg.Code && sess.traffic != nil {
			udpUp = sess.traffic.load().UDPUp
		}
	}
	srv.sessions.mu.RUnlock()
	if udpUp < 512 {
		t.Fatalf("QUIC 数据报转发流量应计入会话 UDP 计数器，实际 UDPUp=%d", udpUp)
	}

	// 未注册连接连发超过 dgramUnreadyMaxDrops 条数据报应被主动断开。
	rogue, rogueDC := dialQUICDgram(t, addr)
	for i := 0; i < dgramUnreadyMaxDrops+20; i++ {
		_ = rogueDC.SendDatagram([]byte("flood"))
	}
	_ = rogue.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := rogue.r.ReadByte(); err == nil {
		t.Fatal("未就绪连接持续轰炸数据报后应被断开")
	}
}

// TestDgramPeerLockFreeLifecycle 验证无锁 dgramPeer 快照在配对、断连去抖与会话复用时的同步准确性。
func TestDgramPeerLockFreeLifecycle(t *testing.T) {
	sm := NewSessionManager()
	share1 := &ClientConn{ID: "s1", Type: "share", ClientID: "cid-1"}
	help1 := &ClientConn{ID: "h1", Type: "help", helpTag: "tag-1"}

	sess, err := sm.CreateSession("TEST-CODE-1234", share1, time.Minute, "cid-1", "127.0.0.1", 10, 100)
	if err != nil {
		t.Fatal(err)
	}
	sm.MarkShareReady(sess.ID, share1.ID)
	if share1.dgramPeer.Load() != nil {
		t.Fatal("未配对前 share.dgramPeer 应为 nil")
	}
	if _, err := sm.JoinSession(sess.Code, help1); err != nil {
		t.Fatal(err)
	}
	if p := share1.dgramPeer.Load(); p == nil || p.peer != help1 || !p.fromShare {
		t.Fatalf("JoinSession 后 share.dgramPeer 异常: %+v", p)
	}
	if p := help1.dgramPeer.Load(); p == nil || p.peer != share1 || p.fromShare {
		t.Fatalf("JoinSession 后 help.dgramPeer 异常: %+v", p)
	}

	// Share 重连并 keepHelp=tag-1 复用会话：旧 share 清空，新 share 与 help1 互指。
	share2 := &ClientConn{ID: "s2", Type: "share", ClientID: "cid-1", keepHelp: "tag-1"}
	res, ok := sm.ReuseSessionByClientID("cid-1", share2, false)
	if !ok || res.KeptHelp != help1 {
		t.Fatalf("ReuseSession 应保留 help1: ok=%v res=%+v", ok, res)
	}
	if share1.dgramPeer.Load() != nil {
		t.Fatal("被顶替的旧 share.dgramPeer 必须清空")
	}
	if p := share2.dgramPeer.Load(); p == nil || p.peer != help1 {
		t.Fatalf("复用后新 share.dgramPeer 应指向 help1: %+v", p)
	}
	if p := help1.dgramPeer.Load(); p == nil || p.peer != share2 {
		t.Fatalf("复用后保留的 help.dgramPeer 应指向新 share2: %+v", p)
	}

	// Help 断连进入去抖窗口：两端 dgramPeer 必须立即清空，不得继续转发到死连接。
	sm.DisconnectClient(help1.ID)
	if help1.dgramPeer.Load() != nil || share2.dgramPeer.Load() != nil {
		t.Fatal("Help 断连去抖开始时两端 dgramPeer 必须立即清空")
	}
}
