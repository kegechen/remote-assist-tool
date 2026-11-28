package relayext

// relay 监听参数的默认值，是唯一来源：cmd/relay 的命令行默认值与 Windows 服务配置默认值都引用
// 这里；外部工具按 relay 的命令行或服务配置推导监听端口时，缺省项也取这里的值，不另抄一份。
const (
	// DefaultListenAddr 是主监听（TCP，--listen；服务配置 listen）的默认地址。
	DefaultListenAddr = ":8443"
	// DefaultQUICAddr 是 QUIC/UDP 监听（--quic-listen；服务配置 quic_listen）的默认地址，空串表示默认不开。
	DefaultQUICAddr = ""
	// DefaultSTUNAddr 是 STUN 监听（--stun；服务配置 stun）的默认地址，空串表示默认不开。
	DefaultSTUNAddr = ""
	// DefaultPlain 是是否用明文 TCP（--plain；服务配置 plain）的默认值：默认走 TLS。
	DefaultPlain = false
)
