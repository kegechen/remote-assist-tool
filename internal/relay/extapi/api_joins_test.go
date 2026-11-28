package extapi

import (
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/remote-assist/tool/internal/relay"
	"github.com/remote-assist/tool/pkg/relayext"
)

// joinsFixture 在处理器测试环境里接上一个真实的 relay.Server（不启动监听），暂停 / 恢复
// 与代次规则走 relay 包的真实实现；写操作的审计记录被收集起来。
type joinsFixture struct {
	*apiFixture
	srv    *relay.Server
	audits []auditRecord
}

func newJoinsFixture(t *testing.T) *joinsFixture {
	t.Helper()
	srv, err := relay.NewServer(&relay.Config{})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	f := &joinsFixture{srv: srv}
	f.apiFixture = newAPIFixture(t, func(o *apiOptions) {
		o.Joins = srv
		o.Audit = func(rec auditRecord) { f.audits = append(f.audits, rec) }
	})
	return f
}

func (f *joinsFixture) joins() relayext.JoinsState {
	f.t.Helper()
	w := f.do(http.MethodGet, relayext.PathJoins, "")
	if w.Code != http.StatusOK {
		f.t.Fatalf("GET /v1/joins status = %d: %s", w.Code, w.Body.String())
	}
	var st relayext.JoinsState
	decodeInto(f.t, w, &st)
	return st
}

// TestAPIJoinsCapability 接了 Joins 时能力列表含 joins.pause；没接时三个接口都不存在（404
// not_found）。
func TestAPIJoinsCapability(t *testing.T) {
	f := newJoinsFixture(t)
	var info relayext.Info
	decodeInto(t, f.do(http.MethodGet, relayext.PathInfo, ""), &info)
	want := []string{relayext.CapStatus, relayext.CapSessions, relayext.CapCertificates, relayext.CapJoinsPause, relayext.CapEvents}
	if !reflect.DeepEqual(info.Capabilities, want) {
		t.Fatalf("capabilities = %v，应为 %v", info.Capabilities, want)
	}

	none := newAPIFixture(t, nil)
	expectError(t, none.do(http.MethodGet, relayext.PathJoins, ""), http.StatusNotFound, relayext.CodeNotFound)
	expectError(t, none.do(http.MethodPost, relayext.PathJoinsPause, `{"ttl_sec":60}`), http.StatusNotFound, relayext.CodeNotFound)
	expectError(t, none.do(http.MethodPost, relayext.PathJoinsResume, `{}`), http.StatusNotFound, relayext.CodeNotFound)
}

// TestAPIJoinsPauseResume 暂停返回暂停后的状态并真正挡住 join，GET /v1/joins 一致；恢复后
// 放开。每个写操作一条审计。
func TestAPIJoinsPauseResume(t *testing.T) {
	f := newJoinsFixture(t)
	if st := f.joins(); st != (relayext.JoinsState{}) {
		t.Fatalf("初始状态 = %+v", st)
	}

	w := f.do(http.MethodPost, relayext.PathJoinsPause, `{"message":"maint","ttl_sec":180,"gen":5}`)
	if w.Code != http.StatusOK {
		t.Fatalf("pause status = %d: %s", w.Code, w.Body.String())
	}
	var st relayext.JoinsState
	decodeInto(t, w, &st)
	want := relayext.JoinsState{Paused: true, Message: "maint", RemainingSec: 180, MaxGen: 5}
	if st != want {
		t.Fatalf("pause 响应 = %+v，应为 %+v", st, want)
	}
	if !f.srv.JoinsPaused() {
		t.Fatal("暂停后 relay 应拒绝新的 join")
	}
	if got := f.joins(); got != want {
		t.Fatalf("GET /v1/joins = %+v，应为 %+v", got, want)
	}

	w = f.do(http.MethodPost, relayext.PathJoinsResume, `{"gen":6}`)
	decodeInto(t, w, &st)
	if w.Code != http.StatusOK || st != (relayext.JoinsState{MaxGen: 6}) {
		t.Fatalf("resume status=%d 响应 = %+v", w.Code, st)
	}
	if f.srv.JoinsPaused() {
		t.Fatal("恢复后 relay 应接受新的 join")
	}
	wantAudits := []auditRecord{{Op: "joins.pause", Status: http.StatusOK}, {Op: "joins.resume", Status: http.StatusOK}}
	if !reflect.DeepEqual(f.audits, wantAudits) {
		t.Fatalf("审计 = %+v，应为 %+v", f.audits, wantAudits)
	}
}

// TestAPIJoinsTTLRange ttl_sec 只收 10–600，范围外 400 invalid_argument 且不暂停。
func TestAPIJoinsTTLRange(t *testing.T) {
	f := newJoinsFixture(t)
	for _, ttl := range []string{"0", "9", "601", "-1", "86400"} {
		e := expectError(t, f.do(http.MethodPost, relayext.PathJoinsPause, `{"ttl_sec":`+ttl+`}`),
			http.StatusBadRequest, relayext.CodeInvalidArgument)
		if e.Error != "ttl_sec must be between 10 and 600" {
			t.Fatalf("ttl %s: error = %q", ttl, e.Error)
		}
		if got := f.lastAudit(); got != (auditRecord{Op: "joins.pause", Status: http.StatusBadRequest}) {
			t.Fatalf("ttl %s: 审计 = %+v", ttl, got)
		}
	}
	if f.srv.JoinsPaused() {
		t.Fatal("ttl 非法时不应暂停")
	}
	for _, ttl := range []int{10, 600} {
		w := f.do(http.MethodPost, relayext.PathJoinsPause, `{"ttl_sec":`+strconv.Itoa(ttl)+`}`)
		var st relayext.JoinsState
		decodeInto(t, w, &st)
		if w.Code != http.StatusOK || !st.Paused || st.RemainingSec != ttl {
			t.Fatalf("ttl %d: status=%d 响应 = %+v", ttl, w.Code, st)
		}
	}
}

// TestAPIJoinsGenRange gen 超过 2^53−1 时 400 invalid_argument、不改变状态；上限本身可用。
func TestAPIJoinsGenRange(t *testing.T) {
	f := newJoinsFixture(t)
	over := strconv.FormatUint(relayext.MaxJoinsGen+1, 10)
	max := strconv.FormatUint(relayext.MaxJoinsGen, 10)
	for _, c := range []struct{ path, body string }{
		{relayext.PathJoinsPause, `{"ttl_sec":60,"gen":` + over + `}`},
		{relayext.PathJoinsResume, `{"gen":` + over + `}`},
	} {
		e := expectError(t, f.do(http.MethodPost, c.path, c.body), http.StatusBadRequest, relayext.CodeInvalidArgument)
		if e.Error != "gen must not exceed "+max {
			t.Fatalf("%s: error = %q", c.path, e.Error)
		}
	}
	if st := f.joins(); st.Paused || st.MaxGen != 0 {
		t.Fatalf("gen 超限时不应改变状态：%+v", st)
	}
	// 负数、小数、超出 uint64 的数都不是合法代次：按请求体非法处理。
	for _, g := range []string{"-1", "1.5", "18446744073709551616"} {
		expectError(t, f.do(http.MethodPost, relayext.PathJoinsResume, `{"gen":`+g+`}`), http.StatusBadRequest, relayext.CodeInvalidArgument)
	}
	w := f.do(http.MethodPost, relayext.PathJoinsPause, `{"ttl_sec":60,"gen":`+max+`}`)
	var st relayext.JoinsState
	decodeInto(t, w, &st)
	if w.Code != http.StatusOK || st.MaxGen != relayext.MaxJoinsGen {
		t.Fatalf("gen=2^53-1: status=%d 响应 = %+v", w.Code, st)
	}
}

// TestAPIJoinsStaleGen 代次小于已见最大值：409 stale_gen，响应体带 max_gen，状态不变；不带
// gen 的请求不检查也不更新最大值。
func TestAPIJoinsStaleGen(t *testing.T) {
	f := newJoinsFixture(t)
	if w := f.do(http.MethodPost, relayext.PathJoinsPause, `{"ttl_sec":120,"gen":10}`); w.Code != http.StatusOK {
		t.Fatalf("pause status = %d: %s", w.Code, w.Body.String())
	}
	for _, c := range []struct{ path, body string }{
		{relayext.PathJoinsResume, `{"gen":9}`},
		{relayext.PathJoinsPause, `{"ttl_sec":60,"gen":9}`},
	} {
		w := f.do(http.MethodPost, c.path, c.body)
		e := expectError(t, w, http.StatusConflict, relayext.CodeStaleGen)
		var body relayext.StaleGenResponse
		decodeInto(t, w, &body)
		if body.MaxGen != 10 || e.Error != "stale gen" {
			t.Fatalf("%s: 响应 = %s", c.path, w.Body.String())
		}
		if got := f.lastAudit(); got.Status != http.StatusConflict {
			t.Fatalf("%s: 审计 = %+v", c.path, got)
		}
	}
	if st := f.joins(); !st.Paused || st.RemainingSec != 120 || st.MaxGen != 10 {
		t.Fatalf("stale_gen 不应改变状态：%+v", st)
	}
	w := f.do(http.MethodPost, relayext.PathJoinsResume, `{}`)
	var st relayext.JoinsState
	decodeInto(t, w, &st)
	if w.Code != http.StatusOK || st.Paused || st.MaxGen != 10 {
		t.Fatalf("不带 gen 的 resume：status=%d 响应 = %+v", w.Code, st)
	}
}

// TestAPIJoinsStrictBody 暂停 / 恢复的请求体严格解析：未知字段、多余内容、空请求体、非 JSON
// 400 invalid request body，超过 4 KiB 413；都审计、都不改变状态。
func TestAPIJoinsStrictBody(t *testing.T) {
	f := newJoinsFixture(t)
	big := `{"ttl_sec":60,"message":"` + strings.Repeat("x", 4<<10) + `"}`
	cases := []struct {
		name, path, body string
		status           int
		msg              string
	}{
		{"pause unknown field", relayext.PathJoinsPause, `{"ttl_sec":60,"surprise":1}`, http.StatusBadRequest, "invalid request body"},
		{"pause trailing", relayext.PathJoinsPause, `{"ttl_sec":60} {}`, http.StatusBadRequest, "invalid request body"},
		{"pause empty", relayext.PathJoinsPause, ``, http.StatusBadRequest, "invalid request body"},
		{"pause too large", relayext.PathJoinsPause, big, http.StatusRequestEntityTooLarge, "request body too large"},
		{"resume unknown field", relayext.PathJoinsResume, `{"gen":1,"ttl_sec":60}`, http.StatusBadRequest, "invalid request body"},
		{"resume not json", relayext.PathJoinsResume, `gen=1`, http.StatusBadRequest, "invalid request body"},
	}
	for _, c := range cases {
		e := expectError(t, f.do(http.MethodPost, c.path, c.body), c.status, relayext.CodeInvalidArgument)
		if e.Error != c.msg {
			t.Errorf("%s: error = %q，应为 %q", c.name, e.Error, c.msg)
		}
		if got := f.lastAudit(); got.Status != c.status {
			t.Errorf("%s: 审计 = %+v", c.name, got)
		}
	}
	if st := f.joins(); st != (relayext.JoinsState{}) {
		t.Fatalf("非法请求体不应改变状态：%+v", st)
	}
}

// lastAudit 返回最后一条审计记录。
func (f *joinsFixture) lastAudit() auditRecord {
	f.t.Helper()
	if len(f.audits) == 0 {
		f.t.Fatal("没有审计记录")
	}
	return f.audits[len(f.audits)-1]
}
