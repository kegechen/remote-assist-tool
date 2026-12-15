package relayext

import "encoding/json"

// APIVersion 是扩展接口的大版本号，对应路径前缀 /v1/ 与 Info.API。
const APIVersion = 1

// 接口路径。
const (
	PathInfo              = "/v1/info"
	PathStatus            = "/v1/status"
	PathSessions          = "/v1/sessions"
	PathCertificates      = "/v1/certificates"
	PathBlocklist         = "/v1/blocklist"
	PathBlocklistDetail   = "/v1/blocklist/detail"
	PathBlocklistRecords  = "/v1/blocklist/records"
	PathBlocklistBan      = "/v1/blocklist/ban"
	PathBlocklistUnban    = "/v1/blocklist/unban"
	PathBlocklistAllow    = "/v1/blocklist/allow"
	PathBlocklistDisallow = "/v1/blocklist/disallow"
	PathJoins             = "/v1/joins"
	PathJoinsPause        = "/v1/joins/pause"
	PathJoinsResume       = "/v1/joins/resume"
	PathEvents            = "/v1/events"
	PathEventsAck         = "/v1/events/ack"
	PathClientUpdate      = "/v1/client-update"
	PathClientUpdateSync  = "/v1/client-update/sync"
)

// 能力名：Info.Capabilities 里列出 relay 支持的能力，调用方按能力决定功能开关。
// GET /v1/info 不需要能力名，所有支持扩展接口的 relay 都有。
const (
	CapStatus             = "status"               // GET /v1/status
	CapSessions           = "sessions"             // GET /v1/sessions
	CapCertificates       = "certificates"         // GET /v1/certificates
	CapBlocklist          = "blocklist"            // GET /v1/blocklist、/v1/blocklist/detail、/v1/blocklist/records
	CapBlocklistManage    = "blocklist.manage"     // POST /v1/blocklist/{ban,unban,allow,disallow}
	CapJoinsPause         = "joins.pause"          // GET /v1/joins、POST /v1/joins/pause、/v1/joins/resume
	CapEvents             = "events"               // GET /v1/events、POST /v1/events/ack
	CapClientUpdate       = "client_update"        // GET /v1/client-update
	CapClientUpdateManage = "client_update.manage" // POST /v1/client-update、/v1/client-update/sync
)

// 错误响应里的机器可读错误码（ErrorResponse.Code）。
const (
	CodeUnauthorized      = "unauthorized"       // 401：签名格式、时间窗、签名任一不对，不区分原因
	CodeBootMismatch      = "boot_mismatch"      // 401：签名对，但请求带的 boot 不是当前进程的 boot_id
	CodeForbidden         = "forbidden"          // 403：请求带 Origin 或 Sec-Fetch-Site 头
	CodeNotFound          = "not_found"          // 404
	CodeInvalidArgument   = "invalid_argument"   // 400
	CodeConflict          = "conflict"           // 409
	CodeStaleGen          = "stale_gen"          // 409：暂停 / 恢复 join 的代次过旧，响应体为 StaleGenResponse
	CodeBlocklistDisabled = "blocklist_disabled" // 404：黑名单关闭，error 为 MsgBlocklistDisabled
	CodeRecordsDisabled   = "records_disabled"   // 404：处置记录关闭，error 为 MsgRecordsDisabled
	CodeUnavailable       = "unavailable"        // 503
	CodeLogReset          = "log_reset"          // 409：事件日志不是调用方记的那个，响应体为 LogResetResponse
	CodeInternal          = "internal"           // 500
)

// 固定的人可读错误文本：调用方可能按 error 字符串比较，不能改。
const (
	MsgBlocklistDisabled = "blocklist disabled"
	MsgRecordsDisabled   = "blocklist records disabled"
)

// MaxJoinsGen 是暂停 / 恢复 join 的代次 gen 的上限 2^53−1（JSON 数字能精确表示的最大整数），
// 超出时 relay 返回 400 invalid_argument。
const MaxJoinsGen uint64 = 1<<53 - 1

// ErrorResponse 是所有错误响应的公共部分。
// 部分错误码另带字段，见 StaleGenResponse、LogResetResponse。
type ErrorResponse struct {
	Error string `json:"error"` // 人可读的错误说明
	Code  string `json:"code"`  // 机器可读，取值见 Code* 常量
}

// StaleGenResponse 是 409 stale_gen 的响应体：另带 relay 已见过的最大代次。
type StaleGenResponse struct {
	ErrorResponse
	MaxGen uint64 `json:"max_gen"`
}

// LogResetResponse 是 409 log_reset 的响应体：另带当前事件日志的标识与序号范围。
type LogResetResponse struct {
	ErrorResponse
	LogID string `json:"log_id"`
	First uint64 `json:"first"`
	Head  uint64 `json:"head"`
}

// Info 是 GET /v1/info 的响应。
type Info struct {
	API          int      `json:"api"`           // 等于 APIVersion
	RelayVersion string   `json:"relay_version"` // relay 的版本串
	BootID       string   `json:"boot_id"`       // 每次进程启动随机生成：16 字节随机数的小写十六进制
	StartedAtMs  int64    `json:"started_at_ms"` // 进程启动时刻，Unix 毫秒
	Capabilities []string `json:"capabilities"`  // 取值见 Cap* 常量
	// Listen 只报配置值、不含文件路径，仅供显示。
	Listen   ListenInfo   `json:"listen"`
	NodeMode bool         `json:"node_mode"`
	Events   EventLogInfo `json:"events"`
}

// ListenInfo 是 relay 监听配置（仅供显示）。空串表示未开启。
type ListenInfo struct {
	TCP   string `json:"tcp"`
	TLS   bool   `json:"tls"`
	QUIC  string `json:"quic"`
	STUN  string `json:"stun"`
	Plain bool   `json:"plain"`
}

// 事件日志的落盘状态（EventLogInfo.SpillState）。
const (
	SpillOK        = "ok"         // 正常
	SpillDegraded  = "degraded"   // 磁盘写失败，暂时只用内存，稍后重试落盘
	SpillMetaError = "meta_error" // 启动时写元数据失败，本进程只用内存（新 log_id）
	SpillLocked    = "locked"     // 另一个 relay 实例持有事件目录的锁，本进程只用内存（新 log_id）
)

// EventLogInfo 是事件日志的当前状态。
type EventLogInfo struct {
	LogID      string `json:"log_id"`
	First      uint64 `json:"first"` // 仍保留的最早序号
	Head       uint64 `json:"head"`  // 已发出的最大序号
	Acked      uint64 `json:"acked"` // 已确认到的序号
	MemBytes   int64  `json:"mem_bytes"`
	SpillBytes int64  `json:"spill_bytes"`
	SpillState string `json:"spill_state"` // 取值见 Spill* 常量
	// Dropped 是生产端队列满而丢弃（从未拿到序号）的事件数。
	Dropped DropCounts `json:"dropped"`
	// LateDrops 是封口之后才到达、没有进入日志的投递（迟到丢弃）及其首尾时间。
	LateDrops DroppedData `json:"late_drops"`
}

// DropCounts 是按事件类别计的丢弃条数。
type DropCounts struct {
	Session uint64 `json:"session"`
	Conn    uint64 `json:"conn"`
	Traffic uint64 `json:"traffic"`
}

// Status 是 GET /v1/status 的响应（按需计算的进程指标）。
type Status struct {
	TsMs       int64  `json:"ts_ms"` // 采样时刻，Unix 毫秒
	Conns      int    `json:"conns"`
	Sessions   int    `json:"sessions"`
	Goroutines int    `json:"goroutines"`
	GoHeap     uint64 `json:"go_heap"` // 字节
	// RSS 是进程常驻内存（字节）；平台取不到时为 nil，JSON 里省略。
	RSS         *uint64 `json:"rss,omitempty"`
	UptimeSec   int64   `json:"uptime_s"`
	JoinsPaused bool    `json:"joins_paused"`
}

// JoinsState 是 GET /v1/joins 的响应。
type JoinsState struct {
	Paused       bool   `json:"paused"`
	Message      string `json:"message"`       // 暂停备注（调用方留的说明）；只进日志与查询接口，不发给客户端
	RemainingSec int    `json:"remaining_sec"` // 暂停剩余秒数，未暂停时为 0
	MaxGen       uint64 `json:"max_gen"`       // relay 已见过的最大代次（不持久化，重启后从 0 开始）
}

// JoinsPauseRequest 是 POST /v1/joins/pause 的请求体：暂停新 join，可重复调用续期。
type JoinsPauseRequest struct {
	Message string `json:"message"` // 暂停备注，限 200 字符；为空时 relay 用 "join failed"。只写日志与查询接口，不发给客户端
	TTLSec  int    `json:"ttl_sec"` // 10–600 秒，到期自动恢复
	// Gen 是代次（1..MaxJoinsGen）。0 表示不带（JSON 里省略），relay 不做代次检查也不更新最大值，
	// 仅供排障工具使用。
	Gen uint64 `json:"gen,omitempty"`
}

// JoinsResumeRequest 是 POST /v1/joins/resume 的请求体。Gen 的含义同 JoinsPauseRequest.Gen。
type JoinsResumeRequest struct {
	Gen uint64 `json:"gen,omitempty"`
}

// BlocklistActionRequest 是 POST /v1/blocklist/{ban,unban,allow,disallow} 的请求体：
// 目标 IP、时长或永久、备注等，外加操作人 Actor。
type BlocklistActionRequest struct {
	IP                   string `json:"ip"`
	DurationSeconds      int64  `json:"duration_seconds"`
	Permanent            bool   `json:"permanent"`
	Note                 string `json:"note"`
	AlsoAllow            bool   `json:"also_allow"`
	AllowDurationSeconds int64  `json:"allow_duration_seconds"`
	AllowPermanent       bool   `json:"allow_permanent"`
	// Unban 仅用于 allow：目标当前被封时一并解禁。
	Unban bool `json:"unban"`
	// Actor 是操作人（由调用方填写），记入处置历史；含控制字符或超过 64 字节时 relay 返回 400。
	Actor string `json:"actor"`
}

// BlocklistActionResponse 是黑名单处置的成功响应。
// Entry 原样透传 relay 的条目视图，调用方不需要理解每个字段。
type BlocklistActionResponse struct {
	OK      bool            `json:"ok"`
	Warning string          `json:"warning,omitempty"`
	Entry   json.RawMessage `json:"entry,omitempty"`
}

// 证书状态的固定原因（CertificateState.Reason）。取值是人可读的固定短语，不含服务器
// 文件路径：读不到证书时只报原因，不把内部布局透露给外部工具。
const (
	CertReasonNoTLS       = "TLS not enabled"                        // 未启用 TLS（明文监听）
	CertReasonNotSet      = "no TLS certificate configured"          // 启用了 TLS 但没有配置证书文件
	CertReasonUnreadable  = "certificate file unreadable"            // 证书/私钥文件读不到
	CertReasonBadFormat   = "certificate format invalid"             // 文件在，但不是一对可用的证书与私钥
	CertReasonNoNodeMode  = "node mode not enabled"                  // 未开启节点模式，没有节点证书
	CertReasonNodeUnknown = "local certificate not in the node list" // 节点模式已开，但列表里暂时没有本机证书
)

// CertificateState 是一张证书的展示状态。Available=false 时只有 Reason 有意义，
// 其余字段为空。
type CertificateState struct {
	Available    bool     `json:"available"`
	Reason       string   `json:"reason,omitempty"`      // 取值见 CertReason* 常量
	Fingerprint  string   `json:"fingerprint,omitempty"` // 叶子证书 DER 的 sha256 小写 hex
	SANs         []string `json:"sans,omitempty"`        // 只列 DNS:<name> 与 IP:<addr>
	NotAfter     string   `json:"not_after,omitempty"`   // RFC 3339（UTC）
	Expired      bool     `json:"expired"`
	ExpiringSoon bool     `json:"expiring_soon"` // 未过期且剩余不超过 30 天
}

// NodeCertificateState 是节点证书在节点列表里的展示状态：除证书本身外还带节点前缀与序号。
type NodeCertificateState struct {
	CertificateState
	Prefix string `json:"prefix,omitempty"` // 协助码首位字符
	Serial uint64 `json:"serial,omitempty"`
}

// Certificates 是 GET /v1/certificates 的响应：本机 TLS 证书与节点证书各一份。
type Certificates struct {
	TLS  CertificateState     `json:"tls"`
	Node NodeCertificateState `json:"node"`
}

// 客户端版本下发模式（ClientUpdateConfig.Mode）。
const (
	ClientUpdateModeAuto   = "auto"   // 定时从上游源拉取最新正式版与 6 平台 SHA256SUMS
	ClientUpdateModePinned = "pinned" // 锁定指定正式版，按 tag 拉取并校验 6 平台 SHA256SUMS
)

// ClientUpdateConfig 是客户端版本下发策略配置（持久化于 state_dir/client-update.json）。
type ClientUpdateConfig struct {
	Enabled       bool     `json:"enabled"`
	AutoUpdate    bool     `json:"auto_update"`
	Mode          string   `json:"mode"`                     // auto | pinned
	PinnedVersion string   `json:"pinned_version,omitempty"` // mode==pinned 时必填，如 v1.8.1
	DownloadURL   string   `json:"download_url,omitempty"`   // 含 {version}/{os}/{arch}/{ext} 的 https 模板；空=默认
	ReleasePage   string   `json:"release_page,omitempty"`   // 含 {version} 的 https 模板；空=默认
	Sources       []string `json:"sources,omitempty"`        // 上游拉取源列表；空=内置多源回退链
	IntervalSec   int      `json:"interval_sec,omitempty"`   // 自动拉取间隔秒数（60–86400）；0=默认 600
}

// ClientUpdateEffective 是 relay 当前实际向客户端下发的公告摘要。
type ClientUpdateEffective struct {
	LatestVersion string   `json:"latest_version,omitempty"`
	DownloadURL   string   `json:"download_url,omitempty"`
	ReleasePage   string   `json:"release_page,omitempty"`
	AutoUpdate    bool     `json:"auto_update"`
	Platforms     []string `json:"platforms,omitempty"` // 已就绪校验和的平台（已排序）
}

// ClientUpdateSyncState 是最近一次从上游源拉取客户端版本与校验和的状态。
type ClientUpdateSyncState struct {
	LastSyncAtMS    int64  `json:"last_sync_at_ms,omitempty"`
	LastSuccessAtMS int64  `json:"last_success_at_ms,omitempty"`
	LastSource      string `json:"last_source,omitempty"`
	LastVersion     string `json:"last_version,omitempty"`
	LastError       string `json:"last_error,omitempty"`
	InProgress      bool   `json:"in_progress"`
}

// ClientUpdateStatus 是 GET /v1/client-update 及写接口的响应。
type ClientUpdateStatus struct {
	// Managed 为 true 表示由动态策略接管；false 表示仍沿用启动参数或 --update-info-file。
	Managed            bool                  `json:"managed"`
	CanManage          bool                  `json:"can_manage"`
	CannotManageReason string                `json:"cannot_manage_reason,omitempty"`
	Config             ClientUpdateConfig    `json:"config"`
	Effective          ClientUpdateEffective `json:"effective"`
	Sync               ClientUpdateSyncState `json:"sync"`
	DefaultSources     []string              `json:"default_sources,omitempty"`
	DefaultDownloadURL string                `json:"default_download_url,omitempty"`
	DefaultReleasePage string                `json:"default_release_page,omitempty"`
}

// ClientUpdateRequest 是 POST /v1/client-update 的请求体。
type ClientUpdateRequest struct {
	ClientUpdateConfig
	Actor string `json:"actor,omitempty"`
}

// ClientUpdateSyncRequest 是 POST /v1/client-update/sync 的请求体。
type ClientUpdateSyncRequest struct {
	Actor string `json:"actor,omitempty"`
}
