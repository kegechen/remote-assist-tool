package extapi

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/remote-assist/tool/pkg/relayext"
)

// okHandler 是 HTTP 服务测试用的内层处理器：一律 200 {"ok":true}。
var okHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
})

// freeLoopbackAddr 返回一个此刻空闲的 loopback 地址。
func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// occupy 占住一个 loopback 端口，返回地址与释放函数。
func occupy(t *testing.T) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	var once bool
	release := func() {
		if !once {
			once = true
			_ = ln.Close()
		}
	}
	t.Cleanup(release)
	return ln.Addr().String(), release
}

// startTestHTTP 启动 HTTP 服务并在测试结束时关闭。
func startTestHTTP(t *testing.T, ctx context.Context, opt httpOptions) *httpServer {
	t.Helper()
	h := newHTTPServer(opt)
	h.start(ctx)
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = h.close(cctx)
	})
	return h
}

// rawGet 在一条已建立的连接上发一个 GET，返回响应（读完响应体）。
func rawGet(t *testing.T, c net.Conn, path string) *http.Response {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c, "GET "+path+" HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n"); err != nil {
		t.Fatalf("write request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp
}

// TestHTTPServerTransportDefaults 传输参数取方案 §4.1 的默认值；不设服务器级 ReadTimeout。
func TestHTTPServerTransportDefaults(t *testing.T) {
	h := newHTTPServer(httpOptions{Addr: "127.0.0.1:1", Handler: okHandler})
	if h.srv.ReadHeaderTimeout != 5*time.Second {
		t.Errorf("ReadHeaderTimeout = %v，应为 5s", h.srv.ReadHeaderTimeout)
	}
	if h.srv.WriteTimeout != 45*time.Second {
		t.Errorf("WriteTimeout = %v，应为 45s", h.srv.WriteTimeout)
	}
	if h.srv.IdleTimeout != 60*time.Second {
		t.Errorf("IdleTimeout = %v，应为 60s", h.srv.IdleTimeout)
	}
	if h.srv.ReadTimeout != 0 {
		t.Errorf("ReadTimeout = %v，不应设置（会打断长轮询）", h.srv.ReadTimeout)
	}
	if h.opt.MaxConns != 32 {
		t.Errorf("MaxConns = %d，应为 32", h.opt.MaxConns)
	}
	if h.opt.RetryInitial != 10*time.Second || h.opt.RetryMax != 60*time.Second {
		t.Errorf("端口重试 = %v→%v，应为 10s→60s", h.opt.RetryInitial, h.opt.RetryMax)
	}
}

// TestHTTPServerServesAndCloses 在 loopback 上服务；close 之后不再接受连接。
func TestHTTPServerServesAndCloses(t *testing.T) {
	addr := freeLoopbackAddr(t)
	h := newHTTPServer(httpOptions{Addr: addr, Handler: okHandler})
	h.start(context.Background())
	if h.Addr() == nil || h.Addr().String() != addr {
		t.Fatalf("Addr = %v，应为 %s", h.Addr(), addr)
	}
	resp, err := http.Get("http://" + addr + "/v1/info")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
	if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		_ = c.Close()
		t.Fatal("close 之后仍能连上")
	}
}

// TestHTTPServerStartCtxDoesNotStopServing 已经起来的服务不受 start 的 ctx 影响（关停第 1 步
// 取消 ctx 后仍要服务到第 6 步）。
func TestHTTPServerStartCtxDoesNotStopServing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	h := startTestHTTP(t, ctx, httpOptions{Addr: freeLoopbackAddr(t), Handler: okHandler})
	cancel()
	time.Sleep(20 * time.Millisecond)
	resp, err := http.Get("http://" + h.Addr().String() + "/v1/info")
	if err != nil {
		t.Fatalf("ctx 取消后 GET: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}

// TestHTTPServerConnLimit 超出连接上限的连接上的请求返回 503 unavailable 并关闭连接；
// 有连接断开后新连接恢复正常。
func TestHTTPServerConnLimit(t *testing.T) {
	h := startTestHTTP(t, context.Background(), httpOptions{
		Addr:              freeLoopbackAddr(t),
		Handler:           rejectOverflow(okHandler),
		MaxConns:          2,
		ReadHeaderTimeout: 30 * time.Second,
	})
	addr := h.Addr().String()
	dial := func() net.Conn {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	c1, c2 := dial(), dial()
	waitFor(t, func() bool { return h.conns.Load() == 2 }, "两条连接都应被接受")
	if resp := rawGet(t, c1, "/v1/status"); resp.StatusCode != http.StatusOK {
		t.Fatalf("上限以内的连接 status = %d，应为 200", resp.StatusCode)
	}

	c3 := dial()
	resp := rawGet(t, c3, "/v1/status")
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("超出上限的连接 status = %d，应为 503", resp.StatusCode)
	}
	if !resp.Close {
		t.Fatal("超出上限的连接响应后应关闭（Connection: close）")
	}
	_ = c3.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := c3.Read(make([]byte, 1)); err == nil {
		t.Fatal("超出上限的连接应被服务端关闭")
	}
	waitFor(t, func() bool { return h.conns.Load() == 2 }, "超出上限的连接关闭后计数应回落")

	_ = c2.Close()
	waitFor(t, func() bool { return h.conns.Load() == 1 }, "断开一条后计数应回落")
	c4 := dial()
	if resp := rawGet(t, c4, "/v1/status"); resp.StatusCode != http.StatusOK {
		t.Fatalf("有空位后新连接 status = %d，应为 200", resp.StatusCode)
	}
}

// TestRejectOverflowBody 503 的响应体是 {"error","code":"unavailable"}。
func TestRejectOverflowBody(t *testing.T) {
	h := startTestHTTP(t, context.Background(), httpOptions{
		Addr: freeLoopbackAddr(t), Handler: rejectOverflow(okHandler), MaxConns: 1, ReadHeaderTimeout: 30 * time.Second,
	})
	hold, err := net.Dial("tcp", h.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer hold.Close()
	waitFor(t, func() bool { return h.conns.Load() == 1 }, "第一条连接应被接受")
	resp, err := http.Get("http://" + h.Addr().String() + "/v1/status")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable ||
		!strings.Contains(string(body), `"code":"`+relayext.CodeUnavailable+`"`) {
		t.Fatalf("status=%d body=%s，应为 503 unavailable", resp.StatusCode, body)
	}
}

// TestNextRetryDelay 端口重试间隔：10 秒起每次翻倍，封顶 60 秒。
func TestNextRetryDelay(t *testing.T) {
	d := DefaultListenRetry
	var got []time.Duration
	for i := 0; i < 5; i++ {
		got = append(got, d)
		d = nextRetryDelay(d, DefaultListenRetryMax)
	}
	want := []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, 60 * time.Second, 60 * time.Second}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("重试间隔 = %v，应为 %v", got, want)
		}
	}
}

// TestHTTPServerRetriesBusyPort 端口被占时不致命：后台重试，同一个错误只记一条日志；端口
// 空出来后接上并记一条成功日志。
func TestHTTPServerRetriesBusyPort(t *testing.T) {
	logs := captureLog(t)
	addr, release := occupy(t)
	h := startTestHTTP(t, context.Background(), httpOptions{
		Addr: addr, Handler: okHandler, RetryInitial: 5 * time.Millisecond, RetryMax: 20 * time.Millisecond,
	})
	if h.Addr() != nil {
		t.Fatal("端口被占时不应已在监听")
	}
	time.Sleep(100 * time.Millisecond) // 至少重试几轮
	if h.Addr() != nil {
		t.Fatal("端口仍被占，不应在监听")
	}
	if n := logs.count("retrying in background"); n != 1 {
		t.Fatalf("首次失败应记 1 条日志，得到 %d 条：\n%s", n, logs)
	}
	if n := logs.count("still failing"); n != 0 {
		t.Fatalf("同一个错误不应重复记日志，得到 %d 条：\n%s", n, logs)
	}

	release()
	waitFor(t, func() bool { return h.Addr() != nil }, "端口空出来后应接上")
	resp, err := http.Get("http://" + addr + "/v1/info")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if n := logs.count("ext api listening on " + addr); n != 1 {
		t.Fatalf("接上后应记 1 条成功日志，得到 %d 条：\n%s", n, logs)
	}
}

// TestHTTPServerRetryStopsWithCtx start 的 ctx 取消（关停第 1 步）后重试停止：之后端口
// 空出来也不再接上；close 不等重试间隔。
func TestHTTPServerRetryStopsWithCtx(t *testing.T) {
	logs := captureLog(t)
	addr, release := occupy(t)
	ctx, cancel := context.WithCancel(context.Background())
	h := newHTTPServer(httpOptions{Addr: addr, Handler: okHandler, RetryInitial: time.Hour, RetryMax: time.Hour})
	h.start(ctx)
	cancel()
	waitFor(t, func() bool { return logs.count("stopped retrying") == 1 }, "ctx 取消后重试应停止并记日志")
	release()
	time.Sleep(30 * time.Millisecond)
	if h.Addr() != nil {
		t.Fatal("重试停止后不应再接上")
	}
	cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer ccancel()
	start := time.Now()
	if err := h.close(cctx); err != nil {
		t.Fatalf("close: %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("close 用了 %v", time.Since(start))
	}
}

// TestHTTPServerCloseStopsRetry 重试中直接 close：重试 goroutine 退出，之后不再接上。
func TestHTTPServerCloseStopsRetry(t *testing.T) {
	addr, release := occupy(t)
	h := newHTTPServer(httpOptions{Addr: addr, Handler: okHandler, RetryInitial: 5 * time.Millisecond, RetryMax: 5 * time.Millisecond})
	h.start(context.Background())
	time.Sleep(20 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
	release()
	time.Sleep(30 * time.Millisecond)
	if h.Addr() != nil {
		t.Fatal("close 之后不应再接上")
	}
	if c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
		_ = c.Close()
		t.Fatal("close 之后端口不应有人监听")
	}
}
