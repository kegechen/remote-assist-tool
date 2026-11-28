package extapi

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/remote-assist/tool/pkg/relayext"
)

// 事件读取与确认（方案 §4.3、§4.6.6）：GET /v1/events、POST /v1/events/ack。
//
// 读取语义（log_id、after、缺口、截页、挂起）都在 EventLog 里；这里只校验参数范围
// （limit 1–1000、wait 0–30 秒、after 为非负整数，范围外 400 invalid_argument），把
// *ResetError 写成 409 log_reset（响应体带当前 log_id / first / head），并让挂起的读取
// 在调用方断开时立即结束。确认不是对 relay 状态的处置，不写 ext_request 审计。

// maxEventsWaitSec 是长轮询挂起时长 wait 的上限（秒）。
const maxEventsWaitSec = 30

// 事件接口的固定错误文本。
var (
	msgEventsLimit = "limit must be between 1 and " + strconv.Itoa(maxPageEvents)
	msgEventsWait  = "wait must be between 0 and " + strconv.Itoa(maxEventsWaitSec)
)

const (
	msgEventsAfter = "invalid after"
	msgAckBeyond   = "seq beyond head"
)

func (a *api) registerEvents() {
	if a.opt.Events == nil {
		return
	}
	a.handle(http.MethodGet, relayext.PathEvents, a.handleEvents)
	a.handle(http.MethodPost, relayext.PathEventsAck, a.handleEventsAck)
	a.caps = append(a.caps, relayext.CapEvents)
}

// handleEvents GET /v1/events?log_id=&after=&limit=&wait=：after 省略即 0（此时 log_id 可省），
// limit 省略即 1000，wait 省略即 0（不挂起）。
func (a *api) handleEvents(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	var after uint64
	if raw := q.Get("after"); raw != "" {
		n, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			writeError(w, http.StatusBadRequest, relayext.CodeInvalidArgument, msgEventsAfter)
			return
		}
		after = n
	}
	limit := maxPageEvents
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxPageEvents {
			writeError(w, http.StatusBadRequest, relayext.CodeInvalidArgument, msgEventsLimit)
			return
		}
		limit = n
	}
	var wait time.Duration
	if raw := q.Get("wait"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || n > maxEventsWaitSec {
			writeError(w, http.StatusBadRequest, relayext.CodeInvalidArgument, msgEventsWait)
			return
		}
		wait = time.Duration(n) * time.Second
	}
	page, err := a.opt.Events.EventsContext(r.Context(), q.Get("log_id"), after, limit, wait)
	if err != nil {
		writeEventsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// handleEventsAck POST /v1/events/ack {"log_id","seq"}：成功返回确认后的事件日志状态；小于
// 已确认值视为无操作。
func (a *api) handleEventsAck(w http.ResponseWriter, r *http.Request) {
	var req relayext.AckRequest
	if err := decodeStrict(r.Body, maxActionBodyBytes, &req); err != nil {
		writeBodyError(w, err)
		return
	}
	if err := a.opt.Events.Ack(req.LogID, req.Seq); err != nil {
		writeEventsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, a.opt.Events.Info())
}

// writeEventsError 映射事件日志的错误：*ResetError → 409 log_reset（带当前 log_id / first /
// head）；ErrAckBeyondHead → 400；其他 500。
func writeEventsError(w http.ResponseWriter, err error) {
	var reset *ResetError
	switch {
	case errors.As(err, &reset):
		writeJSON(w, http.StatusConflict, reset.Response())
	case errors.Is(err, ErrAckBeyondHead):
		writeError(w, http.StatusBadRequest, relayext.CodeInvalidArgument, msgAckBeyond)
	default:
		writeError(w, http.StatusInternalServerError, relayext.CodeInternal, msgInternal)
	}
}
