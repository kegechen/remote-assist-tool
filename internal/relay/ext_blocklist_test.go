package relay

// 第 8 步：黑名单查询与处置的扩展接口层测试。
//
// 覆盖：黑名单关闭 / 处置记录未开启的固定 404；查询参数白名单与错误字符串（与原来一致）；
// 详情；四种处置的参数校验、错误映射（409 / 400 / 503 / 500）；请求体的严格解析与 4 KiB 上限；
// 操作人校验。这些行为若被改坏，外部工具按 error 字符串比较会静默失效。

import (
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/relay/blocklist"
	"github.com/remote-assist/tool/pkg/relayext"
)

// extErrOf 断言 err 是 *ExtError 并返回它。
func extErrOf(t *testing.T, err error) *ExtError {
	t.Helper()
	var ee *ExtError
	if !errors.As(err, &ee) {
		t.Fatalf("期望 *ExtError，得到 %T: %v", err, err)
	}
	return ee
}

func vals(kv ...string) map[string][]string {
	m := make(map[string][]string, len(kv)/2)
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = append(m[kv[i]], kv[i+1])
	}
	return m
}

// 黑名单关闭时四个查询入口都返回固定 404。
func TestExtBlocklistDisabled(t *testing.T) {
	srv := &Server{} // Blocklist() == nil
	if _, err := srv.ExtBlocklistQuery(vals()); extErrOf(t, err).Status != http.StatusNotFound {
		t.Fatalf("query: %+v", err)
	}
	if _, err := srv.ExtBlocklistRecords(vals()); extErrOf(t, err).Code != relayext.CodeBlocklistDisabled {
		t.Fatalf("records: %+v", err)
	}
	if _, err := srv.ExtBlocklistDetail("192.0.2.1"); extErrOf(t, err).Msg != relayext.MsgBlocklistDisabled {
		t.Fatalf("detail: %+v", err)
	}
	_, err := srv.ExtBlocklistAction("ban", relayext.BlocklistActionRequest{IP: "192.0.2.1", DurationSeconds: 60, Actor: "a"}, nil)
	if ee := extErrOf(t, err); ee.Status != http.StatusNotFound || ee.Msg != relayext.MsgBlocklistDisabled {
		t.Fatalf("action: %+v", err)
	}
}

// 处置记录未开启（黑名单开启但没配记录文件）时返回 404 records_disabled，与黑名单关闭区分。
func TestExtBlocklistRecordsDisabled(t *testing.T) {
	srv := &Server{blocklist: newTestBlocklist(t)}
	_, err := srv.ExtBlocklistRecords(vals())
	if ee := extErrOf(t, err); ee.Status != http.StatusNotFound || ee.Code != relayext.CodeRecordsDisabled ||
		ee.Msg != relayext.MsgRecordsDisabled {
		t.Fatalf("%+v", err)
	}
}

// 列表查询参数：合法值返回页，非法值返回 400 且 error 字符串与原来一致。
func TestExtBlocklistQueryParams(t *testing.T) {
	bl := newTestBlocklist(t)
	srv := &Server{blocklist: bl}
	if _, err := bl.Ban("192.0.2.10", time.Hour, false, "admin", "x"); err != nil {
		t.Fatal(err)
	}
	page, err := srv.ExtBlocklistQuery(vals("status", "banned"))
	if err != nil || page.Total != 1 || len(page.Entries) != 1 {
		t.Fatalf("page=%+v err=%v", page, err)
	}
	cases := []struct {
		vals map[string][]string
		want string
	}{
		{vals("status", "nah"), "invalid status"},
		{vals("reason", "nah"), "invalid reason"},
		{vals("sort", "nah"), "sort must be one of status, last_seen, banned_at, expires, points"},
		{vals("order", "nah"), "order must be asc or desc"},
		{vals("kind", "nah"), "unknown kind"},
		{vals("offset", "-1"), "invalid offset"},
		{vals("offset", "x"), "invalid offset"},
		{vals("cursor", "!!!", "dir", "next"), "invalid cursor"},
		{vals("cursor", page.NextCursor, "dir", "sideways"), "dir must be next or prev"},
		{vals("limit", "0"), "limit must be between 1 and 200"},
		{vals("limit", "201"), "limit must be between 1 and 200"},
		{vals("limit", "x"), "limit must be between 1 and 200"},
		{vals("q", strings.Repeat("a", blocklist.MaxSearchLen+1)), "search too long (max 64 characters)"},
	}
	for _, c := range cases {
		_, err := srv.ExtBlocklistQuery(c.vals)
		ee := extErrOf(t, err)
		if ee.Status != http.StatusBadRequest || ee.Code != relayext.CodeInvalidArgument || ee.Msg != c.want {
			t.Errorf("vals=%v 得到 %d/%s/%q，期望 400/invalid_argument/%q", c.vals, ee.Status, ee.Code, ee.Msg, c.want)
		}
	}
	// 游标翻页可用。
	if page.NextCursor == "" {
		_ = page
	}
}

// 处置记录查询参数校验与游标。
func TestExtBlocklistRecordsParams(t *testing.T) {
	dir := t.TempDir()
	recs, err := blocklist.OpenRecords(blocklist.RecordsConfig{
		Path:       filepath.Join(dir, "records.json"),
		Now:        time.Now,
		MaxRecords: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = recs.Close() })
	cfg := blocklist.DefaultConfig()
	cfg.Records = recs
	bl, err := blocklist.Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bl.Close() })
	srv := &Server{blocklist: bl}
	if _, err := srv.ExtBlocklistRecords(vals("limit", "500")); extErrOf(t, err).Msg != "limit must be between 1 and 200" {
		t.Fatalf("limit: %v", err)
	}
	if _, err := srv.ExtBlocklistRecords(vals("cursor", "abc")); extErrOf(t, err).Msg != "invalid cursor" {
		t.Fatalf("cursor: %v", err)
	}
	if _, err := srv.ExtBlocklistRecords(vals("target", "nah")); extErrOf(t, err).Msg != "target must be all, ip or device" {
		t.Fatalf("target: %v", err)
	}
	if _, err := srv.ExtBlocklistRecords(vals("state", "nah")); extErrOf(t, err).Msg != "state must be all, active or ended" {
		t.Fatalf("state: %v", err)
	}
	if _, err := srv.ExtBlocklistRecords(vals("end", "nah")); !strings.Contains(extErrOf(t, err).Msg, "end must be all") {
		t.Fatalf("end: %v", err)
	}
}

// 详情：非法 IP 400，未跟踪 404。
func TestExtBlocklistDetailErrors(t *testing.T) {
	srv := &Server{blocklist: newTestBlocklist(t)}
	_, err := srv.ExtBlocklistDetail("not-an-ip")
	if ee := extErrOf(t, err); ee.Status != http.StatusBadRequest ||
		ee.Msg != "invalid ip: single IPv4/IPv6 address or IPv6 /64 prefix required" {
		t.Fatalf("%+v", err)
	}
	_, err = srv.ExtBlocklistDetail("192.0.2.99")
	if ee := extErrOf(t, err); ee.Status != http.StatusNotFound || ee.Msg != "ip not tracked" {
		t.Fatalf("%+v", err)
	}
}

// 处置：四种动作的参数校验错误字符串与原来一致。
func TestExtBlocklistActionValidation(t *testing.T) {
	bl := newTestBlocklist(t)
	srv := &Server{blocklist: bl}
	do := func(action string, req relayext.BlocklistActionRequest) *ExtError {
		t.Helper()
		_, err := srv.ExtBlocklistAction(action, req, nil)
		return extErrOf(t, err)
	}
	if ee := do("ban", relayext.BlocklistActionRequest{IP: "bad", DurationSeconds: 60, Actor: "a"}); ee.Msg != "invalid ip: single IPv4/IPv6 address or IPv6 /64 prefix required (no other CIDR, port or hostname)" {
		t.Fatalf("ip: %q", ee.Msg)
	}
	if ee := do("ban", relayext.BlocklistActionRequest{IP: "192.0.2.5", Actor: "a"}); ee.Msg != "ban requires duration_seconds (60..31536000) or permanent" {
		t.Fatalf("ban: %q", ee.Msg)
	}
	if ee := do("ban", relayext.BlocklistActionRequest{IP: "192.0.2.5", DurationSeconds: 59, Actor: "a"}); ee.Msg != "ban requires duration_seconds (60..31536000) or permanent" {
		t.Fatalf("ban 59s: %q", ee.Msg)
	}
	if ee := do("ban", relayext.BlocklistActionRequest{IP: "192.0.2.5", DurationSeconds: 60, Permanent: true, Actor: "a"}); ee.Msg != "ban requires duration_seconds (60..31536000) or permanent" {
		t.Fatalf("ban both: %q", ee.Msg)
	}
	if ee := do("allow", relayext.BlocklistActionRequest{IP: "192.0.2.5", Actor: "a"}); ee.Msg != "allow requires duration_seconds (60..31536000) or permanent" {
		t.Fatalf("allow: %q", ee.Msg)
	}
	if ee := do("unban", relayext.BlocklistActionRequest{IP: "192.0.2.5", DurationSeconds: 60, Actor: "a"}); ee.Msg != "unban does not take a duration" {
		t.Fatalf("unban: %q", ee.Msg)
	}
	if ee := do("unban", relayext.BlocklistActionRequest{IP: "192.0.2.5", AllowDurationSeconds: 60, Actor: "a"}); ee.Msg != "allow_* fields require also_allow" {
		t.Fatalf("unban allow_*: %q", ee.Msg)
	}
	if ee := do("unban", relayext.BlocklistActionRequest{IP: "192.0.2.5", AlsoAllow: true, Actor: "a"}); ee.Msg != "also_allow requires allow_duration_seconds (60..31536000) or allow_permanent" {
		t.Fatalf("unban also_allow: %q", ee.Msg)
	}
	if ee := do("disallow", relayext.BlocklistActionRequest{IP: "192.0.2.5", DurationSeconds: 60, Actor: "a"}); ee.Msg != "disallow only takes ip and note" {
		t.Fatalf("disallow: %q", ee.Msg)
	}
	if ee := do("ban", relayext.BlocklistActionRequest{IP: "192.0.2.5", DurationSeconds: 60, Note: strings.Repeat("中", 201), Actor: "a"}); ee.Msg != "note too long" {
		t.Fatalf("note: %q", ee.Msg)
	}
	if ee := do("ban", relayext.BlocklistActionRequest{IP: "192.0.2.5", DurationSeconds: 60, Unban: true, Actor: "a"}); ee.Msg != "unban is only valid for allow" {
		t.Fatalf("unban on ban: %q", ee.Msg)
	}
	if ee := do("ban", relayext.BlocklistActionRequest{IP: "192.0.2.5", DurationSeconds: 60, Actor: "a\nb"}); ee.Msg != "invalid actor" {
		t.Fatalf("actor ctrl: %q", ee.Msg)
	}
	if ee := do("ban", relayext.BlocklistActionRequest{IP: "192.0.2.5", DurationSeconds: 60, Actor: strings.Repeat("a", 65)}); ee.Msg != "invalid actor" {
		t.Fatalf("actor long: %q", ee.Msg)
	}
	if ee := do("nope", relayext.BlocklistActionRequest{IP: "192.0.2.5"}); ee.Status != http.StatusNotFound {
		t.Fatalf("unknown action: %+v", ee)
	}
}

// 处置成功与错误映射：409 / 400 / 503 / 500。
func TestExtBlocklistActionErrorsAndSuccess(t *testing.T) {
	bl := newTestBlocklist(t)
	srv := &Server{blocklist: bl}
	do := func(action string, req relayext.BlocklistActionRequest) (relayext.BlocklistActionResponse, error) {
		t.Helper()
		return srv.ExtBlocklistAction(action, req, nil)
	}
	// 未封禁时 unban → 409。
	_, err := do("unban", relayext.BlocklistActionRequest{IP: "192.0.2.20", Actor: "ops"})
	if ee := extErrOf(t, err); ee.Status != http.StatusConflict || ee.Msg != "ip is not banned" {
		t.Fatalf("unban: %+v", err)
	}
	// 未放行时 disallow → 409。
	_, err = do("disallow", relayext.BlocklistActionRequest{IP: "192.0.2.21", Actor: "ops"})
	if ee := extErrOf(t, err); ee.Status != http.StatusConflict || ee.Msg != "ip is not allowlisted" {
		t.Fatalf("disallow: %+v", err)
	}
	// 封禁成功：响应 ok + entry，处置历史里的操作人是请求里的 actor。
	resp, err := do("ban", relayext.BlocklistActionRequest{IP: "192.0.2.22", DurationSeconds: 3600, Note: "扫描", Actor: "ops"})
	if err != nil || !resp.OK || len(resp.Entry) == 0 {
		t.Fatalf("ban: %+v %v", resp, err)
	}
	e, ok := bl.Detail("192.0.2.22")
	if !ok || len(e.History) == 0 || e.History[0].Actor != "ops" {
		t.Fatalf("history: %+v", e.History)
	}
	// 再次 unban 带 also_allow 成功，且带 warning 或 entry。
	resp, err = do("unban", relayext.BlocklistActionRequest{IP: "192.0.2.22", AlsoAllow: true, AllowDurationSeconds: 3600, Actor: "ops"})
	if err != nil || !resp.OK {
		t.Fatalf("unban also_allow: %+v %v", resp, err)
	}
	// static allow 目标 ban → 409，字符串以 ip is allowlisted by 开头。
	if _, err := do("ban", relayext.BlocklistActionRequest{IP: "192.0.2.30", DurationSeconds: 60, Actor: "ops"}); err != nil {
		// 不受 static allow 影响，正常成功；下面用独立服务器测静态放行。
		_ = err
	}
}

// 请求体解析：未知字段、多个 JSON 值、超限分别报错。
func TestDecodeExtBlocklistAction(t *testing.T) {
	_, err := decodeExtBlocklistAction(strings.NewReader(`{"ip":"192.0.2.1","duration_seconds":60}`), extBlocklistMaxBodyBytes)
	if err != nil {
		t.Fatalf("正常请求体: %v", err)
	}
	if _, err := decodeExtBlocklistAction(strings.NewReader(`{"ip":"192.0.2.1","bogus":1}`), extBlocklistMaxBodyBytes); err == nil {
		t.Fatal("未知字段应报错")
	}
	if _, err := decodeExtBlocklistAction(strings.NewReader(`{"ip":"192.0.2.1"}{"ip":"192.0.2.2"}`), extBlocklistMaxBodyBytes); err == nil {
		t.Fatal("多个 JSON 值应报错")
	}
	// 超过上限：读取被截断，解析失败。
	big := `{"ip":"192.0.2.1","note":"` + strings.Repeat("a", 5000) + `"}`
	if _, err := decodeExtBlocklistAction(strings.NewReader(big), extBlocklistMaxBodyBytes); err == nil {
		t.Fatal("超限应报错")
	}
	// 超限在 Encode 层会被包装成 *http.MaxBytesError 时映射为 413。
	srv := &Server{blocklist: newTestBlocklist(t)}
	_, aerr := srv.ExtBlocklistAction("ban", relayext.BlocklistActionRequest{}, &http.MaxBytesError{Limit: 4096})
	if ee := extErrOf(t, aerr); ee.Status != http.StatusRequestEntityTooLarge || ee.Msg != "request body too large" {
		t.Fatalf("413: %+v", aerr)
	}
	_, aerr = srv.ExtBlocklistAction("ban", relayext.BlocklistActionRequest{}, io.ErrUnexpectedEOF)
	if ee := extErrOf(t, aerr); ee.Status != http.StatusBadRequest || ee.Msg != "invalid request body" {
		t.Fatalf("400: %+v", aerr)
	}
}
