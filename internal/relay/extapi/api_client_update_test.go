package extapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/remote-assist/tool/internal/relay"
	"github.com/remote-assist/tool/pkg/relayext"
)

type stubClientUpdateBackend struct {
	canManage bool
	status    relayext.ClientUpdateStatus
	setErr    error
	syncErr   error
	lastReq   relayext.ClientUpdateRequest
	lastSync  string
}

func (s *stubClientUpdateBackend) ClientUpdateStatus() relayext.ClientUpdateStatus { return s.status }
func (s *stubClientUpdateBackend) CanManageClientUpdate() bool                     { return s.canManage }
func (s *stubClientUpdateBackend) SetClientUpdate(_ context.Context, req relayext.ClientUpdateRequest) (relayext.ClientUpdateStatus, error) {
	s.lastReq = req
	if s.setErr != nil {
		return relayext.ClientUpdateStatus{}, s.setErr
	}
	s.status.Managed = true
	s.status.Config = req.ClientUpdateConfig
	return s.status, nil
}
func (s *stubClientUpdateBackend) SyncClientUpdate(_ context.Context, actor string) (relayext.ClientUpdateStatus, error) {
	s.lastSync = actor
	if s.syncErr != nil {
		return relayext.ClientUpdateStatus{}, s.syncErr
	}
	return s.status, nil
}

func TestAPIClientUpdateReadOnlyWithoutManage(t *testing.T) {
	stub := &stubClientUpdateBackend{
		canManage: false,
		status:    relayext.ClientUpdateStatus{CanManage: false, CannotManageReason: "no state-dir"},
	}
	a := newAPI(apiOptions{ClientUpdate: stub})
	if !slices.Contains(a.caps, relayext.CapClientUpdate) {
		t.Fatalf("missing cap %s: %v", relayext.CapClientUpdate, a.caps)
	}
	if slices.Contains(a.caps, relayext.CapClientUpdateManage) {
		t.Fatalf("unexpected cap %s when CanManage=false: %v", relayext.CapClientUpdateManage, a.caps)
	}

	// GET 成功
	w := httptest.NewRecorder()
	a.ServeHTTP(w, httptest.NewRequest(http.MethodGet, relayext.PathClientUpdate, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET status = %d: %s", w.Code, w.Body.String())
	}

	// POST 返回 405
	w = httptest.NewRecorder()
	a.ServeHTTP(w, httptest.NewRequest(http.MethodPost, relayext.PathClientUpdate, bytes.NewBufferString(`{}`)))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST without manage status = %d, want 405", w.Code)
	}
}

func TestAPIClientUpdateSetAndSync(t *testing.T) {
	var audits []auditRecord
	stub := &stubClientUpdateBackend{
		canManage: true,
		status:    relayext.ClientUpdateStatus{CanManage: true},
	}
	a := newAPI(apiOptions{
		ClientUpdate: stub,
		Audit:        func(r auditRecord) { audits = append(audits, r) },
	})
	if !slices.Contains(a.caps, relayext.CapClientUpdateManage) {
		t.Fatalf("missing cap %s: %v", relayext.CapClientUpdateManage, a.caps)
	}

	body, _ := json.Marshal(relayext.ClientUpdateRequest{
		ClientUpdateConfig: relayext.ClientUpdateConfig{
			Enabled:       true,
			AutoUpdate:    true,
			Mode:          relayext.ClientUpdateModePinned,
			PinnedVersion: "v1.8.1",
		},
		Actor: "127.0.0.1",
	})
	w := httptest.NewRecorder()
	a.ServeHTTP(w, httptest.NewRequest(http.MethodPost, relayext.PathClientUpdate, bytes.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("POST set status = %d: %s", w.Code, w.Body.String())
	}
	if stub.lastReq.PinnedVersion != "v1.8.1" || !stub.lastReq.AutoUpdate {
		t.Fatalf("unexpected lastReq: %+v", stub.lastReq)
	}

	// 模拟上游拉取失败 -> 502
	stub.syncErr = relay.ErrClientUpdateFetchFailed
	w = httptest.NewRecorder()
	a.ServeHTTP(w, httptest.NewRequest(http.MethodPost, relayext.PathClientUpdateSync, bytes.NewBufferString(`{"actor":"127.0.0.1"}`)))
	if w.Code != http.StatusBadGateway {
		t.Fatalf("POST sync fetch failure status = %d, want 502: %s", w.Code, w.Body.String())
	}
	if len(audits) != 2 || audits[0].Op != "client_update.set" || audits[1].Op != "client_update.sync" {
		t.Fatalf("unexpected audits: %+v", audits)
	}
}
