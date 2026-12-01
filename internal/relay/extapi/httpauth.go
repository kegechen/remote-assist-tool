package extapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/remote-assist/tool/pkg/relayext"
)

// 扩展接口的鉴权中间件（方案 §4.1）。每个请求按顺序：
//
//  1. 带 Origin 或 Sec-Fetch-Site 头 → 403 forbidden（纵深防御：浏览器本来也算不出签名）。
//  2. 取一次密钥快照；从未读到有效密钥 → 401 unauthorized。
//  3. 读请求体：读之前用 ResponseController 设读期限（BodyReadTimeout），读完立即清掉——
//     不设服务器级 ReadTimeout，否则处理器读完请求体后 net/http 的后台读到点会取消
//     r.Context()，挂起的长轮询被提前打断。请求体超过 MaxBodyBytes → 413。
//  4. relayext.VerifyRequest：格式 → 时间窗 → 签名（常数时间）→ boot（只有 GET /v1/info
//     允许 boot=-）。签名不对一律 401 unauthorized、不区分原因；签名对但 boot 不对 →
//     401 boot_mismatch。
//  5. nonce 未在保留期内出现过（只有前面全部通过才记入）；重放 → 401 unauthorized，
//     记满 → 503 unavailable。
//
// 签名校验通过之后的所有响应（含 boot_mismatch、重放、记满与处理器返回的错误）都带
// X-Rat-Ext-Sig，与校验用同一份密钥快照；签名没通过的响应（以及 403、413）不签：
// 这时请求不可信，nonce 也不一定合法。

// 鉴权与请求体的默认值。
const (
	// DefaultNonceCapacity 是 nonce 保留的条数上限；满了返回 503。
	DefaultNonceCapacity = 100000
	// DefaultBodyReadTimeout 是读请求体的期限：慢发请求体不能长期占住连接。
	DefaultBodyReadTimeout = 10 * time.Second
	// DefaultMaxBodyBytes 是请求体的字节上限。
	DefaultMaxBodyBytes = 64 << 10
)

// 鉴权失败的固定文本。
const (
	msgUnauthorized    = "unauthorized"
	msgBootMismatch    = "boot mismatch"
	msgForbidden       = "browser requests are not allowed"
	msgNonceFull       = "too many requests"
	msgBodyTooLarge    = "request body too large"
	msgInvalidBody     = "invalid request body"
	headerOrigin       = "Origin"
	headerFetchSite    = "Sec-Fetch-Site"
	contentTypeJSON    = "application/json"
	headerCacheControl = "Cache-Control"
)

// authOptions 是鉴权中间件的配置。零值字段取默认值。
type authOptions struct {
	Keys            *keyStore
	BootID          string
	Clock           func() time.Time // 墙钟：时间窗与 nonce 保留的判断基准；nil = time.Now
	MaxClockSkew    time.Duration    // ≤0 = relayext.DefaultMaxClockSkew
	NonceRetention  time.Duration    // ≤0 = relayext.DefaultNonceRetention
	NonceCapacity   int              // ≤0 = DefaultNonceCapacity
	BodyReadTimeout time.Duration    // ≤0 = DefaultBodyReadTimeout
	MaxBodyBytes    int64            // ≤0 = DefaultMaxBodyBytes
}

// authenticator 是鉴权中间件。
type authenticator struct {
	opt    authOptions
	nonces *nonceCache
}

func newAuthenticator(opt authOptions) *authenticator {
	if opt.Clock == nil {
		opt.Clock = time.Now
	}
	if opt.MaxClockSkew <= 0 {
		opt.MaxClockSkew = relayext.DefaultMaxClockSkew
	}
	if opt.NonceRetention <= 0 {
		opt.NonceRetention = relayext.DefaultNonceRetention
	}
	if opt.NonceCapacity <= 0 {
		opt.NonceCapacity = DefaultNonceCapacity
	}
	if opt.BodyReadTimeout <= 0 {
		opt.BodyReadTimeout = DefaultBodyReadTimeout
	}
	if opt.MaxBodyBytes <= 0 {
		opt.MaxBodyBytes = DefaultMaxBodyBytes
	}
	return &authenticator{opt: opt, nonces: newNonceCache(opt.NonceRetention, opt.NonceCapacity)}
}

// wrap 返回经过鉴权的处理器：next 只在鉴权全部通过后调用，它的响应被缓冲、签名后写出；
// next 看到的 r.Body 是已读入内存的请求体。
func (a *authenticator) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(headerOrigin) != "" || r.Header.Get(headerFetchSite) != "" {
			writeError(w, http.StatusForbidden, relayext.CodeForbidden, msgForbidden)
			return
		}
		key, ok := a.opt.Keys.snapshot() // 一次请求只取一次：校验与响应签名用同一份
		if !ok {
			writeError(w, http.StatusUnauthorized, relayext.CodeUnauthorized, msgUnauthorized)
			return
		}
		body, err := a.readBody(w, r)
		if err != nil {
			var mbe *http.MaxBytesError
			if errors.As(err, &mbe) {
				writeError(w, http.StatusRequestEntityTooLarge, relayext.CodeInvalidArgument, msgBodyTooLarge)
			} else {
				writeError(w, http.StatusBadRequest, relayext.CodeInvalidArgument, msgInvalidBody)
			}
			return
		}

		headers := r.Header.Values(relayext.HeaderAuthorization)
		header := ""
		if len(headers) == 1 {
			header = headers[0]
		}
		now := a.opt.Clock()
		auth, err := relayext.VerifyRequest(key, header, r.Method, r.RequestURI, body, relayext.VerifyOptions{
			Now:          now,
			MaxClockSkew: a.opt.MaxClockSkew,
			BootID:       a.opt.BootID,
			AllowNoBoot:  r.Method == http.MethodGet && r.URL.Path == relayext.PathInfo,
		})
		sw := newSignedWriter()
		switch {
		case errors.Is(err, relayext.ErrAuthBoot):
			writeError(sw, http.StatusUnauthorized, relayext.CodeBootMismatch, msgBootMismatch)
		case err != nil:
			writeError(w, http.StatusUnauthorized, relayext.CodeUnauthorized, msgUnauthorized)
			return
		default:
			switch a.nonces.add(auth.Nonce, now) {
			case errNonceReplay:
				writeError(sw, http.StatusUnauthorized, relayext.CodeUnauthorized, msgUnauthorized)
			case errNonceFull:
				writeError(sw, http.StatusServiceUnavailable, relayext.CodeUnavailable, msgNonceFull)
			default:
				r.Body = io.NopCloser(bytes.NewReader(body))
				next.ServeHTTP(sw, r)
			}
		}
		sw.flush(w, key, auth.Nonce)
	})
}

// readBody 在读期限内读完请求体（上限 MaxBodyBytes），读完清掉读期限。读失败（超时、
// 超限、连接出错）时保留期限：之后 net/http 丢弃剩余请求体的读会立即失败、连接随响应
// 关闭，而不是无期限地等慢发的剩余部分。设置期限失败（底层连接不支持，如进程内测试）
// 时照常读。
func (a *authenticator) readBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(a.opt.BodyReadTimeout))
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, a.opt.MaxBodyBytes))
	if err != nil {
		return nil, err
	}
	_ = rc.SetReadDeadline(time.Time{})
	return body, nil
}

// signedWriter 缓冲处理器的响应，写出时补上响应签名。
type signedWriter struct {
	header http.Header
	status int
	buf    bytes.Buffer
}

func newSignedWriter() *signedWriter { return &signedWriter{header: make(http.Header)} }

func (w *signedWriter) Header() http.Header { return w.header }

func (w *signedWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *signedWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.buf.Write(p)
}

// flush 签名并写出缓冲的响应。
func (w *signedWriter) flush(dst http.ResponseWriter, key relayext.Key, nonce string) {
	status := w.status
	if status == 0 {
		status = http.StatusOK
	}
	body := w.buf.Bytes()
	h := dst.Header()
	for k, v := range w.header {
		h[k] = v
	}
	sig, err := relayext.SignResponse(key, nonce, status, body)
	if err != nil {
		// 只有状态码非法这类程序缺陷才会走到这里：不签名的响应客户端会按身份校验失败处理。
		log.Printf("ext api: sign response: %v", err)
	} else {
		h.Set(relayext.HeaderResponseSig, sig)
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	dst.WriteHeader(status)
	_, _ = dst.Write(body)
}

// writeJSON 写一个 JSON 响应。
func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		log.Printf("ext api: encode response: %v", err)
		status = http.StatusInternalServerError
		b, _ = json.Marshal(relayext.ErrorResponse{Error: "internal error", Code: relayext.CodeInternal})
	}
	b = append(b, '\n')
	h := w.Header()
	h.Set("Content-Type", contentTypeJSON)
	h.Set(headerCacheControl, "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// writeError 写一个 {"error","code"} 错误响应。
func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, relayext.ErrorResponse{Error: msg, Code: code})
}

// ---- nonce 保留 ----

var (
	errNonceReplay = errors.New("nonce replayed")
	errNonceFull   = errors.New("nonce capacity exceeded")
)

// nonceCache 记住保留期内见过的 nonce。按记入顺序排队，惰性清理过期的（每次 add 时从队头
// 清）；队列与映射都以容量为上限。
type nonceCache struct {
	mu        sync.Mutex
	retention time.Duration
	capacity  int
	seen      map[string]time.Time
	order     []nonceEntry
}

type nonceEntry struct {
	nonce string
	at    time.Time
}

func newNonceCache(retention time.Duration, capacity int) *nonceCache {
	return &nonceCache{retention: retention, capacity: capacity, seen: make(map[string]time.Time)}
}

// add 记入一个 nonce。保留期内见过 → errNonceReplay；已记满 → errNonceFull（都不记入）。
func (c *nonceCache) add(nonce string, now time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pruneLocked(now)
	if _, ok := c.seen[nonce]; ok {
		return errNonceReplay
	}
	if len(c.seen) >= c.capacity {
		return errNonceFull
	}
	c.seen[nonce] = now
	c.order = append(c.order, nonceEntry{nonce: nonce, at: now})
	return nil
}

// pruneLocked 从队头清掉超过保留期的条目。时钟回拨时队列可能不严格有序，只会让少数条目
// 多留一会儿（偏保守）。调用方持有 c.mu。
func (c *nonceCache) pruneLocked(now time.Time) {
	i := 0
	for ; i < len(c.order); i++ {
		e := c.order[i]
		if now.Sub(e.at) <= c.retention {
			break
		}
		if at, ok := c.seen[e.nonce]; ok && at.Equal(e.at) {
			delete(c.seen, e.nonce)
		}
	}
	if i > 0 {
		clear(c.order[:i])
		if i == len(c.order) {
			c.order = c.order[:0]
		} else {
			c.order = c.order[i:]
		}
	}
}
