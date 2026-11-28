package extapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/remote-assist/tool/pkg/relayext"
)

// eventsURI 拼 GET /v1/events 的查询串（键值成对给出）。
func eventsURI(kv ...string) string {
	var b strings.Builder
	b.WriteString(relayext.PathEvents)
	for i := 0; i+1 < len(kv); i += 2 {
		if i == 0 {
			b.WriteByte('?')
		} else {
			b.WriteByte('&')
		}
		b.WriteString(kv[i] + "=" + kv[i+1])
	}
	return b.String()
}

func u64(n uint64) string { return strconv.FormatUint(n, 10) }

// TestAPIEventsCapability 有事件日志时能力列表最后是 events；没有时 /v1/events 与确认接口
// 不存在（404 not_found），/v1/info 的 events 为零值。
func TestAPIEventsCapability(t *testing.T) {
	f := newAPIFixture(t, nil)
	var info relayext.Info
	decodeInto(t, f.do(http.MethodGet, relayext.PathInfo, ""), &info)
	want := []string{relayext.CapStatus, relayext.CapSessions, relayext.CapCertificates, relayext.CapEvents}
	if !reflect.DeepEqual(info.Capabilities, want) {
		t.Fatalf("capabilities = %v，应为 %v", info.Capabilities, want)
	}

	none := newAPIFixture(t, func(o *apiOptions) { o.Events = nil })
	info = relayext.Info{}
	decodeInto(t, none.do(http.MethodGet, relayext.PathInfo, ""), &info)
	if info.Events != (relayext.EventLogInfo{}) {
		t.Fatalf("没有事件日志时 events = %+v", info.Events)
	}
	for _, c := range info.Capabilities {
		if c == relayext.CapEvents {
			t.Fatal("没有事件日志时不应报 events 能力")
		}
	}
	expectError(t, none.do(http.MethodGet, eventsURI("after", "0"), ""), http.StatusNotFound, relayext.CodeNotFound)
	expectError(t, none.do(http.MethodPost, relayext.PathEventsAck, `{"log_id":"x","seq":1}`), http.StatusNotFound, relayext.CodeNotFound)
}

// TestAPIEventsRead 首次读取可省 log_id（after=0）；之后按 log_id + after + limit 分页。
func TestAPIEventsRead(t *testing.T) {
	f := newAPIFixture(t, nil)
	feed(t, f.log, relayext.EventConn, connEvent("192.0.2.20"))
	head := feed(t, f.log, relayext.EventConn, connEvent("192.0.2.21"))

	w := f.do(http.MethodGet, eventsURI("after", "0"), "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	var page relayext.EventsPage
	decodeInto(t, w, &page)
	if page.LogID != f.log.LogID() || page.Head != head || len(page.Events) != int(head) || page.Gap != nil {
		t.Fatalf("page = %+v", page)
	}
	if page.Events[len(page.Events)-1].Seq != head || page.Events[0].Type != relayext.EventRelayStarted {
		t.Fatalf("events = %+v", page.Events)
	}

	page = relayext.EventsPage{}
	decodeInto(t, f.do(http.MethodGet, eventsURI("log_id", f.log.LogID(), "after", u64(head-2), "limit", "1"), ""), &page)
	if len(page.Events) != 1 || page.Events[0].Seq != head-1 {
		t.Fatalf("after=%d limit=1 的 events = %+v", head-2, page.Events)
	}

	// 读到头：events 为空数组（不是 null）。
	w = f.do(http.MethodGet, eventsURI("log_id", f.log.LogID(), "after", u64(head)), "")
	if !strings.Contains(w.Body.String(), `"events":[]`) {
		t.Fatalf("读到头时应返回空数组：%s", w.Body.String())
	}
}

// TestAPIEventsParams limit 1–1000、wait 0–30、after 为非负整数，否则 400 invalid_argument。
func TestAPIEventsParams(t *testing.T) {
	f := newAPIFixture(t, nil)
	id := f.log.LogID()
	cases := []struct {
		kv  []string
		msg string
	}{
		{[]string{"log_id", id, "after", "0", "limit", "0"}, "limit must be between 1 and 1000"},
		{[]string{"log_id", id, "after", "0", "limit", "1001"}, "limit must be between 1 and 1000"},
		{[]string{"log_id", id, "after", "0", "limit", "x"}, "limit must be between 1 and 1000"},
		{[]string{"log_id", id, "after", "0", "wait", "-1"}, "wait must be between 0 and 30"},
		{[]string{"log_id", id, "after", "0", "wait", "31"}, "wait must be between 0 and 30"},
		{[]string{"log_id", id, "after", "0", "wait", "1.5"}, "wait must be between 0 and 30"},
		{[]string{"log_id", id, "after", "-1"}, "invalid after"},
		{[]string{"log_id", id, "after", "x"}, "invalid after"},
	}
	for _, c := range cases {
		e := expectError(t, f.do(http.MethodGet, eventsURI(c.kv...), ""), http.StatusBadRequest, relayext.CodeInvalidArgument)
		if e.Error != c.msg {
			t.Errorf("%v: error = %q，应为 %q", c.kv, e.Error, c.msg)
		}
	}
	for _, kv := range [][]string{
		{"log_id", id, "after", "0", "limit", "1000", "wait", "0"},
		{"log_id", id, "after", "0", "limit", "1"},
		{"log_id", id}, // after 省略即 0
	} {
		if w := f.do(http.MethodGet, eventsURI(kv...), ""); w.Code != http.StatusOK {
			t.Errorf("%v: status = %d: %s", kv, w.Code, w.Body.String())
		}
	}
}

// TestAPIEventsLogReset log_id 不符、after 超过 head、省略 log_id 但 after≠0：409 log_reset，
// 响应体带当前 log_id / first / head。
func TestAPIEventsLogReset(t *testing.T) {
	f := newAPIFixture(t, nil)
	info := f.log.Info()
	for _, kv := range [][]string{
		{"log_id", "0123456789abcdef0123456789abcdef", "after", "0"},
		{"log_id", info.LogID, "after", u64(info.Head + 1)},
		{"after", "1"},
	} {
		w := f.do(http.MethodGet, eventsURI(kv...), "")
		expectError(t, w, http.StatusConflict, relayext.CodeLogReset)
		var body relayext.LogResetResponse
		decodeInto(t, w, &body)
		if body.LogID != info.LogID || body.First != info.First || body.Head != info.Head || body.Error == "" {
			t.Fatalf("%v: 响应 = %s，当前 %+v", kv, w.Body.String(), info)
		}
	}
}

// TestAPIEventsWait 没有新事件时挂起最多 wait 秒；期间有新事件就立即返回。
func TestAPIEventsWait(t *testing.T) {
	f := newAPIFixture(t, nil)
	id, head := f.log.LogID(), f.log.Info().Head

	start := time.Now()
	var page relayext.EventsPage
	decodeInto(t, f.do(http.MethodGet, eventsURI("log_id", id, "after", u64(head), "wait", "1"), ""), &page)
	if d := time.Since(start); d < 900*time.Millisecond || len(page.Events) != 0 {
		t.Fatalf("wait=1 没有新事件：%v 后返回 %d 条，应挂起约 1 秒后返回空页", d, len(page.Events))
	}

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- f.do(http.MethodGet, eventsURI("log_id", id, "after", u64(head), "wait", "30"), "") }()
	time.Sleep(50 * time.Millisecond)
	feed(t, f.log, relayext.EventConn, connEvent("192.0.2.22"))
	select {
	case w := <-done:
		page = relayext.EventsPage{}
		decodeInto(t, w, &page)
		if len(page.Events) != 1 || page.Events[0].Seq != head+1 {
			t.Fatalf("挂起期间的新事件 = %+v", page.Events)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("有新事件时挂起的读取应立即返回")
	}
}

// TestAPIEventsWaitCanceled 调用方断开（请求上下文结束）时挂起的读取立即结束，不占到 wait。
func TestAPIEventsWaitCanceled(t *testing.T) {
	f := newAPIFixture(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	r := httptest.NewRequest(http.MethodGet, eventsURI("log_id", f.log.LogID(), "after", u64(f.log.Info().Head), "wait", "30"), nil).WithContext(ctx)
	done := make(chan struct{})
	go func() {
		f.api.ServeHTTP(httptest.NewRecorder(), r)
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("请求上下文结束后挂起的读取应立即返回")
	}
}

// TestAPIEventsAck 确认推进游标；小于已确认值无操作；超过 head 400；log_id 不符 409
// log_reset；请求体严格解析。
func TestAPIEventsAck(t *testing.T) {
	f := newAPIFixture(t, nil)
	head := feed(t, f.log, relayext.EventConn, connEvent("192.0.2.23"))
	id := f.log.LogID()
	ack := func(body string) *httptest.ResponseRecorder {
		return f.do(http.MethodPost, relayext.PathEventsAck, body)
	}

	w := ack(`{"log_id":"` + id + `","seq":` + u64(head) + `}`)
	var info relayext.EventLogInfo
	decodeInto(t, w, &info)
	if w.Code != http.StatusOK || info.Acked != head || f.log.Info().Acked != head {
		t.Fatalf("ack status=%d 响应 = %+v", w.Code, info)
	}
	if w := ack(`{"log_id":"` + id + `","seq":1}`); w.Code != http.StatusOK || f.log.Info().Acked != head {
		t.Fatalf("较小的确认应无操作：status=%d acked=%d", w.Code, f.log.Info().Acked)
	}
	e := expectError(t, ack(`{"log_id":"`+id+`","seq":`+u64(head+1)+`}`), http.StatusBadRequest, relayext.CodeInvalidArgument)
	if e.Error != "seq beyond head" {
		t.Fatalf("超过 head：error = %q", e.Error)
	}
	w = ack(`{"log_id":"0123456789abcdef0123456789abcdef","seq":1}`)
	expectError(t, w, http.StatusConflict, relayext.CodeLogReset)
	var reset relayext.LogResetResponse
	decodeInto(t, w, &reset)
	if reset.LogID != id || reset.Head != head {
		t.Fatalf("log_reset 响应 = %s", w.Body.String())
	}
	expectError(t, ack(`{"log_id":"`+id+`","seq":1,"x":1}`), http.StatusBadRequest, relayext.CodeInvalidArgument)
	expectError(t, ack(`{"log_id":"`+id+`","seq":-1}`), http.StatusBadRequest, relayext.CodeInvalidArgument)
	e = expectError(t, ack(`{"log_id":"`+strings.Repeat("a", 4<<10)+`","seq":1}`), http.StatusRequestEntityTooLarge, relayext.CodeInvalidArgument)
	if e.Error != "request body too large" {
		t.Fatalf("超限：error = %q", e.Error)
	}
}
