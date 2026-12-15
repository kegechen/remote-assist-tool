package extapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/remote-assist/tool/internal/relay"
	"github.com/remote-assist/tool/pkg/relayext"
)

// 客户端版本下发管理接口：GET /v1/client-update、POST /v1/client-update、POST /v1/client-update/sync。
// 读接口始终注册（报 client_update 能力）；写接口仅在 relay 配置了 --state-dir 可持久化保存时
// 注册并报 client_update.manage 能力。每次写操作均记录 ext_request 审计。

// ClientUpdateBackend 是客户端版本下发管理依赖的 relay 能力，*relay.Server 实现它。
type ClientUpdateBackend interface {
	ClientUpdateStatus() relayext.ClientUpdateStatus
	CanManageClientUpdate() bool
	SetClientUpdate(ctx context.Context, req relayext.ClientUpdateRequest) (relayext.ClientUpdateStatus, error)
	SyncClientUpdate(ctx context.Context, actor string) (relayext.ClientUpdateStatus, error)
}

var _ ClientUpdateBackend = (*relay.Server)(nil)

func (a *api) registerClientUpdate() {
	if a.opt.ClientUpdate == nil {
		return
	}
	a.handle(http.MethodGet, relayext.PathClientUpdate, a.handleClientUpdateGet)
	a.caps = append(a.caps, relayext.CapClientUpdate)
	if a.opt.ClientUpdate.CanManageClientUpdate() {
		a.handleMethod(http.MethodPost, relayext.PathClientUpdate, a.handleClientUpdateSet)
		a.handle(http.MethodPost, relayext.PathClientUpdateSync, a.handleClientUpdateSync)
		a.caps = append(a.caps, relayext.CapClientUpdateManage)
	}
}

func (a *api) handleClientUpdateGet(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.opt.ClientUpdate.ClientUpdateStatus())
}

func (a *api) handleClientUpdateSet(w http.ResponseWriter, r *http.Request) {
	rec := auditRecord{Op: "client_update.set"}
	var req relayext.ClientUpdateRequest
	if err := decodeStrict(r.Body, maxActionBodyBytes, &req); err != nil {
		rec.Status = writeBodyError(w, err)
		a.opt.Audit(rec)
		return
	}
	if !validActor(req.Actor) {
		rec.Status = http.StatusBadRequest
		writeError(w, rec.Status, relayext.CodeInvalidArgument, "actor must be at most 64 bytes without control characters")
		a.opt.Audit(rec)
		return
	}
	rec.Actor = req.Actor
	st, err := a.opt.ClientUpdate.SetClientUpdate(r.Context(), req)
	rec.Status = a.clientUpdateResult(w, st, err)
	a.opt.Audit(rec)
}

func (a *api) handleClientUpdateSync(w http.ResponseWriter, r *http.Request) {
	rec := auditRecord{Op: "client_update.sync"}
	var req relayext.ClientUpdateSyncRequest
	if err := decodeStrict(r.Body, maxActionBodyBytes, &req); err != nil {
		rec.Status = writeBodyError(w, err)
		a.opt.Audit(rec)
		return
	}
	if !validActor(req.Actor) {
		rec.Status = http.StatusBadRequest
		writeError(w, rec.Status, relayext.CodeInvalidArgument, "actor must be at most 64 bytes without control characters")
		a.opt.Audit(rec)
		return
	}
	rec.Actor = req.Actor
	st, err := a.opt.ClientUpdate.SyncClientUpdate(r.Context(), req.Actor)
	rec.Status = a.clientUpdateResult(w, st, err)
	a.opt.Audit(rec)
}

func validActor(s string) bool {
	if len(s) > 64 {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return false
		}
	}
	return true
}

func (a *api) clientUpdateResult(w http.ResponseWriter, st relayext.ClientUpdateStatus, err error) int {
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, st)
		return http.StatusOK
	case errors.Is(err, relay.ErrClientUpdateInvalid):
		writeError(w, http.StatusBadRequest, relayext.CodeInvalidArgument, err.Error())
		return http.StatusBadRequest
	case errors.Is(err, relay.ErrClientUpdateNotManageable):
		writeError(w, http.StatusServiceUnavailable, relayext.CodeUnavailable, err.Error())
		return http.StatusServiceUnavailable
	case errors.Is(err, relay.ErrClientUpdateFetchFailed):
		writeError(w, http.StatusBadGateway, relayext.CodeUnavailable, err.Error())
		return http.StatusBadGateway
	default:
		writeError(w, http.StatusInternalServerError, relayext.CodeInternal, msgInternal)
		return http.StatusInternalServerError
	}
}
