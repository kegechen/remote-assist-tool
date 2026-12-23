package proto

import (
	"encoding/json"
)

// MessageType 消息类型
type MessageType string

const (
	MsgRegisterRequest  MessageType = "register_request"
	MsgRegisterResponse MessageType = "register_response"
	MsgJoinRequest      MessageType = "join_request"
	MsgJoinResponse     MessageType = "join_response"
	MsgTunnelData       MessageType = "tunnel_data"
	MsgHeartbeat        MessageType = "heartbeat"
	MsgError            MessageType = "error"
	MsgSessionReady     MessageType = "session_ready"
	// P2P related messages
	MsgPeerAddrAdvertise MessageType = "peer_addr_advertise"
	MsgPeerAddrReady     MessageType = "peer_addr_ready"
	MsgP2PTestPacket     MessageType = "p2p_test_packet"
	MsgP2PConnected      MessageType = "p2p_connected"
	// Claude Code 工具通道
	MsgToolHello    MessageType = "tool_hello"
	MsgToolHelloAck MessageType = "tool_hello_ack"
	MsgToolReq      MessageType = "tool_req"
	MsgToolResp     MessageType = "tool_resp"
	MsgToolStream   MessageType = "tool_stream"
	MsgToolCancel   MessageType = "tool_cancel"
	// MsgDeskReport 是 help 端对桌面流数据报通道的周期反馈（工具协议 v3；只在会话启用
	// 数据报时发送，靠 relay 2.0 的 dgram_fwd 能力门控，旧 relay 不会遇到它）。
	MsgDeskReport MessageType = "desk_report"

	// MsgP2PResumeAck share 接受续会话后经 P2P 隧道回给 help 的确认（载荷 P2PResumeAck）。
	//
	// 只能在 P2P 隧道上发，绝不能发给 relay：relay 对不认识的消息类型一律断开连接
	// （handleMessage 的 default 分支），旧 relay 都是如此。旧版 help 的 P2P 读循环
	// 收到它只会忽略。
	MsgP2PResumeAck MessageType = "p2p_resume_ack"
)

// Message 协议消息
type Message struct {
	Type    MessageType     `json:"type"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// RegisterRequest 被协助端注册请求
type RegisterRequest struct {
	ClientID string `json:"client_id,omitempty"`
	Version  string `json:"version,omitempty"`
	Host     string `json:"host,omitempty"` // 身份串 "user@host 系统 架构"（sysinfo.Summary），看板展示用；旧客户端不发
	// SupportsUpdateNotice 表示能自行显示 UpdateInfo，relay 不再发送旧版兼容提示。
	SupportsUpdateNotice bool `json:"supports_update_notice,omitempty"`
	// RequestCode 期望复用的协助码：share 进程内缓存的上一次所得之码。relay 在码可用时原样复用，
	// 使码在 share 进程存活期间不变（relay 重启、share 离线超宽限后重连也能找回）。旧 relay 忽略。
	RequestCode string `json:"request_code,omitempty"`
	// ReuseToken 持有证明：上一次注册响应里 relay 下发的 RegisterResponse.ReuseToken。relay 只在令牌
	// 验证通过（绑定了该码、本 ClientID、原始签发时间）时才允许复用 RequestCode，否则一律发新码——
	// 防止他人凭泄露的协助码抢先注册占码。旧 share 不发、旧 relay 忽略。
	ReuseToken string `json:"reuse_token,omitempty"`
	// SupportsStickyCode 表示客户端理解 RegisterResponse.CodeSticky 且 expires_at==0 的"无到期"语义。
	SupportsStickyCode bool `json:"supports_sticky_code,omitempty"`
	// P2PAlive 表示本端当前有存活的 P2P 直连隧道。share 重连注册时带上，让 relay 的会话快照在 relay 重启后仍能显示连接方式
	// （协助端到 relay 的连接重启后不在，P2P 数据隧道仍通）。指针区分「无上报能力」（nil，旧客户端）与「明确报告断开」
	// （false）：旧 relay 的 bool 字段照常解码（false 也能解出、只是不使用），nil 与 false 都按旧行为处理；新 relay 依赖
	// 这一区分决定是否记账，旧客户端的心跳不带字段，绝不能被当成「报告断开」。旧客户端不发、旧 relay 忽略。
	P2PAlive *bool `json:"p2p_alive,omitempty"`
	// KeepHelp share 重连时声明：它和协助端之间的 P2P 直连在自己掉线期间一直通着，值是那个
	// 协助端连接的标识（SessionReady.HelpTag）。relay 复用会话时若该协助端仍在线、没换人，就保留
	// 配对、不再让它重新加入（RegisterResponse.HelpKept）。旧 share 不发、旧 relay 忽略，都回到
	// 「踢掉协助端、要求重新加入」的旧行为。
	KeepHelp string `json:"keep_help,omitempty"`
	// DirectorySerial 客户端本地缓存的节点列表序号，没有缓存时为 0。字段出现即声明本客户端理解节点列表协议：
	// relay 的列表比客户端的新时在响应里下发列表；节点排空、停用时按新协议拒绝（NODE_DRAINING / NODE_DISABLED）。
	// 用指针是为了区分「没有缓存（0）」和「旧客户端（不发）」。旧 relay 忽略。
	DirectorySerial *uint64 `json:"directory_serial,omitempty"`
	// DirectoryKeySerial 客户端缓存的列表所用状态密钥的授权序号，没有缓存时为 0。
	// 列表的新旧按（状态密钥授权序号, 列表序号）的字典序比较：换了状态密钥后列表序号可以从头算，只比列表序号会漏发。
	DirectoryKeySerial uint64 `json:"directory_key_serial,omitempty"`
	// Caps 本连接的能力声明（见 proto.CapQuicDatagram）。只在自己这条到 relay 的连接确实是
	// 支持 RFC 9221 数据报的 QUIC 连接时才声明。旧 relay 忽略本字段。
	Caps []string `json:"caps,omitempty"`
}

// 客户端在 RegisterRequest/JoinRequest 的 Caps 里声明的能力位。
// CapQuicDatagram：本连接可收发 QUIC 数据报（relay 2.0 据此决定能不能给会话转发数据报）。
const CapQuicDatagram = "quic_datagram"

// relay 在 RegisterResponse/JoinResponse/SessionReady 的 Caps 里通告的能力位。
// RelayCapDgramFwd：本 relay 支持在会话两端的 QUIC 连接之间转发数据报（relay 2.0+）。
const RelayCapDgramFwd = "dgram_fwd"

// RegisterResponse 注册响应
type RegisterResponse struct {
	Code string `json:"code"`
	// ExpiresAt 为 0 且 CodeSticky 为 true 表示码在 share 在线期间一直有效（无固定到期时刻）。
	ExpiresAt int64 `json:"expires_at"`
	// CodeSticky relay 声明码在 share 在线期间恒定有效、掉线宽限内/relay 状态在时可复用。旧 relay 不发。
	CodeSticky bool `json:"code_sticky,omitempty"`
	// ReuseToken relay 签发的复用令牌（只给 share，不是协助码，不得展示给协助端或写入协助信息），
	// share 仅缓存在进程内存里，重连时随 RegisterRequest.ReuseToken 回传以证明自己是码的原持有者。旧 relay 不发。
	ReuseToken string `json:"reuse_token,omitempty"`
	UpdateInfo
	// STUNServers relay 建议的 STUN 服务器（host:port，--advertise-stun）；新版客户端把它们
	// 加入公网地址发现的竞速候选。旧 relay 不发、旧客户端忽略。
	STUNServers []string `json:"stun_servers,omitempty"`
	// HelpKept 只回应 RegisterRequest.KeepHelp：relay 保留了原协助端的配对，会话照旧可用，
	// 不会再有 SessionReady。旧 relay 不发，share 按「等协助端重新加入」处理。
	HelpKept bool `json:"help_kept,omitempty"`
	// Directory relay 手里比客户端更新的节点列表（签名信封，客户端必须自行验签后才能使用）。
	// 只发给声明了 directory_serial、且列表比 relay 的旧的客户端。
	Directory json.RawMessage `json:"directory,omitempty"`
	// NodeStatus 本节点在列表里的状态（active / draining），只在节点模式下发给声明了 directory_serial 的 share。
	// draining 表示 share 应在空闲时迁到别的节点。
	NodeStatus string `json:"node_status,omitempty"`
	// Caps relay 自身能力通告（见 proto.RelayCapDgramFwd 等）。旧 relay 不发、旧客户端忽略。
	Caps []string `json:"caps,omitempty"`
	// Datagram 续会话（HelpKept）时本会话是否满足 relay 转发 QUIC 数据报条件（新 share 连接与
	// 被保留的 help 连接都声明了 quic_datagram）。首次注册时还没有 help，恒为 false，真正的
	// 判定结果随 JoinResponse/SessionReady 下发。
	Datagram bool `json:"datagram,omitempty"`
}

// UpdateInfo relay 下发的新版本软提示（旧 relay 不发、旧客户端忽略）。只用于提示，
// 客户端与自身版本比较后决定是否打印，从不因此拒绝连接。
type UpdateInfo struct {
	LatestVersion string `json:"latest_version,omitempty"`
	// DownloadURL 下载链接模板，支持 {os}/{arch}/{ext} 占位，由客户端按目标平台展开。
	DownloadURL string `json:"download_url,omitempty"`
	// ReleasePage 平台推断不出来时的兜底链接。
	ReleasePage string `json:"release_page,omitempty"`
	// DeprecatedNotice 客户端版本低于 relay 设定的最低推荐版本时的醒目提醒（例如即将停止服务、
	// 中继单次限时与冷却规则）。仅用于提示；旧 relay 不发，旧客户端忽略。
	DeprecatedNotice string `json:"deprecated_notice,omitempty"`
	// SHA256 是 DownloadURL 展开后产物的小写十六进制校验和，供客户端自升级下载后校验。
	// 空值表示 relay 不允许客户端自升级。旧 relay 不发、旧客户端忽略。
	//
	// DownloadURL 含 {os}/{arch} 占位时各平台产物不同、校验和也不同，此时用
	// SHA256ByPlatform 按平台给出；只给这一条单值时，客户端仅在一个平台能校验通过
	// （其余平台校验失败、不会安装），所以多平台发布要逐平台填。
	SHA256 string `json:"sha256,omitempty"`
	// SHA256ByPlatform 是「os/arch → 校验和」，覆盖 SHA256。存在时，本平台没有条目
	// 就视为不允许自升级（不拿别的平台的校验和去验），避免装错产物。旧 relay 不发、
	// 旧客户端忽略。
	SHA256ByPlatform map[string]string `json:"sha256_by_platform,omitempty"`
	// AutoUpdate 是 relay 声明「允许客户端自升级」的能力位。运维显式打开才下发，默认 false；
	// 客户端本地还要单独开启 --self-update 才真正下载。旧 relay 不发、旧客户端忽略。
	AutoUpdate bool `json:"auto_update,omitempty"`
}

// JoinRequest 协助端加入请求
type JoinRequest struct {
	Code                 string `json:"code"`
	Version              string `json:"version,omitempty"`
	Host                 string `json:"host,omitempty"` // 同 RegisterRequest.Host
	SupportsUpdateNotice bool   `json:"supports_update_notice,omitempty"`
	// SupportsCanonicalCode 表示本协助端理解 JoinResponse.Code（relay 实际匹配上的
	// 规范码）并会按它派生会话密钥。relay 仅对声明了本字段的 join 按大写不敏感匹配
	// 并回规范码；未声明（旧 help 用自己输入的码派生密钥，relay 不能代做）保持精确
	// 比对。旧 relay 忽略本字段。
	SupportsCanonicalCode bool `json:"supports_canonical_code,omitempty"`
	// ResumeProof 只在「P2P 隧道还通着、help 重新加入 relay」时携带，证明自己就是正和
	// share 跑 P2P 的那个协助端（见 resume.go）。relay 原样放进 SessionReady.ResumeProof
	// 转给 share。旧 relay 忽略本字段，share 收不到证明，会按换人处理。
	ResumeProof *P2PResumeProof `json:"resume_proof,omitempty"`
	// DirectorySerial、DirectoryKeySerial 同 RegisterRequest 的同名字段。
	DirectorySerial    *uint64 `json:"directory_serial,omitempty"`
	DirectoryKeySerial uint64  `json:"directory_key_serial,omitempty"`
	// ClientID 设备标识：由本机持久 ClientID 与 relay 证书指纹单向派生，不是 share 的 RegisterRequest.ClientID
	// 原文（原文能让 relay 接管 share 的会话），每个 relay 收到的值都不同。relay 只用它派生黑名单的设备键：
	// join 失败按设备计分、按设备封禁。客户端自报，可伪造，不作身份凭据。旧 relay 忽略本字段。
	ClientID string `json:"client_id,omitempty"`
	// Caps 本连接的能力声明（见 proto.CapQuicDatagram）。旧 relay 忽略。
	Caps []string `json:"caps,omitempty"`
}

// JoinResponse 加入响应
type JoinResponse struct {
	Success     bool   `json:"success"`
	SessionID   string `json:"session_id,omitempty"`
	Error       string `json:"error,omitempty"`
	PeerVersion string `json:"peer_version,omitempty"`
	PeerHost    string `json:"peer_host,omitempty"` // share 端身份串（同 RegisterRequest.Host；旧 relay 不发）
	UpdateInfo
	STUNServers []string `json:"stun_servers,omitempty"` // 同 RegisterResponse.STUNServers
	// Code 是 relay 实际匹配上的规范协助码，仅发给声明了 supports_canonical_code
	// 的 join：help 端手打小写时需按它派生会话密钥（share 端总是用 relay 下发的
	// 原码）。旧 relay 不发本字段，help 端保持用输入的码。
	Code string `json:"code,omitempty"`
	// Directory 同 RegisterResponse.Directory，只在加入成功时下发。
	Directory json.RawMessage `json:"directory,omitempty"`
	// Caps relay 能力通告（同 RegisterResponse.Caps）。旧 relay 不发、旧客户端忽略。
	Caps []string `json:"caps,omitempty"`
	// Datagram 本会话是否满足 relay 转发 QUIC 数据报（relay 有 dgram_fwd 且两端连接都声明
	// 了 quic_datagram 且 QUIC 数据报协商成功）。任一端/旧 relay 不满足一律 false。
	Datagram bool `json:"datagram,omitempty"`
}

// TunnelData 隧道数据
type TunnelData struct {
	Data []byte `json:"data"`
}

// Heartbeat 心跳
type Heartbeat struct {
	Timestamp int64 `json:"timestamp"`
	// P2PAlive 表示本端当前是否有存活的 P2P 直连隧道。share 经心跳持续上报，relay 据此维护带到期时间的
	// P2P 租约。指针区分「无上报能力」（nil，v1.4.0 之前的客户端心跳不带该字段）与「明确报告断开」（false）：
	// 新 relay 只对非 nil 的值记账，nil 维持旧的推断语义；明确定断开时租约立即失效。
	P2PAlive *bool `json:"p2p_alive,omitempty"`
	// UpdateInfo 仅由 relay 在心跳回包里按需附带：当 relay 侧的有效升级公告相对该连接上次收到
	// 的内容发生变化时下发，使长期在线的客户端无需等到重连即可感知新版本。未变化时为 nil（omitempty），
	// 旧客户端收到会直接忽略未知字段，完全兼容。
	UpdateInfo *UpdateInfo `json:"update_info,omitempty"`
}

// SessionReady 会话就绪通知
type SessionReady struct {
	SessionID   string `json:"session_id"`
	PeerVersion string `json:"peer_version,omitempty"`
	PeerHost    string `json:"peer_host,omitempty"` // help 端身份串（同 JoinRequest.Host；旧 relay 不发）
	// ResumeProof relay 透传的 JoinRequest.ResumeProof。share 据此判断加入的是否为原协助端，
	// 是则保留仍在工作的 P2P 隧道。旧 relay 不发；没有或校验不过都按新协助端处理。
	ResumeProof *P2PResumeProof `json:"resume_proof,omitempty"`
	// HelpTag relay 给这次加入的协助端连接的标识，只用于 share 重连时回传（RegisterRequest.KeepHelp），
	// 让 relay 确认在线的仍是 share 与之跑着 P2P 的那个协助端连接。旧 relay 不发。
	HelpTag string `json:"help_tag,omitempty"`
	// Caps relay 能力通告（同 RegisterResponse.Caps）。旧 relay 不发、旧客户端忽略。
	Caps []string `json:"caps,omitempty"`
	// Datagram 同 JoinResponse.Datagram：本会话是否满足 relay 转发 QUIC 数据报条件。
	Datagram bool `json:"datagram,omitempty"`
}

// ErrorMessage 错误消息
type ErrorMessage struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ErrorMessage.Code 里对两端都有语义的几个值。收发两侧原先各写各的字符串字面量，
// 改一处漏一处就退化成「只打日志」的静默失联，因此收拢到协议包里。
const (
	// ErrCodePeerDisconnected 对端到 relay 的连接已断开：发给 help 时指 share 掉线，发给
	// share 时指 help 掉线且已过去抖窗口。两侧之间没有仍通的 P2P 直连时，收到即视为当前会话
	// 结束；有的话先保留直连，等对端重新接入 relay（见 RegisterRequest.KeepHelp、
	// JoinRequest.ResumeProof）。
	ErrCodePeerDisconnected = "PEER_DISCONNECTED"
	// ErrCodePeerReconnected share 换了新连接（热升级 / 重注册），旧 help 必须重新 Join。
	// relay 发完这条会立刻关掉旧 help 的连接。
	ErrCodePeerReconnected = "PEER_RECONNECTED"
	// ErrCodeClientIDConflict 同一持久 ClientID 的 share 已在别的进程在线，且两边在互相
	// 顶替（典型是旧版 share 没退出又起了新版）。relay 拒绝后来者、保留在线的那个；
	// 收到的 share 应提示用户停掉另一个进程，并退避重试。
	ErrCodeClientIDConflict = "CLIENT_ID_CONFLICT"
	// ErrJoinSessionBusySameAddr 是 JoinResponse.Error 的专用标记：同一协助码已有协助端，
	// 且新加入的连接与现有协助端来自同一来源地址。relay 只在同源时下发它，对其它来源仍回
	// 统一的 "join failed"，不给外部猜测者增加枚举信号。
	ErrJoinSessionBusySameAddr = "session busy: same address"
	// ErrCodeNodeDraining 本节点在节点列表里被标为排空：拒绝声明了 directory_serial 的 share 新注册，
	// 客户端应改选别的节点。凭复用令牌取回原码的重连照常接受。
	ErrCodeNodeDraining = "NODE_DRAINING"
	// ErrCodeNodeDisabled 本节点在节点列表里被停用：拒绝所有注册（含复用）。已建立的会话不受影响。
	ErrCodeNodeDisabled = "NODE_DISABLED"
	// ErrCodeOutdatedRelayLimit 客户端版本过低，走中继单次会话达到时长上限被主动断开。
	ErrCodeOutdatedRelayLimit = "OUTDATED_RELAY_LIMIT"
)

// PeerAddrAdvertise 对等端地址通告（发送给服务器）
type PeerAddrAdvertise struct {
	PublicAddr  string `json:"public_addr"`        // "ip:port"
	PrivateAddr string `json:"private_addr"`       // "ip:port"
	NATType     string `json:"nat_type,omitempty"` // NAT 类型: "open", "cone", "symmetric"
	// STUNServer / STUNMs：实际采用的 STUN 服务器与发现耗时（毫秒），供 relay 统计各 STUN
	// 来源的 P2P 成功率。未拿到公网地址时为空 / 0。旧客户端不发、旧 relay 忽略。
	STUNServer string `json:"stun_server,omitempty"`
	STUNMs     int64  `json:"stun_ms,omitempty"`
}

// PeerAddrReady 对等端地址就绪（服务器转发给对方）
type PeerAddrReady struct {
	PeerPublicAddr  string `json:"peer_public_addr"`
	PeerPrivateAddr string `json:"peer_private_addr"`
	IsShare         bool   `json:"is_share"`                // true if this is for the share side
	SameNetwork     bool   `json:"same_network,omitempty"`  // 两端是否在同一网络
	PeerNATType     string `json:"peer_nat_type,omitempty"` // 对端 NAT 类型
}

// DeskReport 是 help 端发给 share 端的桌面流数据报反馈（工具协议 v3）。ID 明文用于路由，
// Body 用 DeskReportAAD(ID) 加封的 JSON（DeskReportBody）——AAD 绑死调用 ID，防改挂。
type DeskReport struct {
	ID   uint64 `json:"id"`
	Body []byte `json:"body"`
}

// DeskReportBody 是反馈明细（累计计数，丢一份报告可由差值自愈）。Stalled 表示「启用数据报
// 但已经收不到完整帧」：share 收到后把本次调用余下帧切回可靠流。
type DeskReportBody struct {
	FramesOK      uint32 `json:"frames_ok"`
	FramesBad     uint32 `json:"frames_bad"`
	ShardsRecv    uint32 `json:"shards_recv"`
	ShardsMissing uint32 `json:"shards_missing"`
	Bytes         uint64 `json:"bytes"`
	Stalled       bool   `json:"stalled,omitempty"`
	TsMs          int64  `json:"ts_ms,omitempty"`
	// NeedKeyframe PLI（Picture Loss Indication）：接收端因缺帧进入 waitKey 等待关键帧时
	// 置位，通知发送端立即出 IDR 而无需死等自然 GOP，消除画面冻结/延迟恢复。
	NeedKeyframe bool `json:"need_keyframe,omitempty"`
	// PLIOnly 表示本条报告是由缺帧瞬间立即触发的 PLI 快捷通知（而非完整 500ms 统计窗）：
	// 发送端仅消费其中的 NeedKeyframe / MaxRunLost，不拿不完整窗口计算丢帧率，避免单帧
	// 偶发丢包被放大为 100% 坏帧率误伤 ABR 清晰度。
	PLIOnly bool `json:"pli_only,omitempty"`
	// MaxRunLost 本报告窗口内单块观测到的最大连续丢片数（无线突发丢包特征），供发送端
	// 动态抬高小帧最低 FEC 校验片数，防止突发连丢击穿 1 片校验。
	MaxRunLost uint16 `json:"max_run_lost,omitempty"`
	// QueueMs 本报告窗口内观测到的相对基线排队延迟增量（ms），用于区分「真实拥塞排队」
	// 与「非拥塞无线突发丢包」：非拥塞突发优先加 FEC 而非盲目砍码率牺牲清晰度。
	QueueMs int32 `json:"queue_ms,omitempty"`
}

// P2PConnected 打通 P2P 隧道后告诉 relay（MsgP2PConnected）。
type P2PConnected struct {
	SessionID string `json:"session_id"`
	// Path 隧道实际走的路，见 P2PPathDirect / P2PPathUDPRelay。旧客户端不发，按未知处理；
	// 旧 relay 忽略此字段。
	Path string `json:"path,omitempty"`
}

const (
	// P2PPathDirect 两端打洞直连，数据不经服务器。
	P2PPathDirect = "direct"
	// P2PPathUDPRelay 打洞失败后经 relay 的 UDP 中继（--stun 指向的 3478）转发：
	// 走的是同一套 UDP 隧道，但流量仍经服务器，不是 P2P 直连。
	P2PPathUDPRelay = "udp_relay"
)

// P2PTestPacket P2P 测试包
type P2PTestPacket struct {
	SessionID string `json:"session_id"`
	Random    string `json:"random"`
	// MAC 以协助码派生密钥对 SessionID/Random/发送方身份做的 HMAC，见 punch.go。
	// 空值只可能来自不认识这个字段的旧版本，一律按认证失败处理。
	MAC string `json:"mac,omitempty"`
}

// NewMessage 创建消息
func NewMessage(msgType MessageType, payload interface{}) (*Message, error) {
	m := &Message{Type: msgType}
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		m.Payload = data
	}
	return m, nil
}

// ParseMessage 解析消息
func ParseMessage(data []byte) (*Message, error) {
	var m Message
	err := json.Unmarshal(data, &m)
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// DecodePayload 解码payload
func DecodePayload(m *Message, v interface{}) error {
	return json.Unmarshal(m.Payload, v)
}

// MustMarshal 序列化消息
func MustMarshal(msg interface{}) []byte {
	data, _ := json.Marshal(msg)
	return data
}
