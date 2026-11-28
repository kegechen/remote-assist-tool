package extapi

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/remote-assist/tool/pkg/relayext"
)

// 扩展接口的 HTTP 服务（方案 §4.1 传输）：HTTP/1.1 明文，只监听 loopback。
//
//   - ReadHeaderTimeout 5s、WriteTimeout 45s（长轮询最长 30s）、IdleTimeout 60s。不设
//     服务器级 ReadTimeout：读请求体的期限由鉴权中间件逐请求设置并清除（httpauth.go），
//     否则 net/http 的后台读到点会取消 r.Context()，打断挂起的长轮询。
//   - 并发连接上限 MaxConns（默认 32）：超出上限的连接照常接受，但其上的请求一律 503
//     unavailable，响应后关闭连接。rejectOverflow 放在鉴权之内，签名对的请求拿到的 503
//     同样带响应签名，消费方按「暂时不可用」处理，不会误判成身份校验失败。
//   - 监听失败（端口被占）不致命：记日志后在后台重试，RetryInitial（默认 10 秒）起每次
//     翻倍、最长 RetryMax（默认 60 秒）；首次失败、错误变化、接上、停止重试各记一条日志。
//     重试用独立的 retryCtx（由 start 的 ctx 派生）：relay 关停第 1 步取消 ctx 时随之停止。
//     已经起来的服务不受 ctx 影响，一直服务到 close（关停第 6 步）。

// HTTP 服务的默认值。
const (
	DefaultReadHeaderTimeout = 5 * time.Second
	DefaultWriteTimeout      = 45 * time.Second
	DefaultIdleTimeout       = 60 * time.Second
	// DefaultMaxConns 是并发连接上限：超出的连接上的请求返回 503 并关闭连接。
	DefaultMaxConns = 32
	// DefaultListenRetry / DefaultListenRetryMax 是端口被占时后台重试的起始间隔与上限。
	DefaultListenRetry    = 10 * time.Second
	DefaultListenRetryMax = 60 * time.Second
)

const msgTooManyConns = "too many connections"

// httpOptions 是 HTTP 服务的配置。零值字段取默认值。
type httpOptions struct {
	Addr              string       // 监听地址（loopback 字面量 + 端口）
	Handler           http.Handler // 完整的处理链（鉴权 + 路由）
	ReadHeaderTimeout time.Duration
	WriteTimeout      time.Duration
	IdleTimeout       time.Duration
	MaxConns          int
	RetryInitial      time.Duration
	RetryMax          time.Duration
}

func (o httpOptions) normalized() httpOptions {
	if o.ReadHeaderTimeout <= 0 {
		o.ReadHeaderTimeout = DefaultReadHeaderTimeout
	}
	if o.WriteTimeout <= 0 {
		o.WriteTimeout = DefaultWriteTimeout
	}
	if o.IdleTimeout <= 0 {
		o.IdleTimeout = DefaultIdleTimeout
	}
	if o.MaxConns <= 0 {
		o.MaxConns = DefaultMaxConns
	}
	if o.RetryInitial <= 0 {
		o.RetryInitial = DefaultListenRetry
	}
	if o.RetryMax <= 0 {
		o.RetryMax = DefaultListenRetryMax
	}
	if o.RetryMax < o.RetryInitial {
		o.RetryMax = o.RetryInitial
	}
	return o
}

// httpServer 是扩展接口的 HTTP 服务：监听（含端口重试）、连接计数与关闭。
type httpServer struct {
	opt   httpOptions
	srv   *http.Server
	conns atomic.Int64 // 当前打开的连接数（含超出上限的）

	mu     sync.Mutex
	addr   net.Addr           // 已监听的地址；还没接上时为 nil
	closed bool               // close 已开始：之后接上的监听立即关闭
	cancel context.CancelFunc // 停止端口重试
	wg     sync.WaitGroup     // 重试与 Serve goroutine
}

// overflowKey 是连接上下文里「这条连接超出了连接上限」的标记。
type overflowKey struct{}

func newHTTPServer(opt httpOptions) *httpServer {
	opt = opt.normalized()
	h := &httpServer{opt: opt}
	h.srv = &http.Server{
		Handler:           http.HandlerFunc(h.serveHTTP),
		ReadHeaderTimeout: opt.ReadHeaderTimeout,
		WriteTimeout:      opt.WriteTimeout,
		IdleTimeout:       opt.IdleTimeout,
		ConnContext:       h.connContext,
		ConnState:         h.connState,
	}
	return h
}

// connContext 在接受连接时计数，超出上限的连接在上下文里打上标记。
func (h *httpServer) connContext(ctx context.Context, _ net.Conn) context.Context {
	n := h.conns.Add(1)
	return context.WithValue(ctx, overflowKey{}, n > int64(h.opt.MaxConns))
}

// connState 在连接关闭时回落计数（每条连接恰好一次 StateClosed，被接管时是 StateHijacked）。
func (h *httpServer) connState(_ net.Conn, st http.ConnState) {
	if st == http.StateClosed || st == http.StateHijacked {
		h.conns.Add(-1)
	}
}

// serveHTTP 是服务的入口：超出连接上限的连接响应后关闭（不论鉴权结果），再交给处理链。
func (h *httpServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if overflowed(r) {
		w.Header().Set("Connection", "close")
	}
	h.opt.Handler.ServeHTTP(w, r)
}

func overflowed(r *http.Request) bool {
	v, _ := r.Context().Value(overflowKey{}).(bool)
	return v
}

// rejectOverflow 让超出连接上限的连接上的请求返回 503 unavailable。放在鉴权之内，响应
// 照常签名。
func rejectOverflow(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if overflowed(r) {
			writeError(w, http.StatusServiceUnavailable, relayext.CodeUnavailable, msgTooManyConns)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// start 开始监听：成功就开始服务；失败（端口被占等）记日志后在后台重试，直到接上、
// ctx 结束或 close。不阻塞。
func (h *httpServer) start(ctx context.Context) {
	ln, err := net.Listen("tcp", h.opt.Addr)
	if err == nil {
		h.serve(ln)
		return
	}
	log.Printf("ext api: listen on %s failed, retrying in background: %v", h.opt.Addr, err)
	retryCtx, cancel := context.WithCancel(ctx)
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		cancel()
		return
	}
	h.cancel = cancel
	h.wg.Add(1)
	h.mu.Unlock()
	go h.retry(retryCtx, err)
}

// nextRetryDelay 返回下一次重试的间隔：翻倍，封顶 max。
func nextRetryDelay(d, max time.Duration) time.Duration {
	d *= 2
	if d > max {
		d = max
	}
	return d
}

// retry 是端口重试 goroutine。
func (h *httpServer) retry(ctx context.Context, last error) {
	defer h.wg.Done()
	delay := h.opt.RetryInitial
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			log.Printf("ext api: stopped retrying listen on %s", h.opt.Addr)
			return
		case <-timer.C:
		}
		if ctx.Err() != nil {
			continue // 与到点同时被取消：按取消处理
		}
		ln, err := net.Listen("tcp", h.opt.Addr)
		if err == nil {
			h.serve(ln)
			return
		}
		if err.Error() != last.Error() {
			log.Printf("ext api: listen on %s still failing: %v", h.opt.Addr, err)
			last = err
		}
		delay = nextRetryDelay(delay, h.opt.RetryMax)
		timer.Reset(delay)
	}
}

// serve 在已建立的监听上开始服务；close 已开始时直接关掉监听。
func (h *httpServer) serve(ln net.Listener) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		_ = ln.Close()
		return
	}
	h.addr = ln.Addr()
	log.Printf("ext api listening on %s", ln.Addr())
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		if err := h.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("ext api: serve on %s stopped: %v", ln.Addr(), err)
		}
	}()
}

// Addr 返回已监听的地址；还没接上（端口重试中）时为 nil。
func (h *httpServer) Addr() net.Addr {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.addr
}

// close 停止端口重试、关闭服务（关停第 6 步）：先等在途请求在 ctx 之内做完，到期则强制
// 关闭所有连接；返回前重试与 Serve goroutine 都已退出。重复调用无害。
func (h *httpServer) close(ctx context.Context) error {
	h.mu.Lock()
	h.closed = true
	cancel := h.cancel
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	err := h.srv.Shutdown(ctx)
	if err != nil {
		_ = h.srv.Close()
	}
	h.wg.Wait()
	return err
}
