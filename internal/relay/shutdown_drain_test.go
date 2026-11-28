package relay

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/remote-assist/tool/internal/crypto"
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

	// 关停：返回仍在会话中的客户端连接。
	clients := srv.sessions.Shutdown()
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
