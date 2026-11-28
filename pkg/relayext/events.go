package relayext

import "encoding/json"

// 事件类型（Event.Type）。调用方必须忽略不认识的类型（照样推进游标）。
const (
	EventRelayStarted  = "relay_started"  // data: RelayStartedData
	EventSession       = "session"        // data: SessionEventData
	EventConn          = "conn"           // data: ConnEventData
	EventTraffic       = "traffic"        // data: TrafficEventData
	EventDropped       = "dropped"        // data: DroppedData
	EventRelayStopping = "relay_stopping" // data: RelayStoppingData
)

// Event 是事件信封。Seq 在同一个事件日志（log_id）内严格递增、永不重用；
// Boot 是产生该事件的 relay 进程的 boot_id，调用方据此识别 relay 重启。
type Event struct {
	Seq  uint64          `json:"seq"`
	TsMs int64           `json:"ts_ms"` // 产生时刻（墙钟），Unix 毫秒
	Boot string          `json:"boot"`
	Type string          `json:"type"` // 取值见 Event* 常量
	Data json.RawMessage `json:"data"` // 按 Type 解码
}

// RelayStartedData 在事件日志打开后、relay 开始接受连接之前产生。
type RelayStartedData struct {
	Version     string `json:"version"`
	StartedAtMs int64  `json:"started_at_ms"`
	// PrevClean 是上次是否正常关停；无从得知时为 nil（JSON 为 null）。
	PrevClean    *bool `json:"prev_clean"`
	LogContinued bool  `json:"log_continued"` // 是否沿用了上次的日志
}

// 会话事件的 kind（仅供参考，消费方以 Session 的内容与 Revision 为准）。
const (
	SessionKindCreated     = "created"
	SessionKindShareReady  = "share_ready"
	SessionKindReused      = "reused"
	SessionKindJoined      = "joined"
	SessionKindActivated   = "activated"
	SessionKindDeactivated = "deactivated"
	SessionKindP2P         = "p2p"
	SessionKindAddr        = "addr"
	SessionKindClosed      = "closed"
)

// SessionEventData 在会话每次状态变化时产生。事件在锁内构造、锁外投递，顺序可能与真实顺序有
// 微小交错；Session.Revision 每会话单调递增，消费方按 Revision 取新。
type SessionEventData struct {
	Kind    string        `json:"kind"` // 取值见 SessionKind* 常量
	Session SessionRecord `json:"session"`
	// Span 是当前配对时段，没有时为 nil（JSON 为 null）。
	Span *SpanRecord `json:"span"`
}

// SessionRecord 是会话事件里的整份会话状态。时间戳都是 Unix 秒。
// 不含协助码明文：CodeFP 是 relay 审计日志同款的指纹，只在同一个 relay 进程内能与审计日志对上。
type SessionRecord struct {
	SessionID     string `json:"session_id"`
	CodeFP        string `json:"code_fp"`
	CreatedTS     int64  `json:"created_ts"`
	ClosedTS      *int64 `json:"closed_ts"` // 未结束为 nil（JSON 为 null）
	CloseReason   string `json:"close_reason"`
	ShareConnID   string `json:"share_conn_id"`
	HelpConnID    string `json:"help_conn_id"`
	Revision      int64  `json:"revision"`
	ShareIP       string `json:"share_ip"`
	ShareClientID string `json:"share_client_id"`
	ShareHost     string `json:"share_host"`
	ShareVersion  string `json:"share_version"`
	ShareNAT      string `json:"share_nat"`
	HelpIP        string `json:"help_ip"`
	HelpHost      string `json:"help_host"`
	HelpVersion   string `json:"help_version"`
	HelpNAT       string `json:"help_nat"`
	ShareSTUN     string `json:"share_stun"` // 两端上报的实际采用的 STUN，空表示未上报
	HelpSTUN      string `json:"help_stun"`
	JoinCount     int64  `json:"join_count"`
	// Bytes 是会话截至事件时刻的累计中转字节；不携带时为 nil（JSON 为 null）。
	Bytes *TrafficBytes `json:"bytes"`
}

// SpanRecord 是一个配对时段（share 与 help 都在线的一段）。时间戳都是 Unix 秒。
type SpanRecord struct {
	SessionID      string `json:"session_id"`
	ActiveTS       int64  `json:"active_ts"`
	DeactiveTS     *int64 `json:"deactive_ts"` // 仍在进行为 nil（JSON 为 null）
	DeactiveReason string `json:"deactive_reason"`
	P2PTS          *int64 `json:"p2p_ts"` // 未建立 P2P 为 nil（JSON 为 null）
	// P2PPath 是客户端上报的 P2P 路径，旧客户端为空。
	P2PPath     string `json:"p2p_path"`
	ShareConnID string `json:"share_conn_id"`
	HelpConnID  string `json:"help_conn_id"`
}

// TrafficBytes 是一组经 relay 中转的字节数。Up = share 端（被协助端）发出，Down = help 端（协助端）发出。
type TrafficBytes struct {
	TCPUp   uint64 `json:"tcp_up"`
	TCPDown uint64 `json:"tcp_down"`
	UDPUp   uint64 `json:"udp_up"`
	UDPDown uint64 `json:"udp_down"`
}

// 连接结果（ConnEventData.Outcome）。一条连接只产生一条连接事件，取该连接上出现过的最高级结果：
// scanned < failed < registered / joined < activated < rejected。
const (
	ConnOutcomeScanned    = "scanned"
	ConnOutcomeFailed     = "failed"
	ConnOutcomeRegistered = "registered"
	ConnOutcomeJoined     = "joined"
	ConnOutcomeActivated  = "activated"
	ConnOutcomeRejected   = "rejected"
)

// ConnEventData 是一条连接的结果。
type ConnEventData struct {
	IP      string `json:"ip"`
	Outcome string `json:"outcome"` // 取值见 ConnOutcome* 常量
	Detail  string `json:"detail"`
}

// TrafficEventData 是一个整分钟的流量样本，有变化才发；关停时补最后不足一分钟的。
type TrafficEventData struct {
	Minute int64 `json:"minute"` // 整分钟起点，Unix 秒
	// Total 是这一分钟内的全局增量。
	Total TrafficBytes `json:"total"`
	// Sessions 是自上次样本以来有变化的会话的累计值（单调不减，重复或乱序取较大值即可）。
	Sessions []SessionTraffic `json:"sessions"`
}

// SessionTraffic 是一个会话截至采样时刻的累计中转字节。
type SessionTraffic struct {
	SessionID string       `json:"session_id"`
	Bytes     TrafficBytes `json:"bytes"`
}

// DroppedData 记一批没有进入日志的事件：生产端队列满被丢弃（这些事件从未拿到序号）后，
// 在下一次能写入时补一条。也用于 EventLogInfo.LateDrops。
type DroppedData struct {
	Counts   DropCounts `json:"counts"`
	FromTsMs int64      `json:"from_ts_ms"`
	ToTsMs   int64      `json:"to_ts_ms"`
}

// RelayStoppingData 在正常关停、最终会话事件之后产生。
type RelayStoppingData struct {
	AtMs int64 `json:"at_ms"`
}

// EventsPage 是 GET /v1/events 的响应。Events 内部序号严格连续；没有新事件时为空数组（不是 null）。
type EventsPage struct {
	LogID  string  `json:"log_id"`
	BootID string  `json:"boot_id"`
	First  uint64  `json:"first"`
	Head   uint64  `json:"head"`
	Events []Event `json:"events"`
	// Gap 是请求的 after 之后、第一条仍保留的事件之前的前导缺口；没有缺口时为 nil（JSON 为 null）。
	Gap *Gap `json:"gap"`
}

// Gap 是一段丢失的序号区间 [From, To]。Counts 按完全落在缺口内的丢弃区间求和；
// 有任何一段条数未知或只与缺口部分重叠时 Partial 为真。
type Gap struct {
	From     uint64     `json:"from"`
	To       uint64     `json:"to"`
	Counts   DropCounts `json:"counts"`
	FromTsMs int64      `json:"from_ts_ms"`
	ToTsMs   int64      `json:"to_ts_ms"`
	Partial  bool       `json:"partial"`
}

// AckRequest 是 POST /v1/events/ack 的请求体：确认已持久处理到 Seq（含）。
type AckRequest struct {
	LogID string `json:"log_id"`
	Seq   uint64 `json:"seq"`
}
