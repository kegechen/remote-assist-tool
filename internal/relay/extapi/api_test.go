package extapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/remote-assist/tool/pkg/relayext"
)

// fakeBackend 是处理器测试用的 relay 替身：返回预设值并记录调用。
type fakeBackend struct {
	mu sync.Mutex

	status    relayext.Status
	statusAt  time.Time
	certs     relayext.Certificates
	certsAt   time.Time
	views     []relayext.SessionView
	away      []relayext.SessionView
	snapCalls int
	awayCalls int
}

func (b *fakeBackend) ProcessStatus(now time.Time) relayext.Status {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.statusAt = now
	return b.status
}

func (b *fakeBackend) CertificateStatus(now time.Time) relayext.Certificates {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.certsAt = now
	return b.certs
}

func (b *fakeBackend) SessionsSnapshot() []relayext.SessionView {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.snapCalls++
	return b.views
}

func (b *fakeBackend) SessionsWithShareAway() (views, away []relayext.SessionView) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.awayCalls++
	return b.views, b.away
}

// apiFixture 是处理器测试环境：替身 relay、纯内存事件日志、假时钟。处理器直接调用，
// 不经过鉴权（鉴权另有测试）。
type apiFixture struct {
	t     *testing.T
	be    *fakeBackend
	log   *EventLog
	clock *fakeClock
	api   *api
}

func newAPIFixture(t *testing.T, mutate func(*apiOptions)) *apiFixture {
	t.Helper()
	cfg, clock := testCfg("", nil)
	f := &apiFixture{t: t, be: &fakeBackend{}, clock: clock}
	f.log = mustOpen(t, cfg)
	opt := apiOptions{
		Backend:     f.be,
		Events:      f.log,
		Version:     "v9.9.9-test",
		BootID:      testBootID,
		StartedAtMs: 1732770000000,
		Listen:      relayext.ListenInfo{TCP: ":8443", TLS: true, QUIC: ":8443", STUN: ":3478"},
		NodeMode:    true,
		Clock:       clock.Now,
	}
	if mutate != nil {
		mutate(&opt)
	}
	f.api = newAPI(opt)
	return f
}

func (f *apiFixture) do(method, uri, body string) *httptest.ResponseRecorder {
	f.t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, uri, nil)
	} else {
		r = httptest.NewRequest(method, uri, strings.NewReader(body))
	}
	w := httptest.NewRecorder()
	f.api.ServeHTTP(w, r)
	return w
}

func decodeInto(t *testing.T, w *httptest.ResponseRecorder, v any) {
	t.Helper()
	if err := json.Unmarshal(w.Body.Bytes(), v); err != nil {
		t.Fatalf("decode %q: %v", w.Body.String(), err)
	}
}

// expectError 断言错误响应的状态码与 code。
func expectError(t *testing.T, w *httptest.ResponseRecorder, status int, code string) relayext.ErrorResponse {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status = %d，应为 %d: %s", w.Code, status, w.Body.String())
	}
	e := errorOf(t, w)
	if e.Code != code {
		t.Fatalf("code = %q，应为 %q: %s", e.Code, code, w.Body.String())
	}
	return e
}

// TestAPIInfo /v1/info 汇总版本、启动标识、能力、监听配置与事件日志状态。
func TestAPIInfo(t *testing.T) {
	f := newAPIFixture(t, nil)
	w := f.do(http.MethodGet, relayext.PathInfo, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	var info relayext.Info
	decodeInto(t, w, &info)
	want := []string{relayext.CapStatus, relayext.CapSessions, relayext.CapCertificates, relayext.CapEvents}
	if !reflect.DeepEqual(info.Capabilities, want) {
		t.Errorf("capabilities = %v，应为 %v", info.Capabilities, want)
	}
	if info.API != relayext.APIVersion || info.RelayVersion != "v9.9.9-test" || info.BootID != testBootID ||
		info.StartedAtMs != 1732770000000 || !info.NodeMode {
		t.Errorf("info = %+v", info)
	}
	if info.Listen != (relayext.ListenInfo{TCP: ":8443", TLS: true, QUIC: ":8443", STUN: ":3478"}) {
		t.Errorf("listen = %+v", info.Listen)
	}
	if info.Events.LogID != f.log.LogID() || info.Events.Head == 0 || info.Events.SpillState != relayext.SpillOK {
		t.Errorf("events = %+v，log_id 应为 %s、head 至少含 relay_started", info.Events, f.log.LogID())
	}
}

// TestAPIStatus /v1/status 原样返回按需计算的进程指标，计算时刻取注入的时钟。
func TestAPIStatus(t *testing.T) {
	f := newAPIFixture(t, nil)
	rss := uint64(4096)
	f.be.status = relayext.Status{TsMs: 1, Conns: 12, Sessions: 5, Goroutines: 180, GoHeap: 1 << 20, RSS: &rss, UptimeSec: 60, JoinsPaused: true}
	w := f.do(http.MethodGet, relayext.PathStatus, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var got relayext.Status
	decodeInto(t, w, &got)
	if !reflect.DeepEqual(got, f.be.status) {
		t.Fatalf("status = %+v，应为 %+v", got, f.be.status)
	}
	if !f.be.statusAt.Equal(f.clock.Now()) {
		t.Fatalf("ProcessStatus 的 now = %v，应为注入时钟 %v", f.be.statusAt, f.clock.Now())
	}
}

// TestAPICertificates /v1/certificates 原样返回证书状态。
func TestAPICertificates(t *testing.T) {
	f := newAPIFixture(t, nil)
	f.be.certs = relayext.Certificates{TLS: relayext.CertificateState{Available: true, Fingerprint: "ab", SANs: []string{"DNS:relay.example.test"}, NotAfter: "2027-01-01T00:00:00Z"}}
	w := f.do(http.MethodGet, relayext.PathCertificates, "")
	var got relayext.Certificates
	decodeInto(t, w, &got)
	if w.Code != http.StatusOK || !reflect.DeepEqual(got, f.be.certs) {
		t.Fatalf("status=%d certificates = %+v，应为 %+v", w.Code, got, f.be.certs)
	}
	if !f.be.certsAt.Equal(f.clock.Now()) {
		t.Fatalf("CertificateStatus 的 now = %v，应为注入时钟", f.be.certsAt)
	}
}

// TestAPISessions /v1/sessions：默认只取会话快照（sessions 恒为数组、不带 away）；away=1 时
// 同一把锁下附带 share 暂时掉线的会话；away 取其他值 400。
func TestAPISessions(t *testing.T) {
	f := newAPIFixture(t, nil)

	w := f.do(http.MethodGet, relayext.PathSessions, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var raw map[string]json.RawMessage
	decodeInto(t, w, &raw)
	if string(raw["sessions"]) != "[]" {
		t.Fatalf("没有会话时 sessions = %s，应为 []", raw["sessions"])
	}
	if _, ok := raw["away"]; ok {
		t.Fatal("不带 away=1 时不应有 away 字段")
	}
	var empty relayext.SessionsResponse
	decodeInto(t, w, &empty)
	if empty.SampledAtMS != f.clock.Now().UnixMilli() {
		t.Fatalf("没有会话时 sampled_at_ms = %d，应为当前时刻 %d", empty.SampledAtMS, f.clock.Now().UnixMilli())
	}

	f.be.views = []relayext.SessionView{{SessionID: "s1", Code: "ABCD-1234", SampledAtMS: 1732770000123}}
	f.be.away = []relayext.SessionView{{SessionID: "s2", SampledAtMS: 1732770000123}}
	var resp relayext.SessionsResponse
	decodeInto(t, f.do(http.MethodGet, relayext.PathSessions, ""), &resp)
	if len(resp.Sessions) != 1 || resp.Sessions[0].SessionID != "s1" || resp.Away != nil {
		t.Fatalf("sessions = %+v", resp)
	}
	if resp.SampledAtMS != 1732770000123 {
		t.Fatalf("sampled_at_ms = %d，应取快照的采样时刻", resp.SampledAtMS)
	}
	if f.be.snapCalls != 2 || f.be.awayCalls != 0 {
		t.Fatalf("不带 away 应只取会话快照: snap=%d away=%d", f.be.snapCalls, f.be.awayCalls)
	}

	resp = relayext.SessionsResponse{}
	decodeInto(t, f.do(http.MethodGet, relayext.PathSessions+"?away=1", ""), &resp)
	if len(resp.Away) != 1 || resp.Away[0].SessionID != "s2" || len(resp.Sessions) != 1 {
		t.Fatalf("away=1 的响应 = %+v", resp)
	}
	if f.be.awayCalls != 1 {
		t.Fatalf("away=1 应在同一把锁下一起取: awayCalls=%d", f.be.awayCalls)
	}

	expectError(t, f.do(http.MethodGet, relayext.PathSessions+"?away=yes", ""), http.StatusBadRequest, relayext.CodeInvalidArgument)
}

// TestAPIUnknownRoutes 未知路径 404 not_found；已知路径换了方法 405。
func TestAPIUnknownRoutes(t *testing.T) {
	f := newAPIFixture(t, nil)
	for _, uri := range []string{"/v1/nope", "/v1/info/", "/v2/info", "/"} {
		expectError(t, f.do(http.MethodGet, uri, ""), http.StatusNotFound, relayext.CodeNotFound)
	}
	w := f.do(http.MethodPost, relayext.PathInfo, "{}")
	expectError(t, w, http.StatusMethodNotAllowed, relayext.CodeInvalidArgument)
	if w.Header().Get("Allow") != http.MethodGet {
		t.Fatalf("Allow = %q，应为 GET", w.Header().Get("Allow"))
	}
}
