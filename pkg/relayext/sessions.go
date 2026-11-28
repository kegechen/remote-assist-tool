package relayext

// SessionsResponse 是 GET /v1/sessions 的响应：relay 在同一时刻取下的会话快照。
//
// Sessions 是 share 端在线的会话，relay 总是输出数组（没有会话时为 []）。Away 是 share 端
// 暂时掉线、协助端仍连着的会话，没有时省略。两个列表都按 CreatedAt、SessionID 升序。
type SessionsResponse struct {
	SampledAtMS int64         `json:"sampled_at_ms"`
	Sessions    []SessionView `json:"sessions"`
	Away        []SessionView `json:"away,omitempty"`
}

// SessionView 是一个会话在某一时刻的只读快照，全部是值字段，不引用 relay 内部状态。
//
// 时间戳：CreatedAt、ExpiresAt、P2PSince 以及 PeerView.ConnectedAt 是 Unix 秒；SampledAtMS
// 是 Unix 毫秒，同一份快照里所有会话相同。
//
// 外部工具需要附加自己的字段时，可以把 SessionView 嵌入自己的结构体，序列化后仍是平铺的一层对象。
type SessionView struct {
	SessionID string `json:"session_id"`
	Code      string `json:"code"`

	// ShareIP 是 share 端连接的来源 IP（不含端口）。Share 在线时总有值；Away 列表里为空。
	ShareIP string `json:"share_ip"`
	// ShareHost 是 share 端自报的 "用户@主机 系统 架构"，旧客户端不报时为空。
	ShareHost    string `json:"share_host,omitempty"`
	ShareVersion string `json:"share_version"`
	// ShareNAT 是 share 端地址通告里的 NAT 类型，还没通告时为空。
	ShareNAT string `json:"share_nat,omitempty"`

	// HelpOnline 表示协助端已加入且不在断线防抖窗口内。
	HelpOnline  bool   `json:"help_online"`
	HelpIP      string `json:"help_ip,omitempty"`
	HelpHost    string `json:"help_host,omitempty"`
	HelpVersion string `json:"help_version,omitempty"`

	CreatedAt int64 `json:"created_at"`
	ExpiresAt int64 `json:"expires_at"`

	// Share、Help 是两端连接的详细信息。Help 在没有协助端时为 nil；Away 列表里 Share 为零值。
	Share PeerView  `json:"share"`
	Help  *PeerView `json:"help,omitempty"`

	// HelpReconnecting 表示协助端连接已断开、relay 仍在断线防抖窗口内等它重连：此时 Help
	// 仍是断开前的连接，HelpOnline 为 false。
	HelpReconnecting bool `json:"help_reconnecting,omitempty"`

	// SameNetwork 表示两端连接来自同一个公网 IP（与 relay 下发对端地址时的同网判断一致），
	// 只在有 Help 时有意义。
	SameNetwork bool `json:"same_network,omitempty"`

	// ConnMode 是数据面的连接方式，取值见 ConnModeWaiting / ConnModeRelay / ConnModeP2P。
	//
	// ConnModeP2P 表示 share 端持续上报 P2P 隧道存活：注册/心跳携带 p2p_alive，relay 据此维护
	// 一个约两分钟到期的租约，relay 重启后由 share 重连上报恢复。租约只反映客户端一侧的直连
	// 状态：客户端之后仍可能继续经 relay 收发，P2P 失效回落到 relay 时也不会通知 relay。标为
	// P2P 而 RelayBytes 仍在增长，说明仍在中转。
	ConnMode string `json:"conn_mode"`
	// P2PSince 是 ConnMode 为 ConnModeP2P 时首次上报 P2P 打通的时刻（Unix 秒），其他时候为 0。
	P2PSince int64 `json:"p2p_since,omitempty"`
	// P2PPath 是 ConnMode 为 ConnModeP2P 时隧道实际走的路径（P2PPathDirect / P2PPathUDPRelay），
	// 无法判断（例如旧客户端不上报）时为空。
	P2PPath string `json:"p2p_path,omitempty"`

	// RelayBytes 是经 relay 中转的累计字节数，relay 不计数时为全零。
	RelayBytes  RelayBytesView `json:"relay_bytes"`
	SampledAtMS int64          `json:"sampled_at_ms"`
}

// SessionView.ConnMode 的取值。
const (
	// ConnModeWaiting：还没有可用的协助端（未加入或处于断线防抖窗口）。
	ConnModeWaiting = "waiting"
	// ConnModeRelay：两端都在线，数据经 relay 中转。
	ConnModeRelay = "relay"
	// ConnModeP2P：两端都在线，客户端已上报 P2P 打通。
	ConnModeP2P = "p2p"
)

// SessionView.P2PPath 的取值，与客户端上报的路径一致。
const (
	// P2PPathDirect：两端打洞直连。
	P2PPathDirect = "direct"
	// P2PPathUDPRelay：经 relay 的 UDP 中继（打洞失败后的兜底，流量仍经 relay）。
	P2PPathUDPRelay = "udp_relay"
)

// RelayBytesView 是一个会话经 relay 中转的累计字节数。Up 是 share→help 方向，Down 是
// help→share 方向；Up = TCPUp + UDPUp，Down = TCPDown + UDPDown。
type RelayBytesView struct {
	Up      uint64 `json:"up"`
	Down    uint64 `json:"down"`
	TCPUp   uint64 `json:"tcp_up"`
	TCPDown uint64 `json:"tcp_down"`
	UDPUp   uint64 `json:"udp_up"`
	UDPDown uint64 `json:"udp_down"`
}

// PeerView 是会话一端连接的快照。
type PeerView struct {
	// ConnID 是 relay 分配给这条连接的 ID。
	ConnID string `json:"conn_id"`
	// ClientID 是客户端注册时上报的稳定设备 ID；协助端不报，恒为空。
	ClientID string `json:"client_id,omitempty"`
	Host     string `json:"host,omitempty"`
	Version  string `json:"version,omitempty"`
	// Addr 是 relay 看到的连接来源地址（IP:端口）。
	Addr string `json:"addr,omitempty"`
	// PublicAddr、PrivateAddr、NAT 来自客户端的地址通告。
	PublicAddr  string `json:"public_addr,omitempty"`
	PrivateAddr string `json:"private_addr,omitempty"`
	NAT         string `json:"nat,omitempty"`
	// STUNServer 是客户端探测公网地址时实际使用的 STUN 服务器（host:port），STUNMs 是这次
	// 探测的耗时（毫秒）；客户端不报或上报值不合法时为空 / 0。
	STUNServer string `json:"stun_server,omitempty"`
	STUNMs     int64  `json:"stun_ms,omitempty"`
	// ConnectedAt 是这条连接接入 relay 的时刻（Unix 秒）。
	ConnectedAt int64 `json:"connected_at"`
	// PublicAddrGuessed 表示客户端没有通告公网地址，PublicAddr 是 relay 用连接来源 IP 加
	// 内网端口拼出来的猜测值。
	PublicAddrGuessed bool `json:"public_addr_guessed,omitempty"`
}
