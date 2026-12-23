package client

import (
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/p2p"
	"github.com/remote-assist/tool/internal/proto"
)

func newTunnelPairForTest(t *testing.T) (*p2p.UDPTunnel, *p2p.UDPTunnel) {
	t.Helper()
	a1, _ := net.ResolveUDPAddr("udp", "127.0.0.1:0")
	a2, _ := net.ResolveUDPAddr("udp", "127.0.0.1:0")
	c1, err := net.ListenUDP("udp", a1)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := net.ListenUDP("udp", a2)
	if err != nil {
		t.Fatal(err)
	}
	t1 := p2p.NewUDPTunnel(c1, c2.LocalAddr().(*net.UDPAddr))
	t2 := p2p.NewUDPTunnel(c2, c1.LocalAddr().(*net.UDPAddr))
	t.Cleanup(func() { t1.Close(); t2.Close() })
	return t1, t2
}

// help 侧多来源接收器：P2P 隧道作为来源时收 P2P 数据报；SetP2P(nil) 后不再收；
// relay 那一路在未连接时只是退避重试，不阻塞 P2P 来源。
func TestHelpDatagramMuxP2PSourceAndSwitch(t *testing.T) {
	tunLocal, tunPeer := newTunnelPairForTest(t)
	// relay 客户端未连接：relayLoop 每 200ms 重试失败，不影响 P2P 来源。
	relay := NewClient(&Config{ServerAddr: "127.0.0.1:1"})
	mux := newHelpDatagramMux(relay)
	defer mux.Close()
	pc := NewP2PConn(tunLocal)
	mux.SetP2P(pc)
	mux.SetP2P(pc) // 重复设置同一条应幂等

	if err := tunPeer.SendDatagram([]byte("via-p2p")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	got, err := mux.ReceiveDatagram(ctx)
	if err != nil || string(got) != "via-p2p" {
		t.Fatalf("应收到 P2P 数据报: %q err=%v", got, err)
	}

	// 清空 P2P 来源后，新的 P2P 数据报不再被 mux 接收（只有 relay 那一路在重试失败）。
	mux.SetP2P(nil)
	if err := tunPeer.SendDatagram([]byte("after-detach")); err != nil {
		t.Fatal(err)
	}
	short, cancel2 := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel2()
	if got, err := mux.ReceiveDatagram(short); err == nil {
		t.Fatalf("SetP2P(nil) 后不应再收到 P2P 数据报: %q", got)
	}

	// Close 让阻塞中的 ReceiveDatagram 返回错误。
	mux.Close()
	cctx, ccancel := context.WithTimeout(context.Background(), time.Second)
	defer ccancel()
	if _, err := mux.ReceiveDatagram(cctx); err == nil {
		t.Fatal("Close 后 ReceiveDatagram 应报错")
	}
}

// share 侧数据报发送选择器：P2P 隧道可用时优先走 P2P；P2P 关闭后回落 relay（未连接 → 报错）。
func TestShareDatagramSenderPrefersP2P(t *testing.T) {
	tunLocal, tunPeer := newTunnelPairForTest(t)
	relay := NewClient(&Config{ServerAddr: "127.0.0.1:1"})
	s := &ShareMode{client: relay}
	sender := &shareDatagramSender{s: s}

	// 无 P2P 且 relay 未连接：返回错误（sink 据此回退可靠流）。
	if err := sender.SendDatagram([]byte("no-path")); err == nil {
		t.Fatal("无可用路径时应报错")
	}

	pc := NewP2PConn(tunLocal)
	s.p2pToolConn = pc
	// 未收到对端 P2P 探活确认（p2pDgramReady=false）时不得切数据报到 P2P，应回落 relay 报错。
	if err := sender.SendDatagram([]byte("not-ready-yet")); err == nil {
		t.Fatal("p2pDgramReady=false 时不应经 P2P 发送数据报")
	}
	s.p2pDgramReady = true
	if err := sender.SendDatagram([]byte("via-p2p")); err != nil {
		t.Fatalf("P2P 可用时应经 P2P 发送: %v", err)
	}
	got, err := tunPeer.ReceiveDatagram(context.Background())
	if err != nil || string(got) != "via-p2p" {
		t.Fatalf("对端未收到: %q err=%v", got, err)
	}

	// P2P 关闭后 Alive()=false，选择器不选它、回落 relay 报错。
	tunLocal.Close()
	if err := sender.SendDatagram([]byte("after-close")); err == nil {
		t.Fatal("P2P 已关闭且 relay 不可用时应报错")
	}
}

// 走 UDP 中继的 P2P（Path=udp_relay，仍经服务器两跳并受每 IP 包率限制）不作为数据报首选，
// 选择器回落 relay QUIC 专用转发路径。
func TestShareDatagramSenderSkipsUDPRelayPath(t *testing.T) {
	addr1, _ := net.ResolveUDPAddr("udp", "127.0.0.1:0")
	addr2, _ := net.ResolveUDPAddr("udp", "127.0.0.1:0")
	c1, err := net.ListenUDP("udp", addr1)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := net.ListenUDP("udp", addr2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c1.Close(); c2.Close() })
	// 两端都走 UDP 中继模式（relayHeader 非空 → Path()=udp_relay）。
	relayAddr := c2.LocalAddr().(*net.UDPAddr)
	t1 := p2p.NewUDPRelayTunnel(c1, relayAddr, "sess-1")
	t2 := p2p.NewUDPRelayTunnel(c2, c1.LocalAddr().(*net.UDPAddr), "sess-1")
	t.Cleanup(func() { t1.Close(); t2.Close() })
	if got := t1.Path(); got != proto.P2PPathUDPRelay {
		t.Fatalf("前置失败：Path=%q 应为 udp_relay", got)
	}
	relay := NewClient(&Config{ServerAddr: "127.0.0.1:1"})
	s := &ShareMode{client: relay, p2pToolConn: NewP2PConn(t1)}
	sender := &shareDatagramSender{s: s}
	// UDP 中继路径被跳过 → 回落 relay client（未连接）→ 报错；且 UDP 中继隧道上不应出现数据报。
	if err := sender.SendDatagram([]byte("skip-relay-path")); err == nil {
		t.Fatal("udp_relay 路径不应作为数据报首选，relay 不可用时应报错")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if b, err := t2.ReceiveDatagram(ctx); err == nil {
		t.Fatalf("udp_relay 的直接隧道上不应收到数据报: %q", b)
	}
}

// 确认 P2PConn 同时满足 client.DatagramSender 与 mcp.DatagramReceiver 形状（编译期断言）。
var (
	_ interface{ SendDatagram([]byte) error } = (*P2PConn)(nil)
	_ interface {
		ReceiveDatagram(context.Context) ([]byte, error)
	} = (*P2PConn)(nil)
	_ interface{ SendDatagram([]byte) error } = (*shareDatagramSender)(nil)
	_ interface{ FallbackFromP2P() bool }     = (*shareDatagramSender)(nil)
	_ proto.MessageType                       = proto.MsgDeskReport
)

type fakeRelayDgramConn struct {
	net.Conn
	sent chan []byte
}

func (f *fakeRelayDgramConn) SupportsDatagram() bool { return true }
func (f *fakeRelayDgramConn) SendDatagram(p []byte) error {
	f.sent <- append([]byte(nil), p...)
	return nil
}
func (f *fakeRelayDgramConn) ReceiveDatagram(context.Context) ([]byte, error) { return nil, io.EOF }

// TestShareDatagramSenderFallbackFromP2P 验证 P2P 异常时在 relay QUIC 端到端可用前提下
// 将 P2P 置入冷却期、数据报切回 relay QUIC，冷却期过后自动恢复优先 P2P。
func TestShareDatagramSenderFallbackFromP2P(t *testing.T) {
	oldCD := p2pDatagramCooldown
	p2pDatagramCooldown = 80 * time.Millisecond
	defer func() { p2pDatagramCooldown = oldCD }()

	tunLocal, tunPeer := newTunnelPairForTest(t)
	relay := NewClient(&Config{ServerAddr: "127.0.0.1:1"})
	fc := &fakeRelayDgramConn{sent: make(chan []byte, 8)}
	relay.mu.Lock()
	relay.conn = fc
	relay.mu.Unlock()

	s := &ShareMode{
		client:        relay,
		p2pToolConn:   NewP2PConn(tunLocal),
		p2pDgramReady: true,
	}
	sender := &shareDatagramSender{s: s}

	// relayDgram=false（对端不支持 relay 数据报）时不得盲切，返回 false。
	if sender.FallbackFromP2P() {
		t.Fatal("relayDgram=false 时 FallbackFromP2P 必须返回 false")
	}

	s.relayDgram.Store(true)
	if !sender.FallbackFromP2P() {
		t.Fatal("P2P 活跃且 relay QUIC 端到端可用时 FallbackFromP2P 应返回 true")
	}
	if sender.FallbackFromP2P() {
		t.Fatal("冷却期内重复调用 FallbackFromP2P 应返回 false")
	}

	// 冷却期内 SendDatagram 应走 relay QUIC，而不走 P2P。
	if err := sender.SendDatagram([]byte("via-relay")); err != nil {
		t.Fatalf("冷却期走 relay 发送失败: %v", err)
	}
	select {
	case got := <-fc.sent:
		if string(got) != "via-relay" {
			t.Fatalf("relay 收到内容不符: %q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("冷却期内数据报应发送到 relay QUIC")
	}

	// 冷却期结束后自动恢复优先 P2P。
	time.Sleep(100 * time.Millisecond)
	if err := sender.SendDatagram([]byte("back-to-p2p")); err != nil {
		t.Fatalf("冷却期结束后走 P2P 发送失败: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := tunPeer.ReceiveDatagram(ctx)
	if err != nil || string(got) != "back-to-p2p" {
		t.Fatalf("冷却期过后应恢复优先走 P2P: got=%q err=%v", got, err)
	}

	// 同隧道连续第二次触发 FallbackFromP2P 应按指数退避加倍冷却时长（>80ms，约 160ms）。
	if !sender.FallbackFromP2P() {
		t.Fatal("冷却期结束后应允许再次 FallbackFromP2P")
	}
	time.Sleep(100 * time.Millisecond)
	if sender.FallbackFromP2P() {
		t.Fatal("第二次连续回退应指数退避到 2x 冷却期，100ms 时仍应在冷却中")
	}
}
