package extapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"unicode/utf8"

	"github.com/remote-assist/tool/internal/logger"
	"github.com/remote-assist/tool/internal/relay"
	"github.com/remote-assist/tool/internal/relay/blocklist"
	"github.com/remote-assist/tool/pkg/relayext"
)

// 黑名单的四个查询与四个处置（方案 §4.3、§4.4），以及写操作的 ext_request 审计（§4.1）。
//
// 参数校验、错误映射与 error 字符串都在 relay 包的 ExtBlocklist* 里（与原来的 Web API 逐字
// 相同）；这里只负责取参数、严格解析处置请求体、写响应与审计。黑名单关闭（装配时没有
// BlocklistBackend）时 /v1/info 不报 blocklist 与 blocklist.manage，八个接口都返回 404
// blocklist_disabled。

// BlocklistBackend 是黑名单接口依赖的 relay 能力，*relay.Server 实现它。装配时只在
// 黑名单开着（Server.Blocklist() != nil）时传入。
type BlocklistBackend interface {
	ExtBlocklistQuery(values map[string][]string) (blocklist.Page, error)
	ExtBlocklistRecords(values map[string][]string) (blocklist.RecordPage, error)
	ExtBlocklistDetail(ip string) (blocklist.EntryView, error)
	ExtBlocklistAction(action string, req relayext.BlocklistActionRequest, bodyErr error) (relayext.BlocklistActionResponse, error)
}

var _ BlocklistBackend = (*relay.Server)(nil)

// blocklistMaxBodyBytes 是处置请求体的上限，与原来的 Web API 相同（4 KiB），超出 413。
const blocklistMaxBodyBytes = 4 << 10

// msgInternal 是非 *relay.ExtError 的意外错误的固定文本（不把内部细节透露给调用方）。
const msgInternal = "internal error"

// errExtraBody 表示请求体在第一个 JSON 值之后还有别的内容。
var errExtraBody = errors.New("extra data after request body")

func (a *api) registerBlocklist() {
	a.handle(http.MethodGet, relayext.PathBlocklist, a.handleBlocklistQuery)
	a.handle(http.MethodGet, relayext.PathBlocklistDetail, a.handleBlocklistDetail)
	a.handle(http.MethodGet, relayext.PathBlocklistRecords, a.handleBlocklistRecords)
	a.handle(http.MethodPost, relayext.PathBlocklistBan, a.blocklistAction("ban"))
	a.handle(http.MethodPost, relayext.PathBlocklistUnban, a.blocklistAction("unban"))
	a.handle(http.MethodPost, relayext.PathBlocklistAllow, a.blocklistAction("allow"))
	a.handle(http.MethodPost, relayext.PathBlocklistDisallow, a.blocklistAction("disallow"))
	if a.opt.Blocklist != nil {
		a.caps = append(a.caps, relayext.CapBlocklist, relayext.CapBlocklistManage)
	}
}

// writeBlocklistDisabled 写黑名单关闭时的固定 404。
func writeBlocklistDisabled(w http.ResponseWriter) int {
	writeError(w, http.StatusNotFound, relayext.CodeBlocklistDisabled, relayext.MsgBlocklistDisabled)
	return http.StatusNotFound
}

// writeBackendError 把 relay 返回的错误写成错误响应并返回状态码：*relay.ExtError 原样
// 映射，其他错误按 500 internal。
func writeBackendError(w http.ResponseWriter, err error) int {
	var ee *relay.ExtError
	if errors.As(err, &ee) {
		writeError(w, ee.Status, ee.Code, ee.Msg)
		return ee.Status
	}
	writeError(w, http.StatusInternalServerError, relayext.CodeInternal, msgInternal)
	return http.StatusInternalServerError
}

// handleBlocklistQuery GET /v1/blocklist：查询串原样交给 relay 校验与执行。
func (a *api) handleBlocklistQuery(w http.ResponseWriter, r *http.Request) {
	if a.opt.Blocklist == nil {
		writeBlocklistDisabled(w)
		return
	}
	page, err := a.opt.Blocklist.ExtBlocklistQuery(r.URL.Query())
	if err != nil {
		writeBackendError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// handleBlocklistDetail GET /v1/blocklist/detail?ip=。
func (a *api) handleBlocklistDetail(w http.ResponseWriter, r *http.Request) {
	if a.opt.Blocklist == nil {
		writeBlocklistDisabled(w)
		return
	}
	entry, err := a.opt.Blocklist.ExtBlocklistDetail(r.URL.Query().Get("ip"))
	if err != nil {
		writeBackendError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, entry)
}

// handleBlocklistRecords GET /v1/blocklist/records：处置记录没开时 relay 返回 404
// records_disabled。
func (a *api) handleBlocklistRecords(w http.ResponseWriter, r *http.Request) {
	if a.opt.Blocklist == nil {
		writeBlocklistDisabled(w)
		return
	}
	page, err := a.opt.Blocklist.ExtBlocklistRecords(r.URL.Query())
	if err != nil {
		writeBackendError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

// blocklistAction 返回 POST /v1/blocklist/{action} 的处理器：严格解析请求体，交给 relay
// 校验与执行，每个请求（不论结果）写一条 ext_request 审计。
func (a *api) blocklistAction(action string) http.HandlerFunc {
	op := "blocklist." + action
	return func(w http.ResponseWriter, r *http.Request) {
		rec := auditRecord{Op: op}
		if a.opt.Blocklist == nil {
			rec.Status = writeBlocklistDisabled(w)
			a.opt.Audit(rec)
			return
		}
		req, bodyErr := decodeBlocklistAction(r.Body)
		if bodyErr == nil {
			rec.Actor, rec.IP = req.Actor, req.IP
		}
		resp, err := a.opt.Blocklist.ExtBlocklistAction(action, req, bodyErr)
		if err != nil {
			rec.Status = writeBackendError(w, err)
			a.opt.Audit(rec)
			return
		}
		rec.Status = http.StatusOK
		a.opt.Audit(rec)
		writeJSON(w, http.StatusOK, resp)
	}
}

// decodeBlocklistAction 按原 Web API 的结构严格解析处置请求体：未知字段拒绝、只允许一个
// JSON 值、超过 4 KiB 返回 *http.MaxBytesError（relay 据此回 413，其余解析错误回 400）。
func decodeBlocklistAction(body io.Reader) (relayext.BlocklistActionRequest, error) {
	var req relayext.BlocklistActionRequest
	data, err := io.ReadAll(io.LimitReader(body, blocklistMaxBodyBytes+1))
	if err != nil {
		return req, err
	}
	if len(data) > blocklistMaxBodyBytes {
		return req, &http.MaxBytesError{Limit: blocklistMaxBodyBytes}
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return relayext.BlocklistActionRequest{}, err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return relayext.BlocklistActionRequest{}, errExtraBody
	}
	return req, nil
}

// auditRecord 是一条 ext_request 审计（方案 §4.1）：操作、操作人、目标 IP、结果状态码。
type auditRecord struct {
	Op     string // 如 blocklist.ban、joins.pause
	Actor  string // 请求里的 actor；请求体解析失败时为空
	IP     string // 请求里的目标 IP（原样）；没有时为空
	Status int    // 响应状态码
}

// auditFieldMax 是审计里 actor 与 ip 的字节上限：被拒的请求里它们可能是任意长的原值。
const auditFieldMax = 64

// auditLog 是审计的写出口，与 relay 其他审计共用 internal/logger（测试替换）。
var auditLog = logger.Log

// writeAudit 写一条 ext_request 审计：source=ext；结果是 4xx/5xx 时用 WARN。
func writeAudit(rec auditRecord) {
	level := logger.AuditLevelInfo
	if rec.Status >= http.StatusBadRequest {
		level = logger.AuditLevelWarn
	}
	details := map[string]interface{}{
		"op":     rec.Op,
		"actor":  truncateUTF8(rec.Actor, auditFieldMax),
		"status": rec.Status,
		"source": "ext",
	}
	if rec.IP != "" {
		details["ip"] = truncateUTF8(rec.IP, auditFieldMax)
	}
	auditLog(level, "ext_request", "ext request", details)
}

// truncateUTF8 把 s 截到至多 n 字节，不切断多字节字符。
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
