package relayext

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testBoot  = "0123456789abcdef0123456789abcdef"
	testBoot2 = "fedcba9876543210fedcba9876543210"
)

// seenReq 是假 relay 收到的一个请求。
type seenReq struct {
	Method      string
	URI         string
	Body        string
	ContentType string
	Auth        RequestAuth
}

// fakeRelay 是一个按真实规则校验请求、签名响应的假 relay（httptest，loopback）。
type fakeRelay struct {
	t       *testing.T
	srv     *httptest.Server
	keyFile string

	mu      sync.Mutex
	key     Key
	boot    string
	now     func() time.Time
	seen    []seenReq
	reply   func(r seenReq) (int, any) // 签名通过后的响应；nil = 默认
	signKey *Key                       // 非 nil：用它签响应（模拟冒充）
	noSig   bool                       // 响应不带签名头
}

func newFake(t *testing.T) *fakeRelay {
	t.Helper()
	k, err := NewKey()
	if err != nil {
		t.Fatalf("new key: %v", err)
	}
	f := &fakeRelay{t: t, key: k, boot: testBoot, now: time.Now, keyFile: filepath.Join(t.TempDir(), "ext-api.key")}
	f.writeKey(k)
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeRelay) writeKey(k Key) {
	f.t.Helper()
	if err := os.WriteFile(f.keyFile, EncodeKeyFile(k), 0o600); err != nil {
		f.t.Fatalf("write key file: %v", err)
	}
}

// rotate 把密钥换成新的，relay 与密钥文件同时生效。
func (f *fakeRelay) rotate() Key {
	f.t.Helper()
	k, err := NewKey()
	if err != nil {
		f.t.Fatalf("new key: %v", err)
	}
	f.mu.Lock()
	f.key = k
	f.mu.Unlock()
	f.writeKey(k)
	return k
}

func (f *fakeRelay) set(fn func(f *fakeRelay)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeRelay) requests() []seenReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]seenReq(nil), f.seen...)
}

func (f *fakeRelay) last() seenReq {
	f.t.Helper()
	r := f.requests()
	if len(r) == 0 {
		f.t.Fatal("假 relay 没有收到请求")
	}
	return r[len(r)-1]
}

func (f *fakeRelay) defaultReply(r seenReq) (int, any) {
	path, _, _ := strings.Cut(r.URI, "?")
	switch path {
	case PathInfo:
		return 200, Info{API: APIVersion, RelayVersion: "v9.9.9-test", BootID: f.boot, Capabilities: []string{CapStatus, CapEvents}}
	case PathStatus:
		return 200, Status{TsMs: 1732770000000, Conns: 3, Sessions: 1}
	}
	return 404, ErrorResponse{Error: "not found", Code: CodeNotFound}
}

func (f *fakeRelay) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()
	rec := seenReq{Method: r.Method, URI: r.RequestURI, Body: string(body), ContentType: r.Header.Get("Content-Type")}
	rec.Auth, _ = ParseAuthorization(r.Header.Get(HeaderAuthorization))
	f.seen = append(f.seen, rec)

	auth, err := VerifyRequest(f.key, r.Header.Get(HeaderAuthorization), r.Method, r.RequestURI, body, VerifyOptions{
		Now: f.now(), BootID: f.boot, AllowNoBoot: r.Method == http.MethodGet && r.URL.Path == PathInfo,
	})
	var status int
	var payload any
	switch {
	case err == nil:
		if f.reply != nil {
			status, payload = f.reply(rec)
		} else {
			status, payload = f.defaultReply(rec)
		}
	case errors.Is(err, ErrAuthBoot):
		status, payload = 401, ErrorResponse{Error: "boot mismatch", Code: CodeBootMismatch}
	default: // 签名不对：不签名的 401
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"error":"unauthorized","code":"unauthorized"}` + "\n"))
		return
	}
	var b []byte
	switch p := payload.(type) {
	case json.RawMessage:
		b = p
	case string:
		b = []byte(p)
	default:
		b, _ = json.Marshal(payload)
	}
	b = append(b, '\n')
	if !f.noSig {
		sk := f.key
		if f.signKey != nil {
			sk = *f.signKey
		}
		sig, _ := SignResponse(sk, auth.Nonce, status, b)
		w.Header().Set(HeaderResponseSig, sig)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

func (f *fakeRelay) client(opts ...ClientOption) *Client {
	f.t.Helper()
	c, err := New(f.srv.URL, f.keyFile, opts...)
	if err != nil {
		f.t.Fatalf("New: %v", err)
	}
	return c
}

func ctxT(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func mustOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestNewRequiresLoopbackBase baseURL 的主机必须是 loopback IP 字面量（http、无路径与凭据）。
func TestNewRequiresLoopbackBase(t *testing.T) {
	for _, u := range []string{"http://127.0.0.1:18080", "http://[::1]:18080", "http://127.0.0.2:1/", "http://127.0.0.1"} {
		if _, err := New(u, "key"); err != nil {
			t.Errorf("New(%q) = %v，应接受", u, err)
		}
	}
	for _, u := range []string{
		"", "127.0.0.1:18080", "http://localhost:18080", "http://192.0.2.1:18080", "http://0.0.0.0:18080",
		"http://[::]:18080", "https://127.0.0.1:18080", "http://127.0.0.1:18080/v1", "http://user@127.0.0.1:18080",
		"http://127.0.0.1:18080?x=1", "http://127.0.0.1:18080#f", "http://:18080", "ftp://127.0.0.1:18080",
	} {
		if _, err := New(u, "key"); !errors.Is(err, ErrBaseURL) {
			t.Errorf("New(%q) = %v，应为 ErrBaseURL", u, err)
		}
	}
	if _, err := New("http://127.0.0.1:18080", ""); err == nil {
		t.Error("没有密钥文件路径应报错")
	}
}

// TestClientInfoSignsAndLearnsBoot Info 不带 boot（boot=-）、时间戳取注入的墙钟（毫秒）、
// 响应签名校验通过后记下 boot_id。
func TestClientInfoSignsAndLearnsBoot(t *testing.T) {
	f := newFake(t)
	fixed := time.UnixMilli(1732770000123)
	f.set(func(f *fakeRelay) { f.now = func() time.Time { return fixed } })
	c := f.client(WithClock(func() time.Time { return fixed }))
	if c.Boot() != "" {
		t.Fatalf("Boot() = %q，没调用过应为空", c.Boot())
	}
	info, err := c.Info(ctxT(t))
	mustOK(t, err)
	r := f.last()
	if r.Method != http.MethodGet || r.URI != PathInfo || r.Auth.Boot != NoBoot || r.Auth.TS != 1732770000123 {
		t.Fatalf("请求 = %+v", r)
	}
	if info.BootID != testBoot || info.RelayVersion != "v9.9.9-test" || c.Boot() != testBoot {
		t.Fatalf("info = %+v，Boot() = %q", info, c.Boot())
	}
}

// TestClientPinsLearnedBoot 其他调用带上学到的 boot；没学到时先取一次 /v1/info（初始化，
// 不是重试），之后不再取。
func TestClientPinsLearnedBoot(t *testing.T) {
	f := newFake(t)
	c := f.client()
	st, err := c.Status(ctxT(t))
	mustOK(t, err)
	if st.Conns != 3 {
		t.Fatalf("status = %+v", st)
	}
	reqs := f.requests()
	if len(reqs) != 2 || reqs[0].URI != PathInfo || reqs[0].Auth.Boot != NoBoot || reqs[1].URI != PathStatus || reqs[1].Auth.Boot != testBoot {
		t.Fatalf("请求 = %+v", reqs)
	}
	_, err = c.Status(ctxT(t))
	mustOK(t, err)
	if reqs = f.requests(); len(reqs) != 3 || reqs[2].Auth.Boot != testBoot {
		t.Fatalf("第二次调用不应再取 info：%+v", reqs)
	}
}

// TestClientFreshNoncePerRequest 每个请求的 nonce 都是新随机的 32 个小写十六进制。
func TestClientFreshNoncePerRequest(t *testing.T) {
	f := newFake(t)
	c := f.client()
	for i := 0; i < 6; i++ {
		_, err := c.Status(ctxT(t))
		mustOK(t, err)
	}
	seen := map[string]bool{}
	for _, r := range f.requests() {
		if !isLowerHex(r.Auth.Nonce, NonceHexLen) || seen[r.Auth.Nonce] {
			t.Fatalf("nonce %q 格式不对或重复", r.Auth.Nonce)
		}
		seen[r.Auth.Nonce] = true
	}
}

// TestClientResponseSignatureFailure 响应签名缺失或不对：报身份校验失败（ErrResponseSignature），
// 不当成普通错误响应，也不重试。
func TestClientResponseSignatureFailure(t *testing.T) {
	other, err := NewKey()
	mustOK(t, err)
	for name, mutate := range map[string]func(f *fakeRelay){
		"无签名头":   func(f *fakeRelay) { f.noSig = true },
		"别的密钥签的": func(f *fakeRelay) { f.signKey = &other },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake(t)
			c := f.client()
			_, err := c.Info(ctxT(t))
			mustOK(t, err)
			f.set(mutate)
			n := len(f.requests())

			_, err = c.Status(ctxT(t)) // 200
			var api *APIError
			if !errors.Is(err, ErrResponseSignature) || errors.As(err, &api) {
				t.Fatalf("200 响应：err = %v，应为 ErrResponseSignature", err)
			}
			_, err = c.Certificates(ctxT(t)) // 404
			if !errors.Is(err, ErrResponseSignature) || errors.As(err, &api) {
				t.Fatalf("404 响应：err = %v，应为 ErrResponseSignature", err)
			}
			if got := len(f.requests()) - n; got != 2 {
				t.Fatalf("两次调用共发了 %d 个请求，不应重试", got)
			}
		})
	}
}

// TestClientRejectsRedirect 不跟随重定向：被重定向的响应没有签名，按身份校验失败处理，
// 重定向目标不会收到请求。
func TestClientRejectsRedirect(t *testing.T) {
	var hits atomic.Int64
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	t.Cleanup(target.Close)
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(redir.Close)
	keyFile := filepath.Join(t.TempDir(), "k")
	k, _ := NewKey()
	mustOK(t, os.WriteFile(keyFile, EncodeKeyFile(k), 0o600))
	c, err := New(redir.URL, keyFile)
	mustOK(t, err)
	if _, err := c.Info(ctxT(t)); !errors.Is(err, ErrResponseSignature) {
		t.Fatalf("err = %v，应为 ErrResponseSignature", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("重定向目标收到 %d 个请求", hits.Load())
	}
}

// TestClientUnauthorized relay 不认我们的签名（密钥对不上、时钟偏差等）时返回不签名的 401：
// 报 ErrUnauthorized，不重试。
func TestClientUnauthorized(t *testing.T) {
	f := newFake(t)
	other, _ := NewKey()
	f.writeKey(other) // 密钥文件与 relay 的不一致
	c := f.client()
	_, err := c.Info(ctxT(t))
	var api *APIError
	if !errors.Is(err, ErrUnauthorized) || !errors.As(err, &api) || api.Status != 401 || api.Code != CodeUnauthorized {
		t.Fatalf("err = %v，应为 401 unauthorized", err)
	}
	if errors.Is(err, ErrResponseSignature) || errors.Is(err, ErrBootChanged) {
		t.Fatalf("err = %v 不应并入其他错误", err)
	}
	if n := len(f.requests()); n != 1 {
		t.Fatalf("发了 %d 个请求，不应重试", n)
	}
}

// TestClientKeyFileReadPerRequest 每个请求前重读密钥文件：relay 换密钥后下一次调用直接生效；
// 文件内容无效或不存在时不发请求、报密钥错误。
func TestClientKeyFileReadPerRequest(t *testing.T) {
	f := newFake(t)
	c := f.client()
	_, err := c.Info(ctxT(t))
	mustOK(t, err)

	f.rotate()
	_, err = c.Info(ctxT(t))
	mustOK(t, err)

	n := len(f.requests())
	mustOK(t, os.WriteFile(f.keyFile, []byte("not a key\n"), 0o600))
	if _, err = c.Info(ctxT(t)); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("无效密钥文件：err = %v，应为 ErrInvalidKey", err)
	}
	mustOK(t, os.Remove(f.keyFile))
	if _, err = c.Info(ctxT(t)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("密钥文件不存在：err = %v，应为 fs.ErrNotExist", err)
	}
	if got := len(f.requests()); got != n {
		t.Fatalf("密钥不可用时发了 %d 个请求", got-n)
	}
}

// TestClientBootMismatch 没钉住 boot 时：relay 换了进程（401 boot_mismatch）→ 重新取
// /v1/info，用新的 nonce 与时间戳重试一次，调用方拿到成功结果；记下的 boot 换成新的。
func TestClientBootMismatch(t *testing.T) {
	f := newFake(t)
	c := f.client()
	_, err := c.Status(ctxT(t))
	mustOK(t, err)

	f.set(func(f *fakeRelay) { f.boot = testBoot2 }) // relay 重启
	n := len(f.requests())
	st, err := c.Status(ctxT(t))
	mustOK(t, err)
	if st.Conns != 3 {
		t.Fatalf("status = %+v", st)
	}
	reqs := f.requests()[n:]
	if len(reqs) != 3 || reqs[0].URI != PathStatus || reqs[0].Auth.Boot != testBoot ||
		reqs[1].URI != PathInfo || reqs[1].Auth.Boot != NoBoot ||
		reqs[2].URI != PathStatus || reqs[2].Auth.Boot != testBoot2 {
		t.Fatalf("请求 = %+v，应为 旧 boot 的 status → info → 新 boot 的 status", reqs)
	}
	if reqs[0].Auth.Nonce == reqs[2].Auth.Nonce {
		t.Fatal("重试应使用新的 nonce")
	}
	if c.Boot() != testBoot2 {
		t.Fatalf("Boot() = %q，应换成新的 boot", c.Boot())
	}
}

// TestClientBootMismatchRetriesOnce 刷新后仍然 boot_mismatch（两次请求之间 relay 又换了进程）：
// 只重试一次，返回 ErrBootChanged 并清掉记下的 boot，不循环。
func TestClientBootMismatchRetriesOnce(t *testing.T) {
	f := newFake(t)
	c := f.client(WithBootSeed(testBoot))
	f.set(func(f *fakeRelay) {
		f.boot = testBoot2
		f.reply = func(r seenReq) (int, any) {
			if r.URI == PathInfo { // info 报的 boot 与校验用的不一致
				return 200, Info{API: APIVersion, RelayVersion: "v9.9.9-test", BootID: testBoot}
			}
			return f.defaultReply(r)
		}
	})
	_, err := c.Status(ctxT(t))
	if !errors.Is(err, ErrBootChanged) {
		t.Fatalf("err = %v，应为 ErrBootChanged", err)
	}
	if got := len(f.requests()); got != 3 {
		t.Fatalf("发了 %d 个请求，应为 status → info → status 共 3 个", got)
	}
	if c.Boot() != "" {
		t.Fatalf("Boot() = %q，boot 已变应清掉", c.Boot())
	}
}

// TestClientBootMismatchResendsBody POST 遇到 boot_mismatch 时重试原样重发请求体（relay 在
// 处理之前就拒绝了第一次，重发不会重复执行）；WithBootSeed 给的 boot 过期时同样自动恢复。
func TestClientBootMismatchResendsBody(t *testing.T) {
	f := newFake(t)
	f.set(func(f *fakeRelay) {
		f.boot = testBoot2
		f.reply = func(r seenReq) (int, any) {
			if r.URI == PathJoinsResume {
				return 200, JoinsState{MaxGen: 7}
			}
			return f.defaultReply(r)
		}
	})
	c := f.client(WithBootSeed(testBoot))
	st, err := c.JoinsResume(ctxT(t), 7)
	mustOK(t, err)
	reqs := f.requests()
	if len(reqs) != 3 || reqs[0].Body != `{"gen":7}` || reqs[1].URI != PathInfo ||
		reqs[2].Body != `{"gen":7}` || reqs[2].Auth.Boot != testBoot2 || st.MaxGen != 7 {
		t.Fatalf("请求 = %+v，响应 %+v", reqs, st)
	}
}

// TestClientWithBootPinsSingleCall WithBoot：请求就带这个 boot（不用记下的，也不取 info）；
// boot 不符 → ErrBootChanged，不重试，也不动记下的 boot。
func TestClientWithBootPinsSingleCall(t *testing.T) {
	f := newFake(t)
	c := f.client()
	_, err := c.Info(ctxT(t))
	mustOK(t, err)
	f.set(func(f *fakeRelay) { f.boot = testBoot2 })

	n := len(f.requests())
	_, err = c.Status(ctxT(t), WithBoot(testBoot)) // 钉住旧 boot
	if !errors.Is(err, ErrBootChanged) {
		t.Fatalf("err = %v，应为 ErrBootChanged", err)
	}
	reqs := f.requests()[n:]
	if len(reqs) != 1 || reqs[0].Auth.Boot != testBoot {
		t.Fatalf("请求 = %+v，应只有一个带钉住 boot 的请求", reqs)
	}
	if c.Boot() != testBoot {
		t.Fatalf("钉住的调用不应改动记下的 boot：%q", c.Boot())
	}

	n = len(f.requests())
	_, err = c.Status(ctxT(t), WithBoot(testBoot2)) // 钉住新 boot：成功，且不取 info
	mustOK(t, err)
	if reqs = f.requests()[n:]; len(reqs) != 1 || reqs[0].Auth.Boot != testBoot2 {
		t.Fatalf("请求 = %+v", reqs)
	}

	n = len(f.requests())
	if _, err = c.Status(ctxT(t), WithBoot("xyz")); !errors.Is(err, ErrAuthFormat) {
		t.Fatalf("格式不对的 boot：err = %v，应为 ErrAuthFormat", err)
	}
	if got := len(f.requests()); got != n {
		t.Fatalf("格式不对的 boot 不应发请求")
	}
}

// TestClientJoins GET /v1/joins；暂停与恢复的请求体与返回；409 stale_gen 变成
// *StaleGenError（errors.Is ErrStaleGen），不并入通用错误。
func TestClientJoins(t *testing.T) {
	f := newFake(t)
	f.set(func(f *fakeRelay) {
		f.reply = func(r seenReq) (int, any) {
			switch {
			case r.URI == PathJoins:
				return 200, JoinsState{Paused: true, Message: "maint", RemainingSec: 90, MaxGen: 5}
			case r.URI == PathJoinsPause && strings.Contains(r.Body, `"gen":9`):
				return 409, StaleGenResponse{ErrorResponse: ErrorResponse{Error: "stale gen", Code: CodeStaleGen}, MaxGen: 12}
			case r.URI == PathJoinsPause, r.URI == PathJoinsResume:
				return 200, JoinsState{Paused: r.URI == PathJoinsPause, MaxGen: 7}
			}
			return f.defaultReply(r)
		}
	})
	c := f.client(WithBootSeed(testBoot))
	ctx := ctxT(t)

	st, err := c.Joins(ctx)
	mustOK(t, err)
	if st != (JoinsState{Paused: true, Message: "maint", RemainingSec: 90, MaxGen: 5}) {
		t.Fatalf("joins = %+v", st)
	}
	st, err = c.JoinsPause(ctx, JoinsPauseRequest{Message: "maint", TTLSec: 180, Gen: 7})
	mustOK(t, err)
	r := f.last()
	if r.Method != http.MethodPost || r.URI != PathJoinsPause || r.Body != `{"message":"maint","ttl_sec":180,"gen":7}` || r.ContentType != "application/json" || !st.Paused || st.MaxGen != 7 {
		t.Fatalf("pause 请求 = %+v，响应 %+v", r, st)
	}
	st, err = c.JoinsResume(ctx, 7)
	mustOK(t, err)
	if r = f.last(); r.URI != PathJoinsResume || r.Body != `{"gen":7}` || st.Paused {
		t.Fatalf("resume 请求 = %+v，响应 %+v", r, st)
	}
	_, err = c.JoinsResume(ctx, 0)
	mustOK(t, err)
	if r = f.last(); r.Body != `{}` {
		t.Fatalf("不带 gen 的 resume 请求体 = %q", r.Body)
	}

	_, err = c.JoinsPause(ctx, JoinsPauseRequest{TTLSec: 180, Gen: 9})
	var stale *StaleGenError
	var api *APIError
	if !errors.As(err, &stale) || stale.MaxGen != 12 || !errors.Is(err, ErrStaleGen) {
		t.Fatalf("err = %v，应为 *StaleGenError{MaxGen:12}", err)
	}
	if errors.As(err, &api) || errors.Is(err, ErrBootChanged) {
		t.Fatalf("stale_gen 不应并入通用错误：%v", err)
	}
}

// TestClientEvents 查询串（键排序、log_id 为空不带、limit<=0 与 wait<=0 不带、wait 向上取整到秒）；
// 响应原样解码（含缺口）。
func TestClientEvents(t *testing.T) {
	f := newFake(t)
	page := EventsPage{
		LogID: "abc", BootID: testBoot, First: 1, Head: 2,
		Events: []Event{{Seq: 2, TsMs: 1732770000000, Boot: testBoot, Type: EventConn, Data: json.RawMessage(`{"ip":"192.0.2.9"}`)}},
		Gap:    &Gap{From: 1, To: 1, Partial: true},
	}
	f.set(func(f *fakeRelay) {
		f.reply = func(r seenReq) (int, any) {
			if strings.HasPrefix(r.URI, PathEvents) {
				return 200, page
			}
			return f.defaultReply(r)
		}
	})
	c := f.client(WithBootSeed(testBoot))
	ctx := ctxT(t)

	got, err := c.Events(ctx, "abc", 5, 100, 1500*time.Millisecond)
	mustOK(t, err)
	if r := f.last(); r.Method != http.MethodGet || r.URI != PathEvents+"?after=5&limit=100&log_id=abc&wait=2" {
		t.Fatalf("请求 = %+v", r)
	}
	if !reflect.DeepEqual(got, page) {
		t.Fatalf("page = %+v，应为 %+v", got, page)
	}
	_, err = c.Events(ctx, "", 0, 0, 0)
	mustOK(t, err)
	if r := f.last(); r.URI != PathEvents+"?after=0" {
		t.Fatalf("请求 = %+v", r)
	}
	_, err = c.Events(ctx, "abc", 1, -1, 30*time.Second)
	mustOK(t, err)
	if r := f.last(); r.URI != PathEvents+"?after=1&log_id=abc&wait=30" {
		t.Fatalf("请求 = %+v", r)
	}
}

// TestClientEventsWaitExtendsTimeout 没带期限的 ctx 下，长轮询的默认调用期限要加上 wait：
// wait 比默认期限长时照样等到响应；其他调用仍按默认期限超时。
func TestClientEventsWaitExtendsTimeout(t *testing.T) {
	f := newFake(t)
	f.set(func(f *fakeRelay) {
		f.reply = func(r seenReq) (int, any) {
			time.Sleep(300 * time.Millisecond)
			if strings.HasPrefix(r.URI, PathEvents) {
				return 200, EventsPage{LogID: "abc", Events: []Event{}}
			}
			return f.defaultReply(r)
		}
	})
	c := f.client(WithBootSeed(testBoot), WithTimeout(100*time.Millisecond))
	if _, err := c.Events(context.Background(), "abc", 0, 0, 1*time.Second); err != nil {
		t.Fatalf("wait=1s 的长轮询：%v（默认期限应加上 wait）", err)
	}
	if _, err := c.Status(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("status：err = %v，应按默认期限超时", err)
	}
}

// TestClientUnsignedRejections relay 在签名校验通过之前的拒绝（401、400、403、413）不签名：
// 照常报 *APIError（401 一律当 unauthorized，不信其中的 boot_mismatch）；其他不签名的响应
// 都是身份校验失败，其中的数据（max_gen、log_id 等）不采信。
func TestClientUnsignedRejections(t *testing.T) {
	var mu sync.Mutex
	var status int
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body+"\n")
	}))
	t.Cleanup(srv.Close)
	keyFile := filepath.Join(t.TempDir(), "k")
	k, _ := NewKey()
	mustOK(t, os.WriteFile(keyFile, EncodeKeyFile(k), 0o600))
	c, err := New(srv.URL, keyFile, WithBootSeed(testBoot))
	mustOK(t, err)

	for _, tc := range []struct {
		status   int
		body     string
		wantCode string // 非空：应为 *APIError 且 Code 为此值；空：应为 ErrResponseSignature
	}{
		{401, `{"error":"boot mismatch","code":"boot_mismatch"}`, CodeUnauthorized},
		{401, `{"error":"unauthorized","code":"unauthorized"}`, CodeUnauthorized},
		{403, `{"error":"browser requests are not allowed","code":"forbidden"}`, CodeForbidden},
		{413, `{"error":"request body too large","code":"invalid_argument"}`, CodeInvalidArgument},
		{400, `{"error":"invalid request body","code":"invalid_argument"}`, CodeInvalidArgument},
		{409, `{"error":"stale gen","code":"stale_gen","max_gen":99}`, ""},
		{409, `{"error":"log reset","code":"log_reset","log_id":"x","first":1,"head":2}`, ""},
		{503, `{"error":"too many requests","code":"unavailable"}`, ""},
		{200, `{"paused":false}`, ""},
	} {
		mu.Lock()
		status, body = tc.status, tc.body
		mu.Unlock()
		_, err := c.JoinsResume(ctxT(t), 3)
		var api *APIError
		if tc.wantCode == "" {
			if !errors.Is(err, ErrResponseSignature) || errors.As(err, &api) || errors.Is(err, ErrStaleGen) || errors.Is(err, ErrLogReset) {
				t.Errorf("不签名的 %d %s：err = %v，应为 ErrResponseSignature", tc.status, tc.body, err)
			}
			continue
		}
		if !errors.As(err, &api) || api.Status != tc.status || api.Code != tc.wantCode || errors.Is(err, ErrResponseSignature) || errors.Is(err, ErrBootChanged) {
			t.Errorf("不签名的 %d %s：err = %v，应为 *APIError{%d %s}", tc.status, tc.body, err, tc.status, tc.wantCode)
		}
	}
	if c.Boot() != testBoot {
		t.Fatalf("不签名的响应不应改动记下的 boot：%q", c.Boot())
	}
}

// TestClientLogReset 409 log_reset 变成 *LogResetError（errors.Is ErrLogReset），带当前
// log_id / first / head；Events 与 Ack 都一样。
func TestClientLogReset(t *testing.T) {
	f := newFake(t)
	f.set(func(f *fakeRelay) {
		f.reply = func(r seenReq) (int, any) {
			if strings.HasPrefix(r.URI, "/v1/events") {
				return 409, LogResetResponse{ErrorResponse: ErrorResponse{Error: "log reset", Code: CodeLogReset}, LogID: "new", First: 1, Head: 3}
			}
			return f.defaultReply(r)
		}
	})
	c := f.client(WithBootSeed(testBoot))
	ctx := ctxT(t)
	_, err1 := c.Events(ctx, "old", 9, 0, 0)
	_, err2 := c.Ack(ctx, "old", 9)
	for _, err := range []error{err1, err2} {
		var lr *LogResetError
		var api *APIError
		if !errors.As(err, &lr) || lr.LogID != "new" || lr.First != 1 || lr.Head != 3 || !errors.Is(err, ErrLogReset) {
			t.Fatalf("err = %v，应为 *LogResetError{new,1,3}", err)
		}
		if errors.As(err, &api) || errors.Is(err, ErrStaleGen) || errors.Is(err, ErrBootChanged) {
			t.Fatalf("log_reset 不应并入其他错误：%v", err)
		}
	}
}

// TestClientAck 请求体 {"log_id","seq"}，返回确认后的事件日志状态。
func TestClientAck(t *testing.T) {
	f := newFake(t)
	f.set(func(f *fakeRelay) {
		f.reply = func(r seenReq) (int, any) {
			if r.URI == PathEventsAck {
				return 200, EventLogInfo{LogID: "abc", Head: 9, Acked: 9, SpillState: SpillOK}
			}
			return f.defaultReply(r)
		}
	})
	c := f.client(WithBootSeed(testBoot))
	info, err := c.Ack(ctxT(t), "abc", 9)
	mustOK(t, err)
	if r := f.last(); r.Method != http.MethodPost || r.Body != `{"log_id":"abc","seq":9}` {
		t.Fatalf("请求 = %+v", r)
	}
	if info.Acked != 9 || info.LogID != "abc" {
		t.Fatalf("info = %+v", info)
	}
}

// TestClientSessions 强类型 + 原始 JSON；away=true 带 away=1。
func TestClientSessions(t *testing.T) {
	f := newFake(t)
	raw := `{"sampled_at_ms":5,"sessions":[{"session_id":"s1","future_field":{"x":1}}]}`
	f.set(func(f *fakeRelay) {
		f.reply = func(r seenReq) (int, any) {
			if strings.HasPrefix(r.URI, PathSessions) {
				return 200, json.RawMessage(raw)
			}
			return f.defaultReply(r)
		}
	})
	c := f.client(WithBootSeed(testBoot))
	resp, rawGot, err := c.Sessions(ctxT(t), false)
	mustOK(t, err)
	if r := f.last(); r.URI != PathSessions {
		t.Fatalf("请求 = %+v", r)
	}
	if resp.SampledAtMS != 5 || len(resp.Sessions) != 1 || resp.Sessions[0].SessionID != "s1" || string(rawGot) != raw {
		t.Fatalf("resp = %+v，raw = %s", resp, rawGot)
	}
	_, _, err = c.Sessions(ctxT(t), true)
	mustOK(t, err)
	if r := f.last(); r.URI != PathSessions+"?away=1" {
		t.Fatalf("请求 = %+v", r)
	}
}

// TestClientBlocklistPassThrough 黑名单接口原样透传查询串、请求体与响应（含不认识的字段）；
// 未知处置名与超大请求体不发请求。
func TestClientBlocklistPassThrough(t *testing.T) {
	f := newFake(t)
	raw := `{"items":[{"ip":"192.0.2.7","future":[1,2]}],"next":"c"}`
	f.set(func(f *fakeRelay) {
		f.reply = func(r seenReq) (int, any) {
			if strings.HasPrefix(r.URI, "/v1/blocklist") {
				return 200, json.RawMessage(raw)
			}
			return f.defaultReply(r)
		}
	})
	c := f.client(WithBootSeed(testBoot))
	ctx := ctxT(t)

	got, err := c.BlocklistQuery(ctx, url.Values{"status": {"banned"}, "limit": {"5"}})
	mustOK(t, err)
	if r := f.last(); r.URI != PathBlocklist+"?limit=5&status=banned" || string(got) != raw {
		t.Fatalf("query：请求 = %+v，响应 = %s", r, got)
	}
	if _, err = c.BlocklistQuery(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if r := f.last(); r.URI != PathBlocklist {
		t.Fatalf("无查询参数：请求 = %+v", r)
	}
	got, err = c.BlocklistDetail(ctx, "192.0.2.7")
	mustOK(t, err)
	if r := f.last(); r.URI != PathBlocklistDetail+"?ip=192.0.2.7" || string(got) != raw {
		t.Fatalf("detail：请求 = %+v", r)
	}
	_, err = c.BlocklistRecords(ctx, url.Values{"cursor": {"a b"}})
	mustOK(t, err)
	if r := f.last(); r.URI != PathBlocklistRecords+"?cursor=a+b" {
		t.Fatalf("records：请求 = %+v", r)
	}

	body := json.RawMessage(`{"ip":"192.0.2.7","duration_seconds":3600,"note":"x","actor":"op","future_field":1}`)
	for action, path := range map[string]string{
		BlocklistActionBan: PathBlocklistBan, BlocklistActionUnban: PathBlocklistUnban,
		BlocklistActionAllow: PathBlocklistAllow, BlocklistActionDisallow: PathBlocklistDisallow,
	} {
		got, err = c.BlocklistAction(ctx, action, body)
		mustOK(t, err)
		if r := f.last(); r.Method != http.MethodPost || r.URI != path || r.Body != string(body) || r.ContentType != "application/json" || string(got) != raw {
			t.Fatalf("%s：请求 = %+v，响应 = %s", action, r, got)
		}
	}

	n := len(f.requests())
	if _, err = c.BlocklistAction(ctx, "nuke", body); err == nil {
		t.Error("未知处置名应报错")
	}
	if _, err = c.BlocklistAction(ctx, BlocklistActionBan, bytes.Repeat([]byte("a"), 64<<10+1)); err == nil {
		t.Error("超过 64 KiB 的请求体应报错")
	}
	if got := len(f.requests()); got != n {
		t.Fatalf("非法调用不应发请求")
	}
}

// TestClientAPIError 其他错误响应变成 *APIError（状态码、code、error 文本）；
// 不是 JSON 的响应体也能给出错误，文本被截短。
func TestClientAPIError(t *testing.T) {
	f := newFake(t)
	long := strings.Repeat("x", 1000)
	f.set(func(f *fakeRelay) {
		f.reply = func(r seenReq) (int, any) {
			switch {
			case strings.HasPrefix(r.URI, PathBlocklist+"?"):
				return 404, ErrorResponse{Error: MsgBlocklistDisabled, Code: CodeBlocklistDisabled}
			case r.URI == PathStatus:
				return 503, ErrorResponse{Error: "too many connections", Code: CodeUnavailable}
			case r.URI == PathCertificates:
				return 502, "<html>" + long + "</html>"
			}
			return f.defaultReply(r)
		}
	})
	c := f.client(WithBootSeed(testBoot))
	ctx := ctxT(t)

	_, err := c.BlocklistQuery(ctx, url.Values{"status": {"all"}})
	var api *APIError
	if !errors.As(err, &api) || api.Status != 404 || api.Code != CodeBlocklistDisabled || api.Message != MsgBlocklistDisabled {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(err.Error(), "404") || !strings.Contains(err.Error(), MsgBlocklistDisabled) {
		t.Fatalf("Error() = %q，应含状态码与文本", err.Error())
	}
	_, err = c.Status(ctx)
	if !errors.As(err, &api) || api.Status != 503 || api.Code != CodeUnavailable || errors.Is(err, ErrUnauthorized) {
		t.Fatalf("err = %v", err)
	}
	_, err = c.Certificates(ctx)
	if !errors.As(err, &api) || api.Status != 502 || api.Code != "" || len(api.Message) == 0 || len(api.Message) > 300 {
		t.Fatalf("非 JSON 错误体：err = %v，Message 长 %d", err, len(api.Message))
	}
}

// TestClientContextAndTimeout ctx 取消立即返回；没带期限的 ctx 用默认调用期限（WithTimeout），
// 挂住的 relay 不会让调用永远阻塞。
func TestClientContextAndTimeout(t *testing.T) {
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	t.Cleanup(hang.Close)
	keyFile := filepath.Join(t.TempDir(), "k")
	k, _ := NewKey()
	mustOK(t, os.WriteFile(keyFile, EncodeKeyFile(k), 0o600))

	c, err := New(hang.URL, keyFile, WithTimeout(100*time.Millisecond))
	mustOK(t, err)
	start := time.Now()
	if _, err = c.Info(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v，应为 context.DeadlineExceeded", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("超时用了 %v", time.Since(start))
	}

	c2, err := New(hang.URL, keyFile)
	mustOK(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	if _, err = c2.Info(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v，应为 context.Canceled", err)
	}
}

// TestClientConcurrentUse 多个 goroutine 同时用一个 Client（-race 下检查记下的 boot）。
func TestClientConcurrentUse(t *testing.T) {
	f := newFake(t)
	c := f.client()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				if _, err := c.Status(context.Background()); err != nil {
					t.Errorf("status: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if c.Boot() != testBoot {
		t.Fatalf("Boot() = %q", c.Boot())
	}
}

// TestPackageOnlyUsesStdlib 本包只依赖标准库：外部工具只编译这一个包，不会被拉进 relay 的
// 其他依赖。
func TestPackageOnlyUsesStdlib(t *testing.T) {
	entries, err := os.ReadDir(".")
	mustOK(t, err)
	fset := token.NewFileSet()
	checked := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.ImportsOnly)
		mustOK(t, err)
		for _, imp := range file.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			mustOK(t, err)
			first, _, _ := strings.Cut(path, "/")
			if strings.Contains(first, ".") {
				t.Errorf("%s 引入了非标准库的包 %s", name, path)
			}
		}
		checked++
	}
	if checked == 0 {
		t.Fatal("没有检查到任何源文件")
	}
}
