package extapi

import (
	"net/http"

	"github.com/remote-assist/tool/internal/relay"
	"github.com/remote-assist/tool/internal/relay/blocklist"
	"github.com/remote-assist/tool/pkg/relayext"
)

// 黑名单的四个查询与四个处置（方案 §4.3、§4.4），写操作记 ext_request 审计（§4.1）。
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

// blocklistAction 返回 POST /v1/blocklist/{action} 的处理器：按原结构与 4 KiB 上限严格解析
// 请求体，解析结果与解析错误一起交给 relay（由它映射成 400 / 413 与业务错误），每个请求
// （不论结果）写一条 ext_request 审计。
func (a *api) blocklistAction(action string) http.HandlerFunc {
	op := "blocklist." + action
	return func(w http.ResponseWriter, r *http.Request) {
		rec := auditRecord{Op: op}
		if a.opt.Blocklist == nil {
			rec.Status = writeBlocklistDisabled(w)
			a.opt.Audit(rec)
			return
		}
		var req relayext.BlocklistActionRequest
		bodyErr := decodeStrict(r.Body, maxActionBodyBytes, &req)
		if bodyErr != nil {
			req = relayext.BlocklistActionRequest{}
		} else {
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
