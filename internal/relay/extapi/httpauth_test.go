package extapi

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/remote-assist/tool/pkg/relayext"
)

const testBootID = "0123456789abcdef0123456789abcdef"

// authFixture 是鉴权中间件的测试环境：密钥文件、假时钟、可替换的内层处理器。
type authFixture struct {
	t     *testing.T
	key   relayext.Key
	path  string
	clock *fakeClock
	keys  *keyStore
	auth  *authenticator
	inner http.Handler
	seen  []byte // 内层处理器看到的请求体
}

func newAuthFixture(t *testing.T, mutate func(*authOptions)) *authFixture {
	t.Helper()
	f := &authFixture{t: t, key: mustKey(t), clock: newFakeClock()}
	f.path = filepath.Join(t.TempDir(), "ext-api.key")
	writeKeyFile(t, f.path, relayext.EncodeKeyFile(f.key))
	f.keys = newKeyStore(f.path, f.clock.Now, DefaultKeyReload)
	opts := authOptions{
		Keys:   f.keys,
		BootID: testBootID,
		Clock:  f.clock.Now,
	}
	if mutate != nil {
		mutate(&opts)
	}
	f.auth = newAuthenticator(opts)
	f.inner = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.seen, _ = io.ReadAll(r.Body)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "path": r.URL.Path})
	})
	return f
}

func (f *authFixture) handler() http.Handler {
	return f.auth.wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.inner.ServeHTTP(w, r)
	}))
}

// sign 给请求签名并写入 Authorization 头，返回使用的 nonce。
func (f *authFixture) sign(r *http.Request, key relayext.Key, body []byte, boot string, at time.Time) string {
	f.t.Helper()
	a, err := relayext.SignRequest(key, r.Method, r.URL.RequestURI(), body, boot, at)
	if err != nil {
		f.t.Fatalf("sign: %v", err)
	}
	r.Header.Set(relayext.HeaderAuthorization, a.Header())
	return a.Nonce
}

// do 构造、签名并在进程内执行一个请求。
func (f *authFixture) do(method, uri string, body []byte, boot string) (*httptest.ResponseRecorder, string) {
	f.t.Helper()
	r := httptest.NewRequest(method, uri, bytes.NewReader(body))
	nonce := f.sign(r, f.key, body, boot, f.clock.Now())
	w := httptest.NewRecorder()
	f.handler().ServeHTTP(w, r)
	return w, nonce
}

func errorOf(t *testing.T, w *httptest.ResponseRecorder) relayext.ErrorResponse {
	t.Helper()
	var e relayext.ErrorResponse
	if err := json.Unmarshal(w.Body.Bytes(), &e); err != nil {
		t.Fatalf("decode error body %q: %v", w.Body.String(), err)
	}
	return e
}

// verifySigned 校验响应签名。
func verifySigned(t *testing.T, key relayext.Key, nonce string, w *httptest.ResponseRecorder) {
	t.Helper()
	sig := w.Header().Get(relayext.HeaderResponseSig)
	if err := relayext.VerifyResponse(key, nonce, w.Code, w.Body.Bytes(), sig); err != nil {
		t.Fatalf("响应签名校验失败（status=%d）: %v", w.Code, err)
	}
}

// TestAuthAcceptsSignedRequestAndSignsResponse 签名正确的请求到达内层处理器（请求体原样），
// 响应带可校验的签名。
func TestAuthAcceptsSignedRequestAndSignsResponse(t *testing.T) {
	f := newAuthFixture(t, nil)
	body := []byte(`{"gen":7}`)
	w, nonce := f.do(http.MethodPost, "/v1/joins/resume?x=1", body, testBootID)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d，应为 200: %s", w.Code, w.Body.String())
	}
	if !bytes.Equal(f.seen, body) {
		t.Fatalf("内层处理器看到的请求体 = %q，应为 %q", f.seen, body)
	}
	verifySigned(t, f.key, nonce, w)
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type = %q", ct)
	}
}

// TestAuthRejectsBadSignaturesUniformly 缺头、格式错、签名错、密钥错、请求体或 URI 被改、
// 重复的 Authorization 头：一律 401 unauthorized，响应体完全相同，不带响应签名。
func TestAuthRejectsBadSignaturesUniformly(t *testing.T) {
	f := newAuthFixture(t, nil)
	other := mustKey(t)
	now := f.clock.Now()
	cases := map[string]func() *http.Request{
		"missing": func() *http.Request {
			return httptest.NewRequest(http.MethodGet, "/v1/status", nil)
		},
		"malformed": func() *http.Request {
			r := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
			r.Header.Set(relayext.HeaderAuthorization, "Bearer abc")
			return r
		},
		"wrong key": func() *http.Request {
			r := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
			f.sign(r, other, nil, testBootID, now)
			return r
		},
		"tampered body": func() *http.Request {
			r := httptest.NewRequest(http.MethodPost, "/v1/joins/resume", strings.NewReader(`{"gen":9}`))
			f.sign(r, f.key, []byte(`{"gen":1}`), testBootID, now)
			return r
		},
		"tampered uri": func() *http.Request {
			r := httptest.NewRequest(http.MethodGet, "/v1/sessions?away=1", nil)
			a, _ := relayext.SignRequest(f.key, http.MethodGet, "/v1/sessions", nil, testBootID, now)
			r.Header.Set(relayext.HeaderAuthorization, a.Header())
			return r
		},
		"tampered method": func() *http.Request {
			r := httptest.NewRequest(http.MethodPost, "/v1/status", nil)
			a, _ := relayext.SignRequest(f.key, http.MethodGet, "/v1/status", nil, testBootID, now)
			r.Header.Set(relayext.HeaderAuthorization, a.Header())
			return r
		},
		"two headers": func() *http.Request {
			r := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
			f.sign(r, f.key, nil, testBootID, now)
			r.Header.Add(relayext.HeaderAuthorization, r.Header.Get(relayext.HeaderAuthorization))
			return r
		},
	}
	var first []byte
	for name, build := range cases {
		w := httptest.NewRecorder()
		f.handler().ServeHTTP(w, build())
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s: status = %d，应为 401", name, w.Code)
		}
		if e := errorOf(t, w); e.Code != relayext.CodeUnauthorized || e.Error != "unauthorized" {
			t.Fatalf("%s: 错误 = %+v", name, e)
		}
		if w.Header().Get(relayext.HeaderResponseSig) != "" {
			t.Fatalf("%s: 签名没通过的响应不应带签名", name)
		}
		if first == nil {
			first = w.Body.Bytes()
		} else if !bytes.Equal(first, w.Body.Bytes()) {
			t.Fatalf("%s: 不同原因的 401 响应体应完全相同：%q vs %q", name, first, w.Body.Bytes())
		}
	}
}

// TestAuthClockWindow 时间戳与墙钟偏差超过 30 秒（两个方向）拒绝，窗口内接受。
func TestAuthClockWindow(t *testing.T) {
	f := newAuthFixture(t, nil)
	for _, c := range []struct {
		name   string
		offset time.Duration
		want   int
	}{
		{"past ok", -29 * time.Second, http.StatusOK},
		{"future ok", 29 * time.Second, http.StatusOK},
		{"too old", -31 * time.Second, http.StatusUnauthorized},
		{"too new", 31 * time.Second, http.StatusUnauthorized},
	} {
		r := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
		f.sign(r, f.key, nil, testBootID, f.clock.Now().Add(c.offset))
		w := httptest.NewRecorder()
		f.handler().ServeHTTP(w, r)
		if w.Code != c.want {
			t.Fatalf("%s: status = %d，应为 %d", c.name, w.Code, c.want)
		}
	}
}

// TestAuthBootBinding boot 不是当前 boot_id 返回 401 boot_mismatch（响应已签名）；boot=-
// 只有 GET /v1/info 接受。
func TestAuthBootBinding(t *testing.T) {
	f := newAuthFixture(t, nil)
	w, nonce := f.do(http.MethodGet, "/v1/status", nil, "ffffffffffffffffffffffffffffffff")
	if w.Code != http.StatusUnauthorized || errorOf(t, w).Code != relayext.CodeBootMismatch {
		t.Fatalf("旧 boot: status=%d body=%s，应为 401 boot_mismatch", w.Code, w.Body.String())
	}
	verifySigned(t, f.key, nonce, w)

	if w, _ := f.do(http.MethodGet, relayext.PathInfo, nil, relayext.NoBoot); w.Code != http.StatusOK {
		t.Fatalf("GET /v1/info boot=-: status = %d，应为 200", w.Code)
	}
	for _, c := range []struct{ method, uri string }{
		{http.MethodGet, relayext.PathStatus},
		{http.MethodPost, relayext.PathInfo},
		{http.MethodGet, relayext.PathInfo + "/x"},
	} {
		w, nonce := f.do(c.method, c.uri, nil, relayext.NoBoot)
		if w.Code != http.StatusUnauthorized || errorOf(t, w).Code != relayext.CodeBootMismatch {
			t.Fatalf("%s %s boot=-: status=%d body=%s，应为 401 boot_mismatch", c.method, c.uri, w.Code, w.Body.String())
		}
		verifySigned(t, f.key, nonce, w)
	}
}

// TestAuthNonceReplayRejected 同一个请求重放：第二次 401 unauthorized。
func TestAuthNonceReplayRejected(t *testing.T) {
	f := newAuthFixture(t, nil)
	r := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	f.sign(r, f.key, nil, testBootID, f.clock.Now())
	hdr := r.Header.Get(relayext.HeaderAuthorization)
	w := httptest.NewRecorder()
	f.handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("首次 status = %d", w.Code)
	}
	f.clock.Advance(10 * time.Second)
	r2 := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	r2.Header.Set(relayext.HeaderAuthorization, hdr)
	w2 := httptest.NewRecorder()
	f.handler().ServeHTTP(w2, r2)
	if w2.Code != http.StatusUnauthorized || errorOf(t, w2).Code != relayext.CodeUnauthorized {
		t.Fatalf("重放: status=%d body=%s，应为 401 unauthorized", w2.Code, w2.Body.String())
	}
}

// TestAuthNonceRecordedOnlyAfterAllChecks 前面的检查（签名、boot）没通过时不记 nonce：
// 同一 nonce 之后的合法请求照常通过。
func TestAuthNonceRecordedOnlyAfterAllChecks(t *testing.T) {
	f := newAuthFixture(t, nil)
	nonce := strings.Repeat("ab", 16)
	ts := f.clock.Now().UnixMilli()
	send := func(key relayext.Key, boot string) int {
		a, err := relayext.SignRequestAt(key, http.MethodGet, "/v1/status", nil, boot, ts, nonce)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
		r.Header.Set(relayext.HeaderAuthorization, a.Header())
		w := httptest.NewRecorder()
		f.handler().ServeHTTP(w, r)
		return w.Code
	}
	if code := send(mustKey(t), testBootID); code != http.StatusUnauthorized {
		t.Fatalf("错密钥 status = %d", code)
	}
	if code := send(f.key, "ffffffffffffffffffffffffffffffff"); code != http.StatusUnauthorized {
		t.Fatalf("错 boot status = %d", code)
	}
	if code := send(f.key, testBootID); code != http.StatusOK {
		t.Fatalf("前面失败的请求不应占用 nonce：status = %d", code)
	}
	if code := send(f.key, testBootID); code != http.StatusUnauthorized {
		t.Fatalf("合法请求之后同一 nonce 应被拒：status = %d", code)
	}
}

// TestNonceCacheRetention nonce 保留 90 秒：之内重复算重放，之后过期可再用。
func TestNonceCacheRetention(t *testing.T) {
	c := newNonceCache(relayext.DefaultNonceRetention, 10)
	t0 := time.UnixMilli(1732770000000)
	if err := c.add("n1", t0); err != nil {
		t.Fatal(err)
	}
	if err := c.add("n1", t0.Add(89*time.Second)); err != errNonceReplay {
		t.Fatalf("90 秒内重复应为重放，实际 %v", err)
	}
	if err := c.add("n1", t0.Add(91*time.Second)); err != nil {
		t.Fatalf("过期后应可再用: %v", err)
	}
}

// TestAuthNonceCapacity nonce 记满（容量注入为 3）时返回 503 unavailable（已签名）；
// 过期清理后恢复。
func TestAuthNonceCapacity(t *testing.T) {
	f := newAuthFixture(t, func(o *authOptions) { o.NonceCapacity = 3 })
	for i := 0; i < 3; i++ {
		if w, _ := f.do(http.MethodGet, "/v1/status", nil, testBootID); w.Code != http.StatusOK {
			t.Fatalf("第 %d 个请求 status = %d", i+1, w.Code)
		}
	}
	w, nonce := f.do(http.MethodGet, "/v1/status", nil, testBootID)
	if w.Code != http.StatusServiceUnavailable || errorOf(t, w).Code != relayext.CodeUnavailable {
		t.Fatalf("记满后 status=%d body=%s，应为 503 unavailable", w.Code, w.Body.String())
	}
	verifySigned(t, f.key, nonce, w)
	f.clock.Advance(relayext.DefaultNonceRetention + time.Second)
	if w, _ := f.do(http.MethodGet, "/v1/status", nil, testBootID); w.Code != http.StatusOK {
		t.Fatalf("过期清理后 status = %d，应恢复 200", w.Code)
	}
}

// TestAuthWithoutValidKeyRejectsAll 从未读到有效密钥时所有请求 401。
func TestAuthWithoutValidKeyRejectsAll(t *testing.T) {
	f := newAuthFixture(t, nil)
	writeKeyFile(t, f.path, []byte("short\n"))
	f.keys = newKeyStore(f.path, f.clock.Now, DefaultKeyReload)
	f.auth = newAuthenticator(authOptions{Keys: f.keys, BootID: testBootID, Clock: f.clock.Now})
	w, _ := f.do(http.MethodGet, relayext.PathInfo, nil, relayext.NoBoot)
	if w.Code != http.StatusUnauthorized || errorOf(t, w).Code != relayext.CodeUnauthorized {
		t.Fatalf("status=%d body=%s，应为 401 unauthorized", w.Code, w.Body.String())
	}
}

// TestAuthKeySnapshotSpansRequest 请求处理中途密钥热换（别的请求触发了重读）：本请求的
// 响应仍用校验请求时的那份密钥签名。
func TestAuthKeySnapshotSpansRequest(t *testing.T) {
	f := newAuthFixture(t, nil)
	k2 := mustKey(t)
	f.inner = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeKeyFile(t, f.path, relayext.EncodeKeyFile(k2))
		f.clock.Advance(DefaultKeyReload + time.Millisecond)
		if got, _ := f.keys.snapshot(); got != k2 {
			t.Error("并发请求应已热换到 k2")
		}
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	w, nonce := f.do(http.MethodGet, "/v1/status", nil, testBootID)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	verifySigned(t, f.key, nonce, w)
}

// TestAuthRejectsBrowserOrigin 带 Origin 或 Sec-Fetch-Site 头一律 403 forbidden（即使签名正确）。
func TestAuthRejectsBrowserOrigin(t *testing.T) {
	f := newAuthFixture(t, nil)
	for _, h := range []string{"Origin", "Sec-Fetch-Site"} {
		r := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
		f.sign(r, f.key, nil, testBootID, f.clock.Now())
		r.Header.Set(h, "x")
		w := httptest.NewRecorder()
		f.handler().ServeHTTP(w, r)
		if w.Code != http.StatusForbidden || errorOf(t, w).Code != relayext.CodeForbidden {
			t.Fatalf("%s: status=%d body=%s，应为 403 forbidden", h, w.Code, w.Body.String())
		}
	}
}

// TestAuthBodyLimit 请求体超过上限（注入为 16 字节）返回 413。
func TestAuthBodyLimit(t *testing.T) {
	f := newAuthFixture(t, func(o *authOptions) { o.MaxBodyBytes = 16 })
	body := bytes.Repeat([]byte("x"), 17)
	w, _ := f.do(http.MethodPost, "/v1/events/ack", body, testBootID)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d，应为 413", w.Code)
	}
	if w, _ := f.do(http.MethodPost, "/v1/events/ack", body[:16], testBootID); w.Code != http.StatusOK {
		t.Fatalf("恰好 16 字节应通过：status = %d", w.Code)
	}
}

// ---- 读请求体期限（真实 HTTP 服务，不设服务器级 ReadTimeout） ----

// TestAuthSlowBodyDisconnected 慢发请求体：读请求体期限（注入为 200ms）到点后不再等，
// 连接不会被长期占住。
func TestAuthSlowBodyDisconnected(t *testing.T) {
	f := newAuthFixture(t, func(o *authOptions) { o.BodyReadTimeout = 200 * time.Millisecond })
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	start := time.Now()
	req := "POST /v1/events/ack HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\n0123456789"
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err = bufio.NewReader(conn).ReadByte() // 响应或连接关闭都算「没被占住」
	elapsed := time.Since(start)
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatalf("慢发请求体 %v 后仍占着连接", elapsed)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("断开用了 %v，应在读请求体期限附近", elapsed)
	}
}

// TestAuthReadDeadlineClearedForLongHandler 读完请求体后清掉读期限：处理器挂起超过读期限
// （模拟 wait=25 的长轮询）时 r.Context() 不被取消，响应照常返回。
func TestAuthReadDeadlineClearedForLongHandler(t *testing.T) {
	f := newAuthFixture(t, func(o *authOptions) { o.BodyReadTimeout = 100 * time.Millisecond })
	f.inner = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(500 * time.Millisecond):
			writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
		case <-r.Context().Done():
			writeError(w, http.StatusInternalServerError, relayext.CodeInternal, "context canceled")
		}
	})
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	for _, c := range []struct {
		method string
		body   []byte
	}{
		{http.MethodGet, nil},
		{http.MethodPost, []byte(`{"seq":1}`)},
	} {
		req, err := http.NewRequest(c.method, srv.URL+"/v1/events?wait=25", bytes.NewReader(c.body))
		if err != nil {
			t.Fatal(err)
		}
		nonce := f.sign(req, f.key, c.body, testBootID, f.clock.Now())
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("%s: %v", c.method, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status=%d body=%s，长处理不应被读期限打断", c.method, resp.StatusCode, body)
		}
		if err := relayext.VerifyResponse(f.key, nonce, resp.StatusCode, body, resp.Header.Get(relayext.HeaderResponseSig)); err != nil {
			t.Fatalf("%s: 响应签名: %v", c.method, err)
		}
	}
}
