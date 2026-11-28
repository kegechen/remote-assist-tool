package extapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/logger"
	"github.com/remote-assist/tool/internal/relay"
	"github.com/remote-assist/tool/internal/relay/blocklist"
	"github.com/remote-assist/tool/pkg/relayext"
)

// blocklistFixture 在处理器测试环境里接上一个真实的 relay.Server 与纯内存黑名单（不启动
// 监听），黑名单查询与处置走 relay 包的真实实现；写操作的审计记录被收集起来。
type blocklistFixture struct {
	*apiFixture
	bl     *blocklist.List
	audits []auditRecord
}

func newBlocklistFixture(t *testing.T, withRecords bool) *blocklistFixture {
	t.Helper()
	cfg := blocklist.DefaultConfig()
	if withRecords {
		recs, err := blocklist.OpenRecords(blocklist.RecordsConfig{})
		if err != nil {
			t.Fatalf("open records: %v", err)
		}
		t.Cleanup(func() { _ = recs.Close() })
		cfg.Records = recs
	}
	bl, err := blocklist.Open(cfg)
	if err != nil {
		t.Fatalf("open blocklist: %v", err)
	}
	t.Cleanup(func() { _ = bl.Close() })
	srv, err := relay.NewServer(&relay.Config{Blocklist: bl})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	f := &blocklistFixture{bl: bl}
	f.apiFixture = newAPIFixture(t, func(o *apiOptions) {
		o.Blocklist = srv
		o.Audit = func(rec auditRecord) { f.audits = append(f.audits, rec) }
	})
	return f
}

// lastAudit 返回最后一条审计记录。
func (f *blocklistFixture) lastAudit() auditRecord {
	f.t.Helper()
	if len(f.audits) == 0 {
		f.t.Fatal("没有审计记录")
	}
	return f.audits[len(f.audits)-1]
}

// TestAPIInfoBlocklistCapabilities 黑名单开着时能力列表含 blocklist 与 blocklist.manage。
func TestAPIInfoBlocklistCapabilities(t *testing.T) {
	f := newBlocklistFixture(t, false)
	var info relayext.Info
	decodeInto(t, f.do(http.MethodGet, relayext.PathInfo, ""), &info)
	want := []string{relayext.CapStatus, relayext.CapSessions, relayext.CapCertificates,
		relayext.CapBlocklist, relayext.CapBlocklistManage, relayext.CapEvents}
	if strings.Join(info.Capabilities, ",") != strings.Join(want, ",") {
		t.Fatalf("capabilities = %v，应为 %v", info.Capabilities, want)
	}
}

// TestAPIBlocklistQuery GET /v1/blocklist 把查询串原样交给 relay，参数错误的 error 字符串
// 与原来的 Web API 相同。
func TestAPIBlocklistQuery(t *testing.T) {
	f := newBlocklistFixture(t, false)
	if _, err := f.bl.Ban("192.0.2.7", time.Hour, false, "op-a", "test"); err != nil {
		t.Fatalf("ban: %v", err)
	}
	w := f.do(http.MethodGet, relayext.PathBlocklist+"?status=banned&limit=10", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	var page blocklist.Page
	decodeInto(t, w, &page)
	if page.Limit != 10 || len(page.Entries) != 1 || page.Entries[0].IP != "192.0.2.7" {
		t.Fatalf("page = %+v", page)
	}
	e := expectError(t, f.do(http.MethodGet, relayext.PathBlocklist+"?status=bogus", ""), http.StatusBadRequest, relayext.CodeInvalidArgument)
	if e.Error != "invalid status" {
		t.Fatalf("error = %q，应为 invalid status", e.Error)
	}
}

// TestAPIBlocklistDetail GET /v1/blocklist/detail?ip=：命中返回条目，没跟踪 404，IP 非法 400。
func TestAPIBlocklistDetail(t *testing.T) {
	f := newBlocklistFixture(t, false)
	if _, err := f.bl.Ban("192.0.2.8", time.Hour, false, "op-a", "test"); err != nil {
		t.Fatalf("ban: %v", err)
	}
	w := f.do(http.MethodGet, relayext.PathBlocklistDetail+"?ip=192.0.2.8", "")
	var entry blocklist.EntryView
	decodeInto(t, w, &entry)
	if w.Code != http.StatusOK || entry.IP != "192.0.2.8" || entry.Status != "banned" {
		t.Fatalf("status=%d entry=%+v", w.Code, entry)
	}
	e := expectError(t, f.do(http.MethodGet, relayext.PathBlocklistDetail+"?ip=198.51.100.1", ""), http.StatusNotFound, relayext.CodeNotFound)
	if e.Error != "ip not tracked" {
		t.Fatalf("error = %q", e.Error)
	}
	expectError(t, f.do(http.MethodGet, relayext.PathBlocklistDetail+"?ip=nope", ""), http.StatusBadRequest, relayext.CodeInvalidArgument)
}

// TestAPIBlocklistRecords GET /v1/blocklist/records：没配处置记录时 404 records_disabled，
// 配了就返回分页。
func TestAPIBlocklistRecords(t *testing.T) {
	off := newBlocklistFixture(t, false)
	e := expectError(t, off.do(http.MethodGet, relayext.PathBlocklistRecords, ""), http.StatusNotFound, relayext.CodeRecordsDisabled)
	if e.Error != relayext.MsgRecordsDisabled {
		t.Fatalf("error = %q，应为 %q", e.Error, relayext.MsgRecordsDisabled)
	}

	on := newBlocklistFixture(t, true)
	if _, err := on.bl.Ban("192.0.2.9", time.Hour, false, "op-a", "test"); err != nil {
		t.Fatalf("ban: %v", err)
	}
	w := on.do(http.MethodGet, relayext.PathBlocklistRecords+"?limit=5", "")
	var page blocklist.RecordPage
	decodeInto(t, w, &page)
	if w.Code != http.StatusOK || page.Limit != 5 || len(page.Records) != 1 {
		t.Fatalf("status=%d page=%+v", w.Code, page)
	}
}

// TestAPIBlocklistBanAndAudit 处置成功返回 {ok, entry}，操作人取请求里的 actor；每个写操作
// 写一条审计（操作、actor、目标 IP、状态码）。
func TestAPIBlocklistBanAndAudit(t *testing.T) {
	f := newBlocklistFixture(t, false)
	w := f.do(http.MethodPost, relayext.PathBlocklistBan, `{"ip":"192.0.2.10","duration_seconds":3600,"note":"n1","actor":"op-alice"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	var resp relayext.BlocklistActionResponse
	decodeInto(t, w, &resp)
	var entry blocklist.EntryView
	if err := json.Unmarshal(resp.Entry, &entry); err != nil || !resp.OK || entry.Status != "banned" {
		t.Fatalf("resp = %s (%v)", w.Body.String(), err)
	}
	if len(entry.History) == 0 || entry.History[len(entry.History)-1].Actor != "op-alice" {
		t.Fatalf("处置历史的操作人应为 actor：%+v", entry.History)
	}
	want := auditRecord{Op: "blocklist.ban", Actor: "op-alice", IP: "192.0.2.10", Status: http.StatusOK}
	if got := f.lastAudit(); got != want {
		t.Fatalf("审计 = %+v，应为 %+v", got, want)
	}

	// 没被封的解禁：409，error 字符串与 blocklist 包相同；同样审计。
	e := expectError(t, f.do(http.MethodPost, relayext.PathBlocklistUnban, `{"ip":"198.51.100.2","actor":"op-bob"}`),
		http.StatusConflict, relayext.CodeConflict)
	if e.Error != blocklist.ErrNotBanned.Error() {
		t.Fatalf("error = %q", e.Error)
	}
	want = auditRecord{Op: "blocklist.unban", Actor: "op-bob", IP: "198.51.100.2", Status: http.StatusConflict}
	if got := f.lastAudit(); got != want {
		t.Fatalf("审计 = %+v，应为 %+v", got, want)
	}
	if len(f.audits) != 2 {
		t.Fatalf("应有 2 条审计，得到 %d", len(f.audits))
	}
}

// TestAPIBlocklistAllowDisallow allow / disallow 两个处置也接通。
func TestAPIBlocklistAllowDisallow(t *testing.T) {
	f := newBlocklistFixture(t, false)
	if w := f.do(http.MethodPost, relayext.PathBlocklistAllow, `{"ip":"203.0.113.5","permanent":true,"actor":"op-a"}`); w.Code != http.StatusOK {
		t.Fatalf("allow status = %d: %s", w.Code, w.Body.String())
	}
	if w := f.do(http.MethodPost, relayext.PathBlocklistDisallow, `{"ip":"203.0.113.5","actor":"op-a"}`); w.Code != http.StatusOK {
		t.Fatalf("disallow status = %d: %s", w.Code, w.Body.String())
	}
	if len(f.audits) != 2 || f.audits[0].Op != "blocklist.allow" || f.audits[1].Op != "blocklist.disallow" {
		t.Fatalf("审计 = %+v", f.audits)
	}
}

// TestAPIBlocklistStrictBody 处置请求体按原结构与 4 KiB 上限严格解析：未知字段、多余内容、
// 空请求体 400 invalid request body，超过 4 KiB 413；都审计。
func TestAPIBlocklistStrictBody(t *testing.T) {
	f := newBlocklistFixture(t, false)
	big := `{"ip":"192.0.2.11","note":"` + strings.Repeat("x", 4<<10) + `"}`
	cases := []struct {
		name   string
		body   string
		status int
		msg    string
	}{
		{"unknown field", `{"ip":"192.0.2.11","duration_seconds":3600,"surprise":1}`, http.StatusBadRequest, "invalid request body"},
		{"trailing value", `{"ip":"192.0.2.11","duration_seconds":3600} {}`, http.StatusBadRequest, "invalid request body"},
		{"empty", ``, http.StatusBadRequest, "invalid request body"},
		{"not json", `ip=192.0.2.11`, http.StatusBadRequest, "invalid request body"},
		{"too large", big, http.StatusRequestEntityTooLarge, "request body too large"},
	}
	for _, c := range cases {
		w := f.do(http.MethodPost, relayext.PathBlocklistBan, c.body)
		e := expectError(t, w, c.status, relayext.CodeInvalidArgument)
		if e.Error != c.msg {
			t.Errorf("%s: error = %q，应为 %q", c.name, e.Error, c.msg)
		}
		if got := f.lastAudit(); got.Op != "blocklist.ban" || got.Status != c.status {
			t.Errorf("%s: 审计 = %+v", c.name, got)
		}
	}
	if _, ok := f.bl.Detail("192.0.2.11"); ok {
		t.Fatal("非法请求体不应产生任何处置")
	}
	// 恰好 4 KiB 的请求体仍按内容校验（这里因为备注超长被拒，而不是因为大小）。
	exact := `{"ip":"192.0.2.11","duration_seconds":3600,"note":"`
	exact += strings.Repeat("y", 4<<10-len(exact)-2) + `"}`
	if len(exact) != 4<<10 {
		t.Fatalf("构造的请求体长 %d", len(exact))
	}
	e := expectError(t, f.do(http.MethodPost, relayext.PathBlocklistBan, exact), http.StatusBadRequest, relayext.CodeInvalidArgument)
	if e.Error != "note too long" {
		t.Fatalf("4 KiB 请求体 error = %q，应为 note too long", e.Error)
	}
}

// TestAPIBlocklistInvalidActor actor 含控制字符或超过 64 字节：400 invalid actor。
func TestAPIBlocklistInvalidActor(t *testing.T) {
	f := newBlocklistFixture(t, false)
	for _, actor := range []string{`op\nx`, strings.Repeat("a", 65)} {
		body := `{"ip":"192.0.2.12","duration_seconds":3600,"actor":"` + actor + `"}`
		e := expectError(t, f.do(http.MethodPost, relayext.PathBlocklistBan, body), http.StatusBadRequest, relayext.CodeInvalidArgument)
		if e.Error != "invalid actor" {
			t.Fatalf("actor %q: error = %q", actor, e.Error)
		}
	}
}

// TestAPIBlocklistDisabled 黑名单关闭时：能力列表不含黑名单，所有黑名单接口 404
// blocklist_disabled（error 与原来的 Web API 相同）；处置照样审计。
func TestAPIBlocklistDisabled(t *testing.T) {
	var audits []auditRecord
	f := newAPIFixture(t, func(o *apiOptions) {
		o.Audit = func(rec auditRecord) { audits = append(audits, rec) }
	})
	var info relayext.Info
	decodeInto(t, f.do(http.MethodGet, relayext.PathInfo, ""), &info)
	for _, c := range info.Capabilities {
		if c == relayext.CapBlocklist || c == relayext.CapBlocklistManage {
			t.Fatalf("黑名单关闭时不应有能力 %q", c)
		}
	}
	gets := []string{relayext.PathBlocklist, relayext.PathBlocklistDetail + "?ip=192.0.2.1", relayext.PathBlocklistRecords}
	for _, p := range gets {
		e := expectError(t, f.do(http.MethodGet, p, ""), http.StatusNotFound, relayext.CodeBlocklistDisabled)
		if e.Error != relayext.MsgBlocklistDisabled {
			t.Fatalf("%s: error = %q", p, e.Error)
		}
	}
	posts := []string{relayext.PathBlocklistBan, relayext.PathBlocklistUnban, relayext.PathBlocklistAllow, relayext.PathBlocklistDisallow}
	for _, p := range posts {
		expectError(t, f.do(http.MethodPost, p, `{"ip":"192.0.2.1","actor":"op-a"}`), http.StatusNotFound, relayext.CodeBlocklistDisabled)
	}
	if len(audits) != 4 || audits[0].Status != http.StatusNotFound {
		t.Fatalf("审计 = %+v", audits)
	}
}

// TestWriteAuditFormat 默认的审计写法：事件名 ext_request、source=ext，失败用 WARN；
// 过长的 actor / IP 截断。
func TestWriteAuditFormat(t *testing.T) {
	type call struct {
		level   logger.AuditLevel
		event   string
		message string
		details map[string]interface{}
	}
	var calls []call
	prev := auditLog
	auditLog = func(level logger.AuditLevel, event, message string, details map[string]interface{}) {
		calls = append(calls, call{level, event, message, details})
	}
	t.Cleanup(func() { auditLog = prev })

	writeAudit(auditRecord{Op: "blocklist.ban", Actor: "op-a", IP: "192.0.2.1", Status: 200})
	writeAudit(auditRecord{Op: "joins.pause", Actor: "", Status: 409})
	writeAudit(auditRecord{Op: "blocklist.ban", Actor: strings.Repeat("a", 300), IP: strings.Repeat("1", 300), Status: 400})
	if len(calls) != 3 {
		t.Fatalf("calls = %d", len(calls))
	}
	c := calls[0]
	if c.level != logger.AuditLevelInfo || c.event != "ext_request" {
		t.Fatalf("call = %+v", c)
	}
	want := map[string]interface{}{"op": "blocklist.ban", "actor": "op-a", "ip": "192.0.2.1", "status": 200, "source": "ext"}
	for k, v := range want {
		if c.details[k] != v {
			t.Fatalf("details[%s] = %v，应为 %v（%+v）", k, c.details[k], v, c.details)
		}
	}
	if calls[1].level != logger.AuditLevelWarn {
		t.Fatalf("失败的写操作应为 WARN：%+v", calls[1])
	}
	if _, ok := calls[1].details["ip"]; ok {
		t.Fatalf("没有目标 IP 时不应带 ip：%+v", calls[1].details)
	}
	if a, _ := calls[2].details["actor"].(string); len(a) > 64 {
		t.Fatalf("actor 应截断到 64 字节，得到 %d", len(a))
	}
	if ip, _ := calls[2].details["ip"].(string); len(ip) > 64 {
		t.Fatalf("ip 应截断到 64 字节，得到 %d", len(ip))
	}
}
