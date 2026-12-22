package client

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"math/rand/v2"
	"net"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/crypto"
	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/relay"
)

func setQuicGrace(t *testing.T, d time.Duration) {
	t.Helper()
	orig := quicGrace
	quicGrace = d
	t.Cleanup(func() { quicGrace = orig })
}

func setDialTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	orig := dialTimeout
	dialTimeout = d
	t.Cleanup(func() { dialTimeout = orig })
}

// freePort 拿一个 TCP、UDP 都空闲的端口号：测试要让 TCP 与 QUIC 共用同一个 host:port，
// 和生产环境（:8443 同号）一致。
//
// Windows 会按 100 个一段给 Hyper-V 等保留端口，TCP 与 UDP 的保留段互不相同，而系统分配的
// 临时端口大致连续：一种协议先占到的端口可能连着几十个都落在另一种协议的保留段里。所以两种
// 协议轮流先占，多试几次。
//
// 保留段常常连着几百个，两种协议的分配计数器又可能同时落在对方的保留段里（建连接多的测试
// 会把 TCP 计数器推得很快），这时轮流先占也拿不到，再到临时端口区以外随机挑。
func freePort(t *testing.T) string {
	t.Helper()
	for i := 0; i < 100; i++ {
		first, second := "tcp", "udp"
		if i%2 == 1 {
			first, second = second, first
		}
		port, err := bindAndRelease(first, "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := "127.0.0.1:" + strconv.Itoa(port)
		if _, err := bindAndRelease(second, addr); err == nil {
			return addr
		}
	}
	// 20000–31999 在 Windows（49152 起）和 Linux（默认 32768 起）的临时端口区以外，
	// 挑中之后也不会被别的连接临时占走。
	for i := 0; i < 200; i++ {
		addr := "127.0.0.1:" + strconv.Itoa(20000+rand.IntN(12000))
		if _, err := bindAndRelease("tcp", addr); err != nil {
			continue
		}
		if _, err := bindAndRelease("udp", addr); err == nil {
			return addr
		}
	}
	t.Fatal("找不到 TCP/UDP 同时空闲的端口")
	return ""
}

// bindAndRelease 在 addr 上占一下 network（tcp/udp）端口随即释放，返回端口号。
func bindAndRelease(network, addr string) (int, error) {
	if network == "tcp" {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return 0, err
		}
		defer ln.Close()
		return ln.Addr().(*net.TCPAddr).Port, nil
	}
	pc, err := net.ListenPacket("udp", addr)
	if err != nil {
		return 0, err
	}
	defer pc.Close()
	return pc.LocalAddr().(*net.UDPAddr).Port, nil
}

func newCertPair(t *testing.T) (cert, key string) {
	t.Helper()
	dir := t.TempDir()
	cert, key = filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key")
	if err := crypto.GenerateSelfSignedCert(cert, key); err != nil {
		t.Fatal(err)
	}
	return cert, key
}

// startRelay 起一个 TLS relay，tcpAddr / quicAddr 为空表示不开该传输（TCP 必开，空串时
// 落在随机端口上）。返回停止函数，调用后端口释放。
func startRelay(t *testing.T, tcpAddr, quicAddr, cert, key string) (stop func()) {
	t.Helper()
	if tcpAddr == "" {
		tcpAddr = "127.0.0.1:0"
	}
	srv, err := relay.NewServer(&relay.Config{
		ListenAddr: tcpAddr, QUICListenAddr: quicAddr,
		UseTLS: true, TLSCertFile: cert, TLSKeyFile: key,
		CodeTTL: time.Minute, CodeLength: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- srv.StartWithContextReady(ctx, func() { close(ready) }) }()
	select {
	case <-ready:
	case err := <-done:
		cancel()
		t.Fatalf("relay 启动失败: %v", err)
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("relay 启动超时")
	}
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

// blackholeTCP 在 addr 上接受 TCP 连接但从不回应 TLS 握手——客户端看到的效果与
// 「SYN-ACK 被丢」一致：TCP 拨号一直挂到超时。
func blackholeTCP(t *testing.T, addr string) {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var held []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		mu.Lock()
		for _, c := range held {
			c.Close()
		}
		mu.Unlock()
	})
}

func testClient(t *testing.T, addr, transport string) *Client {
	t.Helper()
	c := NewClient(&Config{
		ServerAddr: addr, UseTLS: true, InsecureSkip: true, Transport: transport,
		trustStore: &crypto.TrustStore{Path: filepath.Join(t.TempDir(), crypto.KnownHostsFileName)},
	})
	t.Cleanup(c.Close)
	return c
}

// registerRoundTrip 在已建立的连接上完成一次注册，确认这条连接确实通到 relay。
func registerRoundTrip(t *testing.T, c *Client) {
	t.Helper()
	if err := c.SendMessage(proto.MsgRegisterRequest, &proto.RegisterRequest{Version: "v1.1.0"}); err != nil {
		t.Fatal(err)
	}
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	msg, err := c.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	var reg proto.RegisterResponse
	if msg.Type != proto.MsgRegisterResponse || json.Unmarshal(msg.Payload, &reg) != nil || reg.Code == "" {
		t.Fatalf("注册响应异常: %s %s", msg.Type, msg.Payload)
	}
}

// relay 的 TCP 被丢回程（这里用只 Accept 不握手的黑洞模拟），UDP 正常：auto 同时拨两路，
// QUIC 先完成就直接用它，不必等 TCP 超时。
func TestAutoFallsBackToQUICWhenTCPBlackholed(t *testing.T) {
	setQuicGrace(t, 300*time.Millisecond)
	setDialTimeout(t, 10*time.Second)
	addr := freePort(t)
	cert, key := newCertPair(t)
	blackholeTCP(t, addr)
	startRelay(t, "", addr, cert, key)

	c := testClient(t, addr, "")
	start := time.Now()
	if err := c.Connect(); err != nil {
		t.Fatalf("TCP 黑洞时 auto 应改走 QUIC，却失败: %v", err)
	}
	elapsed := time.Since(start)
	if c.transport != TransportQUIC {
		t.Fatalf("transport=%q，期望 quic", c.transport)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("耗时 %v，应远早于 dialTimeout 完成", elapsed)
	}
	registerRoundTrip(t, c)
}

// auto 同时拨 TCP 与 QUIC：relay 的 QUIC 正常（UDP 可用）时优先选 QUIC（数据报通道的前提）。
func TestAutoPrefersQUICWhenBothAvailable(t *testing.T) {
	setQuicGrace(t, 300*time.Millisecond)
	setDialTimeout(t, 10*time.Second)
	addr := freePort(t)
	cert, key := newCertPair(t)
	startRelay(t, addr, addr, cert, key)

	c := testClient(t, addr, "")
	start := time.Now()
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	if c.transport != TransportQUIC {
		t.Fatalf("transport=%q，TCP/QUIC 都可用时应选 quic", c.transport)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("耗时 %v", elapsed)
	}
	registerRoundTrip(t, c)
}

// UDP 被墙（这里用只收不回的 UDP socket 占住端口模拟 QUIC 永远握不上手）：TCP 先成功，
// 最多等 quicGrace 后仍用 TCP，且不挂到 dialTimeout。
func TestAutoUsesTCPWhenQUICSilent(t *testing.T) {
	setQuicGrace(t, 200*time.Millisecond)
	setDialTimeout(t, 10*time.Second)
	addr := freePort(t)
	cert, key := newCertPair(t)
	startRelay(t, addr, "", cert, key) // relay 不开 QUIC

	// 在 addr 的 UDP 端口上挂一个只收不回的 socket：QUIC 握手包得到处丢，dial 一直挂着。
	ua, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		t.Fatal(err)
	}
	sink, err := net.ListenUDP("udp", ua)
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()
	go func() {
		buf := make([]byte, 2048)
		for {
			if _, _, err := sink.ReadFromUDP(buf); err != nil {
				return
			}
		}
	}()

	c := testClient(t, addr, "")
	start := time.Now()
	if err := c.Connect(); err != nil {
		t.Fatalf("QUIC 被墙时 auto 应走 TCP，却失败: %v", err)
	}
	elapsed := time.Since(start)
	if c.transport != TransportTCP {
		t.Fatalf("transport=%q，QUIC 无响应时期望 tcp", c.transport)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("耗时 %v，应只多等 quicGrace 而不是 dialTimeout", elapsed)
	}
	registerRoundTrip(t, c)
}

// TCP 被明确拒绝（端口没开）时 QUIC 照常完成、被选中。
func TestAutoStartsQUICImmediatelyWhenTCPRefused(t *testing.T) {
	setQuicGrace(t, 10*time.Second)
	setDialTimeout(t, 20*time.Second)
	addr := freePort(t)
	cert, key := newCertPair(t)
	startRelay(t, "", addr, cert, key) // TCP 在别的端口，addr 上 TCP 拒绝

	c := testClient(t, addr, "")
	start := time.Now()
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second || c.transport != TransportQUIC {
		t.Fatalf("耗时 %v transport=%q，期望走 QUIC", elapsed, c.transport)
	}
}

// 断线重连同样并发竞速：TCP 被黑洞时仍走 QUIC，并在宽限内完成。
func TestReconnectStillUsesQUICWhenTCPBlackholed(t *testing.T) {
	setQuicGrace(t, 500*time.Millisecond)
	setDialTimeout(t, 10*time.Second)
	addr := freePort(t)
	cert, key := newCertPair(t)
	blackholeTCP(t, addr)
	startRelay(t, "", addr, cert, key)

	c := testClient(t, addr, "")
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	c.Close()
	start := time.Now()
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second || c.transport != TransportQUIC {
		t.Fatalf("重连耗时 %v transport=%q，期望走 QUIC", elapsed, c.transport)
	}
}

// --transport tcp 保持旧行为：TCP 不通就失败，不碰 UDP。
func TestTCPModeNeverFallsBackToQUIC(t *testing.T) {
	setQuicGrace(t, 100*time.Millisecond)
	setDialTimeout(t, time.Second)
	addr := freePort(t)
	cert, key := newCertPair(t)
	blackholeTCP(t, addr)
	startRelay(t, "", addr, cert, key)

	c := testClient(t, addr, TransportTCP)
	if err := c.Connect(); err == nil {
		t.Fatalf("--transport tcp 在 TCP 黑洞下应失败，却连上了（transport=%q）", c.transport)
	}
}

// --transport quic 只走 QUIC，不等 TCP。
func TestQUICModeSkipsTCP(t *testing.T) {
	setQuicGrace(t, 10*time.Second)
	addr := freePort(t)
	cert, key := newCertPair(t)
	blackholeTCP(t, addr)
	startRelay(t, "", addr, cert, key)

	c := testClient(t, addr, TransportQUIC)
	start := time.Now()
	if err := c.Connect(); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second || c.transport != TransportQUIC {
		t.Fatalf("耗时 %v transport=%q，期望直接 QUIC", elapsed, c.transport)
	}
	registerRoundTrip(t, c)
}

// TOFU 钉扎对 QUIC 同样生效：TCP 上学到的指纹，换了证书的 QUIC 服务端必须被拒。
// 否则攻击者只要挡掉 TCP、在 UDP 上冒充 relay，就能绕过钉扎。
//
// 回环地址豁免钉扎（见 crypto.isLoopbackAddr），所以这里直接用钉扎键为公网地址的
// tls.Config 调 dialRelay：验证的是 QUIC 拨号确实执行了同一个证书校验回调。
func TestQUICEnforcesPinLearnedOverTCP(t *testing.T) {
	addr := freePort(t)
	store := &crypto.TrustStore{Path: filepath.Join(t.TempDir(), crypto.KnownHostsFileName)}
	tlsConfig, err := crypto.NewClientTLSConfig(crypto.ClientTLSOptions{SkipVerify: true, PinAddr: "relay.example:8443", TrustStore: store})
	if err != nil {
		t.Fatal(err)
	}
	dial := func(addr, transport string) error {
		c := NewClient(&Config{ServerAddr: addr, UseTLS: true, InsecureSkip: true, Transport: transport})
		conn, _, _, err := c.dialRelay(tlsConfig, "")
		if conn != nil {
			conn.Close()
		}
		return err
	}

	certA, keyA := newCertPair(t)
	startRelay(t, addr, addr, certA, keyA)
	if err := dial(addr, TransportTCP); err != nil {
		t.Fatalf("首次 TCP 连接应学到指纹: %v", err)
	}
	if _, ok := store.Lookup("relay.example:8443"); !ok {
		t.Fatal("TCP 连接后应已记录指纹")
	}
	if err := dial(addr, TransportQUIC); err != nil {
		t.Fatalf("同一证书经 QUIC 应匹配钉扎: %v", err)
	}

	// 钉扎键是 relay.example:8443，与实际端口无关；B 用新端口，免得等 A 的 UDP 端口释放。
	addrB := freePort(t)
	certB, keyB := newCertPair(t)
	startRelay(t, "", addrB, certB, keyB)
	if err := dial(addrB, TransportQUIC); err == nil {
		t.Fatal("证书已更换的 QUIC relay 应被 TOFU 钉扎拒绝")
	}
}

func TestValidTransport(t *testing.T) {
	for _, s := range []string{"", "auto", "tcp", "quic"} {
		if !ValidTransport(s) {
			t.Errorf("%q 应合法", s)
		}
	}
	for _, s := range []string{"udp", "QUIC", "both"} {
		if ValidTransport(s) {
			t.Errorf("%q 应非法", s)
		}
	}
}

// 数据报能力跟着连接走：QUIC 连接上 SupportsDatagram()=true 且声明 quic_datagram；
// --transport tcp 的连接上两者都不成立（旧 relay 根本没有这个字段）。
func TestDatagramCapabilityFollowsTransport(t *testing.T) {
	addr := freePort(t)
	cert, key := newCertPair(t)
	startRelay(t, addr, addr, cert, key)

	qc := testClient(t, addr, "")
	if err := qc.Connect(); err != nil {
		t.Fatal(err)
	}
	if qc.transport != TransportQUIC {
		t.Fatalf("auto 在 TCP/QUIC 都可用时应选 QUIC，实际 %q", qc.transport)
	}
	if !qc.SupportsDatagram() {
		t.Fatal("QUIC 连接应报告 SupportsDatagram()=true")
	}
	if caps := qc.relayCapsDeclaration(); len(caps) != 1 || caps[0] != proto.CapQuicDatagram {
		t.Fatalf("QUIC 连接应声明 quic_datagram，得到 %v", caps)
	}

	tc := testClient(t, addr, TransportTCP)
	if err := tc.Connect(); err != nil {
		t.Fatal(err)
	}
	if tc.SupportsDatagram() {
		t.Fatal("TCP 连接不应报告 SupportsDatagram()")
	}
	if caps := tc.relayCapsDeclaration(); len(caps) != 0 {
		t.Fatalf("TCP 连接不应声明 quic_datagram，得到 %v", caps)
	}
	if err := tc.SendDatagram([]byte("x")); err == nil {
		t.Fatal("TCP 连接 SendDatagram 应返回错误")
	}
}

// TestClientCloseCancelsInFlightConnect 回归：Connect() 阻塞拨号期间 Close() 不得卡在 c.mu
// 20s，必须立即取消拨号并返回。
func TestClientCloseCancelsInFlightConnect(t *testing.T) {
	orig := dialOneFunc
	started := make(chan struct{}, 2)
	dialOneFunc = func(ctx context.Context, addr, transport string, tlsCfg *tls.Config) (net.Conn, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	defer func() { dialOneFunc = orig }()

	c := NewClient(&Config{ServerAddr: "127.0.0.1:1", UseTLS: true, InsecureSkip: true, Transport: TransportTCP})
	errCh := make(chan error, 1)
	go func() { errCh <- c.Connect() }()

	<-started
	t0 := time.Now()
	c.Close()
	if time.Since(t0) > 500*time.Millisecond {
		t.Fatalf("Close() 被 Connect() 持锁阻塞了 %v", time.Since(t0))
	}
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("Close() 取消拨号后 Connect() 应返回错误")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Connect() 未随 Close() 及时退出")
	}
}
