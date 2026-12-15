package extapi

import (
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/remote-assist/tool/internal/relay"
	"github.com/remote-assist/tool/pkg/relayext"
)

// 扩展接口的路由与处理器（方案 §4.3、§4.4）。处理器只做参数校验与编解码，业务逻辑都在
// relay 包（经 Backend）与事件日志（EventLog）里。
//
// 路由按「路径 → 方法」精确匹配：未知路径 404 not_found，已知路径换了方法 405。能力由
// 装配时决定（黑名单关闭时 /v1/info 不报 blocklist 与 blocklist.manage，对应接口返回
// 404 blocklist_disabled，error 字符串与原来的 Web API 相同，见方案 §4.4）。

// Backend 是处理器依赖的 relay 能力，*relay.Server 实现它。
type Backend interface {
	ProcessStatus(now time.Time) relayext.Status
	CertificateStatus(now time.Time) relayext.Certificates
	SessionsSnapshot() []relayext.SessionView
	SessionsWithShareAway() (views, away []relayext.SessionView)
}

var _ Backend = (*relay.Server)(nil)

// 路由层的固定文本。
const (
	msgNotFound         = "not found"
	msgMethodNotAllowed = "method not allowed"
)

// apiOptions 是处理器的配置。
type apiOptions struct {
	Backend     Backend
	Events      *EventLog // nil = 不提供：能力列表不报 events，读取与确认接口不存在
	Version     string
	BootID      string
	StartedAtMs int64
	Listen      relayext.ListenInfo // /v1/info 的 listen：只报配置值，仅供显示
	NodeMode    bool
	Clock       func() time.Time // 墙钟；nil = time.Now
	// Blocklist 是黑名单查询与处置；nil = 黑名单关闭（能力列表不报，接口 404
	// blocklist_disabled）。
	Blocklist BlocklistBackend
	// Joins 是暂停新 join；nil = 不提供（能力列表不报，接口不存在）。
	Joins JoinsBackend
	// ClientUpdate 是客户端版本下发管理；nil = 不提供。
	ClientUpdate ClientUpdateBackend
	// Audit 写一条写操作审计；nil = writeAudit（ext_request，经 internal/logger）。
	Audit func(auditRecord)
}

// api 是扩展接口的路由与处理器。
type api struct {
	opt    apiOptions
	caps   []string
	routes map[string]map[string]http.HandlerFunc
}

func newAPI(opt apiOptions) *api {
	if opt.Clock == nil {
		opt.Clock = time.Now
	}
	if opt.Audit == nil {
		opt.Audit = writeAudit
	}
	a := &api{opt: opt, routes: make(map[string]map[string]http.HandlerFunc)}
	// 能力按 /v1/info 示例的顺序列出，与注册的路由一一对应。
	a.handle(http.MethodGet, relayext.PathInfo, a.handleInfo)
	a.handle(http.MethodGet, relayext.PathStatus, a.handleStatus)
	a.handle(http.MethodGet, relayext.PathSessions, a.handleSessions)
	a.handle(http.MethodGet, relayext.PathCertificates, a.handleCertificates)
	a.caps = append(a.caps, relayext.CapStatus, relayext.CapSessions, relayext.CapCertificates)
	a.registerBlocklist()
	a.registerJoins()
	a.registerEvents()
	a.registerClientUpdate()
	return a
}

func (a *api) handle(method, path string, h http.HandlerFunc) {
	a.handleMethod(method, path, h)
}

func (a *api) handleMethod(method, path string, h http.HandlerFunc) {
	if a.routes[path] == nil {
		a.routes[path] = make(map[string]http.HandlerFunc)
	}
	a.routes[path][method] = h
}

// ServeHTTP 按路径与方法分发。
func (a *api) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	methods, ok := a.routes[r.URL.Path]
	if !ok {
		writeError(w, http.StatusNotFound, relayext.CodeNotFound, msgNotFound)
		return
	}
	h, ok := methods[r.Method]
	if !ok {
		allow := make([]string, 0, len(methods))
		for m := range methods {
			allow = append(allow, m)
		}
		sort.Strings(allow)
		w.Header().Set("Allow", strings.Join(allow, ", "))
		writeError(w, http.StatusMethodNotAllowed, relayext.CodeInvalidArgument, msgMethodNotAllowed)
		return
	}
	h(w, r)
}

// handleInfo GET /v1/info：版本、能力、启动标识、启动时间、监听配置与事件日志状态。
func (a *api) handleInfo(w http.ResponseWriter, r *http.Request) {
	var events relayext.EventLogInfo
	if a.opt.Events != nil {
		events = a.opt.Events.Info()
	}
	writeJSON(w, http.StatusOK, relayext.Info{
		API:          relayext.APIVersion,
		RelayVersion: a.opt.Version,
		BootID:       a.opt.BootID,
		StartedAtMs:  a.opt.StartedAtMs,
		Capabilities: a.caps,
		Listen:       a.opt.Listen,
		NodeMode:     a.opt.NodeMode,
		Events:       events,
	})
}

// handleStatus GET /v1/status：按需计算的进程指标。
func (a *api) handleStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.opt.Backend.ProcessStatus(a.opt.Clock()))
}

// handleCertificates GET /v1/certificates：证书状态（固定原因，不含路径）。
func (a *api) handleCertificates(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, a.opt.Backend.CertificateStatus(a.opt.Clock()))
}

// handleSessions GET /v1/sessions[?away=1]：会话快照；away=1 时同一把锁下附带 share
// 暂时掉线的会话。sampled_at_ms 取快照的采样时刻，没有会话时取当前时刻。
func (a *api) handleSessions(w http.ResponseWriter, r *http.Request) {
	withAway := false
	switch r.URL.Query().Get("away") {
	case "", "0":
	case "1":
		withAway = true
	default:
		writeError(w, http.StatusBadRequest, relayext.CodeInvalidArgument, "away must be 0 or 1")
		return
	}
	now := a.opt.Clock()
	var resp relayext.SessionsResponse
	if withAway {
		resp.Sessions, resp.Away = a.opt.Backend.SessionsWithShareAway()
	} else {
		resp.Sessions = a.opt.Backend.SessionsSnapshot()
	}
	if resp.Sessions == nil {
		resp.Sessions = []relayext.SessionView{}
	}
	resp.SampledAtMS = now.UnixMilli()
	switch {
	case len(resp.Sessions) > 0:
		resp.SampledAtMS = resp.Sessions[0].SampledAtMS
	case len(resp.Away) > 0:
		resp.SampledAtMS = resp.Away[0].SampledAtMS
	}
	writeJSON(w, http.StatusOK, resp)
}
