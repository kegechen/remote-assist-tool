package relay

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/remote-assist/tool/internal/crypto"
	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/quictransport"
)

// 关停排空的连接协程计数：每条连接处理协程都必须登记进 connWG，关停时才能等它们全部
// 退出，保证排空之后不再有协程写客户端连接。这里的测试逐个入口验证 Add/Done 配对。

// drainConnWGForTest 等待 srv 的连接协程全部退出，超时视为有协程漏了 Done。
func drainConnWGForTest(t *testing.T, srv *Server) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		srv.connWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("连接处理协程 5 秒内未排空：有协程漏了 Done 或未被计数")
	}
}

// assertWGNotIdle 断言 connWG 此刻有在途计数。inFlight 给出「协程确实在途」的独立证据
// （连接已登记 / 名额已占 / 回 alert 名额已占）；若证据成立而 Wait 立即返回，说明该
// 入口漏了 Add。
func assertWGNotIdle(t *testing.T, srv *Server) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		srv.connWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("在途的连接处理协程未被 connWG 计数：Wait 立即返回")
	case <-time.After(100 * time.Millisecond):
	}
}

// TestDispatchConnCountedInConnWG TCP accept 进来的连接处理协程要被计数：连接关闭后
// 排空返回。
func TestDispatchConnCountedInConnWG(t *testing.T) {
	srv, err := NewServer(&Config{ListenAddr: "127.0.0.1:0", CodeTTL: time.Minute, CodeLength: 10})
	if err != nil {
		t.Fatal(err)
	}
	inner, outer := net.Pipe()
	defer inner.Close()
	srv.dispatchConn(outer)

	// 在途证据：连接已登记进 clients 表（serveConn 已在跑）。
	waitFor(t, func() bool {
		srv.clientsMu.RLock()
		defer srv.clientsMu.RUnlock()
		return len(srv.clients) == 1
	}, "dispatchConn 后连接应被登记")
	assertWGNotIdle(t, srv)

	inner.Close()
	drainConnWGForTest(t, srv)
}

// TestQUICConnCountedInConnWG QUIC 接入协程要被计数：客户端断开后排空返回。
func TestQUICConnCountedInConnWG(t *testing.T) {
	srv, addr := startQUICRelay(t, nil)
	c := dialQUIC(t, addr)

	// 在途证据：acceptQUICConn 已为这条连接占连接名额。
	waitFor(t, func() bool {
		srv.connMu.Lock()
		defer srv.connMu.Unlock()
		return srv.connTotal == 1
	}, "QUIC 接入应占连接名额")
	assertWGNotIdle(t, srv)

	c.Close()
	drainConnWGForTest(t, srv)
}

// TestNoticeBlockedCountedInConnWG 给被封连接回 alert 的协程要被计数。
func TestNoticeBlockedCountedInConnWG(t *testing.T) {
	srv := &Server{blockedNotice: make(chan struct{}, blockedNoticeMax)}
	inner, outer := net.Pipe()
	defer inner.Close()
	// tls.Client 让 noticeBlocked 把它认成 TLS 连接；对端不发 ClientHello，
	// sendAccessDenied 就停在第一条记录的读取上，协程稳定在途。
	tlsConn := tls.Client(outer, &tls.Config{InsecureSkipVerify: true})
	if !srv.noticeBlocked(tlsConn) {
		t.Fatal("noticeBlocked 应接手 TLS 连接")
	}
	assertWGNotIdle(t, srv)

	inner.Close()
	drainConnWGForTest(t, srv)
}

// dialQUICRawForTest 尝试一次 QUIC 握手；成功时关闭连接并返回 nil。
func dialQUICRawForTest(addr string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	qc, err := quic.DialAddr(ctx, addr, quictransport.TLSConfig(&tls.Config{InsecureSkipVerify: true}), quictransport.ClientConfig())
	if err != nil {
		return err
	}
	qc.CloseWithError(0, "")
	return nil
}

// TestServeReturnsAfterQUICLoopExits Serve 收尾必须先等 QUIC accept 循环退出：
// StartWithContextReady 返回后 QUIC 监听必须已经关闭。
func TestServeReturnsAfterQUICLoopExits(t *testing.T) {
	dir := t.TempDir()
	cert, key := filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key")
	if err := crypto.GenerateSelfSignedCert(cert, key); err != nil {
		t.Fatal(err)
	}
	srv, err := NewServer(&Config{
		ListenAddr: "127.0.0.1:0", QUICListenAddr: "127.0.0.1:0",
		UseTLS: true, TLSCertFile: cert, TLSKeyFile: key,
		CodeTTL: time.Minute, CodeLength: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	errc := make(chan error, 1)
	go func() { errc <- srv.StartWithContextReady(ctx, func() { close(ready) }) }()
	select {
	case <-ready:
	case err := <-errc:
		t.Fatalf("relay 启动失败: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("relay 启动超时")
	}
	quicAddr := srv.QUICAddr().String()

	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("Serve 应正常返回: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve 未在取消后返回")
	}

	// Serve 返回意味着收尾已完成：QUIC accept 循环已退出、监听已关。
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := dialQUICRawForTest(quicAddr); err != nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("Serve 返回后 QUIC 监听仍未关闭")
		}
	}
}

// TestShutdownRejectsNewSessionsAndRegisters 排空期不接受新会话、新 join，也不接受
// 新连接登记；closing=false 时登记与建会话照常。
func TestShutdownRejectsNewSessionsAndRegisters(t *testing.T) {
	srv, err := NewServer(&Config{CodeTTL: ttl, CodeLength: 10})
	if err != nil {
		t.Fatal(err)
	}
	// 未关停：登记与建会话照常。
	share := &ClientConn{ID: "share-1", Conn: &capturingConn{remoteAddr: "192.0.2.1:1000"}}
	if _, err := srv.sessions.CreateSession("SHUTCODE01", share, ttl, "", "192.0.2.1", 10, 100); err != nil {
		t.Fatal(err)
	}
	if _, ok := srv.registerClient(&ClientConn{ID: "reg-ok", Send: make(chan []byte, 1)}); !ok {
		t.Fatal("未关停时不应拒绝登记")
	}

	// 关停：结束所有会话，返回仍在会话中的客户端连接。
	clients, _, _ := srv.sessions.Shutdown(time.Now().Unix())
	if len(clients) != 1 || clients[0] != share {
		t.Fatalf("Shutdown 应返回会话中的连接，实际 %d 条", len(clients))
	}

	// 排空期：新会话、新 join、新登记一律拒绝。
	_, err = srv.sessions.CreateSession("SHUTCODE02", &ClientConn{ID: "share-2", Conn: &capturingConn{remoteAddr: "192.0.2.2:1000"}}, ttl, "", "192.0.2.2", 10, 100)
	if !errors.Is(err, ErrSessionClosing) {
		t.Fatalf("排空期新建会话应返回 ErrSessionClosing，实际 %v", err)
	}
	if _, err := srv.sessions.JoinSession("SHUTCODE01", &ClientConn{ID: "help-1", Conn: &capturingConn{remoteAddr: "192.0.2.3:1000"}}); !errors.Is(err, ErrSessionClosing) {
		t.Fatalf("排空期加入应返回 ErrSessionClosing，实际 %v", err)
	}
	if _, ok := srv.registerClient(&ClientConn{ID: "reg-late", Send: make(chan []byte, 1)}); ok {
		t.Fatal("排空期新登记应被拒绝")
	}
}

// startRelayForShutdown 起一个 relay 并在 Start 之前登记关停排空钩子，返回 Server、
// TCP 监听地址、取消函数与 Serve 退出信号。TLS / QUIC / 黑名单由 mutate 配置。
func startRelayForShutdown(t *testing.T, mutate func(*Config), registerHook func(*Server)) (*Server, string, context.CancelFunc, <-chan struct{}) {
	t.Helper()
	cfg := &Config{ListenAddr: "127.0.0.1:0", CodeTTL: time.Hour, CodeLength: 10}
	if mutate != nil {
		mutate(cfg)
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if registerHook != nil {
		registerHook(srv)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan error, 1)
	stopped := make(chan struct{})
	go func() {
		done <- srv.StartWithContextReady(ctx, func() { close(ready) })
		close(stopped)
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("relay start: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("relay not ready")
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(25 * time.Second):
			t.Error("relay did not stop")
		}
	})
	return srv, srv.Addr().String(), cancel, stopped
}

// waitHookAndServe 等关停钩子执行、Serve 返回，并断言钩子先于 Serve 返回。
func waitHookAndServe(t *testing.T, hookDone <-chan struct{}, stopped <-chan struct{}) time.Duration {
	t.Helper()
	start := time.Now()
	select {
	case <-hookDone:
	case <-stopped:
		t.Fatal("Serve 在关停钩子执行前返回")
	case <-time.After(25 * time.Second):
		t.Fatal("关停排空未在期限内完成")
	}
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("关停钩子执行后 Serve 未返回")
	}
	return time.Since(start)
}

// TestShutdownDrainCompletesBeforeHook 关停钩子必须在「关闭全部客户端连接 + 排空
// connWG」之后才执行，且走的是正常排空路径（远快于 deadline 兜底）。
func TestShutdownDrainCompletesBeforeHook(t *testing.T) {
	hookDone := make(chan struct{})
	var srv *Server
	hook := func(ctx context.Context, final FinalBatch) {
		srv.clientsMu.RLock()
		n := len(srv.clients)
		srv.clientsMu.RUnlock()
		if n != 0 {
			t.Errorf("关停钩子执行时仍有 %d 条已登记连接", n)
		}
		drained := make(chan struct{})
		go func() { srv.connWG.Wait(); close(drained) }()
		select {
		case <-drained:
		case <-time.After(time.Second):
			t.Error("关停钩子执行时连接协程尚未排空")
		}
		close(hookDone)
	}
	srv, _, cancel, stopped := startRelayForShutdown(t, nil, func(x *Server) { x.setShutdownHook(hook) })

	// 三条连接挂在读循环上（不发注册，让 serveConn 停在等输入）。
	for i := 0; i < 3; i++ {
		c, err := net.Dial("tcp", srv.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
	}
	waitFor(t, func() bool {
		srv.clientsMu.RLock()
		defer srv.clientsMu.RUnlock()
		return len(srv.clients) == 3
	}, "三条连接应全部登记")

	cancel()
	if d := waitHookAndServe(t, hookDone, stopped); d > 10*time.Second {
		t.Fatalf("排空耗时 %v，疑似走了 deadline 兜底而非正常排空", d)
	}
}

// TestShutdownStopsQUICBeforeHook 关停收尾必须先停 QUIC（关监听并等 accept 循环
// 退出）再进关停钩子：钩子执行时 QUIC 已不可连，accept 循环的 Add 已全部结束。
func TestShutdownStopsQUICBeforeHook(t *testing.T) {
	hookDone := make(chan struct{})
	var quicAddr string
	hook := func(ctx context.Context, final FinalBatch) {
		if err := dialQUICRawForTest(quicAddr); err == nil {
			t.Error("关停钩子执行时 QUIC 监听仍然可连")
		}
		close(hookDone)
	}
	dir := t.TempDir()
	cert, key := filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key")
	if err := crypto.GenerateSelfSignedCert(cert, key); err != nil {
		t.Fatal(err)
	}
	srv, _, cancel, stopped := startRelayForShutdown(t, func(cfg *Config) {
		cfg.QUICListenAddr = "127.0.0.1:0"
		cfg.UseTLS = true
		cfg.TLSCertFile = cert
		cfg.TLSKeyFile = key
	}, func(x *Server) { x.setShutdownHook(hook) })
	quicAddr = srv.QUICAddr().String()

	// cancel 前后台持续拨 QUIC 连接，让 accept 循环与接入协程真实在跑。
	stopDial := make(chan struct{})
	dialerDone := make(chan struct{})
	go func() {
		defer close(dialerDone)
		for {
			select {
			case <-stopDial:
				return
			default:
			}
			if err := dialQUICRawForTest(quicAddr); err != nil {
				// cancel 之后拨号会失败：降频轮询直到测试放行。
				time.Sleep(10 * time.Millisecond)
			}
		}
	}()

	cancel()
	waitHookAndServe(t, hookDone, stopped)
	close(stopDial)
	<-dialerDone
}

// TestShutdownDrainUnderConcurrentConns 关停与持续接入的新连接并发：Accept 循环退出、
// 排空、关停钩子的整条链在 -race 下无竞态与 WaitGroup misuse。
func TestShutdownDrainUnderConcurrentConns(t *testing.T) {
	hookDone := make(chan struct{})
	var srv *Server
	hook := func(ctx context.Context, final FinalBatch) {
		srv.clientsMu.RLock()
		n := len(srv.clients)
		srv.clientsMu.RUnlock()
		if n != 0 {
			t.Errorf("关停钩子执行时仍有 %d 条已登记连接", n)
		}
		drained := make(chan struct{})
		go func() { srv.connWG.Wait(); close(drained) }()
		select {
		case <-drained:
		case <-time.After(time.Second):
			t.Error("关停钩子执行时连接协程尚未排空")
		}
		close(hookDone)
	}
	srv, addr, cancel, stopped := startRelayForShutdown(t, nil, func(x *Server) { x.setShutdownHook(hook) })

	// 持续接入并保持连接，制造与排空并发的 Add/Done 流量；cancel 后统一关闭。
	var mu sync.Mutex
	var held []net.Conn
	stop := make(chan struct{})
	dialerDone := make(chan struct{})
	go func() {
		defer close(dialerDone)
		for {
			select {
			case <-stop:
				return
			default:
			}
			c, err := net.DialTimeout("tcp", addr, time.Second)
			if err != nil {
				// cancel 之后拨号会失败：降频轮询直到测试放行。
				time.Sleep(10 * time.Millisecond)
				continue
			}
			mu.Lock()
			held = append(held, c)
			mu.Unlock()
			time.Sleep(2 * time.Millisecond)
		}
	}()

	// 有在途连接时再触发关停，让排空有真实可等的协程。
	waitFor(t, func() bool {
		srv.clientsMu.RLock()
		defer srv.clientsMu.RUnlock()
		return len(srv.clients) >= 3
	}, "预热连接未登记")

	cancel()
	waitHookAndServe(t, hookDone, stopped)
	close(stop)
	<-dialerDone
	mu.Lock()
	for _, c := range held {
		c.Close()
	}
	mu.Unlock()
}

// TestShutdownDrainWithBlockedConns 被封连接的回 alert 协程也要被排空等住：这些连接
// 不在 clients 表里，只能靠 connWG 等它们退出（读 ClientHello 的 1 秒上限自然到期）。
func TestShutdownDrainWithBlockedConns(t *testing.T) {
	hookDone := make(chan struct{})
	var srv *Server
	hook := func(ctx context.Context, final FinalBatch) {
		if n := len(srv.blockedNotice); n != 0 {
			t.Errorf("关停钩子执行时仍有 %d 个回 alert 协程在途", n)
		}
		close(hookDone)
	}
	_, addr, cancel, stopped := startRelayForShutdown(t, func(cfg *Config) {
		cfg.UseTLS = true
		dir := t.TempDir()
		cfg.TLSCertFile = filepath.Join(dir, "server.crt")
		cfg.TLSKeyFile = filepath.Join(dir, "server.key")
		if err := crypto.GenerateSelfSignedCert(cfg.TLSCertFile, cfg.TLSKeyFile); err != nil {
			t.Fatal(err)
		}
		cfg.Blocklist = bannedLocalhost(t)
	}, func(x *Server) { srv = x; x.setShutdownHook(hook) })

	// 被封连接不发数据：回 alert 协程停在等 ClientHello（1 秒上限），稳定在途。
	var held []net.Conn
	t.Cleanup(func() {
		for _, c := range held {
			c.Close()
		}
	})
	for i := 0; i < 3; i++ {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	waitFor(t, func() bool { return len(srv.blockedNotice) == 3 }, "三个回 alert 协程应在途")

	cancel()
	if d := waitHookAndServe(t, hookDone, stopped); d > 10*time.Second {
		t.Fatalf("排空耗时 %v，疑似走了 deadline 兜底而非正常排空", d)
	}
}

// snapshotDirNames 返回目录下的文件名（排序后），用于关停前后对比。
func snapshotDirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names
}

// stableGoroutineCount 连续两次读到相同计数才算基线，避开临时尖峰；上限 2 秒。
func stableGoroutineCount(t *testing.T) int {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	last := runtime.NumGoroutine()
	for time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		n := runtime.NumGoroutine()
		if n == last {
			return n
		}
		last = n
	}
	return last
}

// TestShutdownNoLeftoverGoroutineOrNewFiles 未登记排空（默认状态）的关停与现在行为
// 相同：一轮完整的 share/help 转发后关停，goroutine 回到基线附近，状态目录里没有新
// 文件。
func TestShutdownNoLeftoverGoroutineOrNewFiles(t *testing.T) {
	dir := t.TempDir()
	srv, addr, cancel, stopped := startRelayForShutdown(t, func(cfg *Config) {
		cfg.StateDir = dir
	}, nil)

	// 一轮 share 注册 -> help 加入 -> 隧道帧转发。
	share := dialLine(t, addr, false)
	share.send(t, proto.MsgRegisterRequest, proto.RegisterRequest{ClientID: "cid-g1", Version: "v1.3.1", Host: "u@pc-linux x86_64"})
	m := share.recv(t)
	if m == nil || m.Type != proto.MsgRegisterResponse {
		t.Fatal("注册失败")
	}
	var reg proto.RegisterResponse
	if err := proto.DecodePayload(m, &reg); err != nil {
		t.Fatal(err)
	}
	help := dialLine(t, addr, false)
	help.send(t, proto.MsgJoinRequest, proto.JoinRequest{Code: reg.Code, Version: "v1.3.1"})
	m = help.recv(t)
	if m == nil || m.Type != proto.MsgJoinResponse {
		t.Fatal("加入失败")
	}
	share.send(t, proto.MsgTunnelData, map[string]string{"data": "x"})
	fwd := help.recv(t)
	if fwd == nil || fwd.Type != proto.MsgTunnelData {
		t.Fatal("隧道帧未转发到对端")
	}
	share.c.Close()
	help.c.Close()
	waitFor(t, func() bool {
		srv.clientsMu.RLock()
		defer srv.clientsMu.RUnlock()
		return len(srv.clients) == 0
	}, "转发结束后连接应全部退出")

	baseline := stableGoroutineCount(t)
	filesBefore := snapshotDirNames(t, dir)

	cancel()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Serve 未在取消后返回")
	}

	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > baseline+2 {
		if time.Now().After(deadline) {
			t.Fatalf("关停后残留 goroutine：基线 %d，仍剩 %d", baseline, runtime.NumGoroutine())
		}
		time.Sleep(10 * time.Millisecond)
	}
	filesAfter := snapshotDirNames(t, dir)
	if !reflect.DeepEqual(filesBefore, filesAfter) {
		t.Fatalf("关停后状态目录内容变化: %v -> %v", filesBefore, filesAfter)
	}
}
