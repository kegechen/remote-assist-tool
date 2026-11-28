package relayext

import "testing"

// relay 的命令行默认值、Windows 服务配置默认值都引用这些常量，外部工具也按它们推导 relay
// 监听端口；改这里的值就是改 relay 的默认行为，必须有意为之，所以逐个固定。
func TestRelayListenDefaults(t *testing.T) {
	if DefaultListenAddr != ":8443" {
		t.Errorf("DefaultListenAddr = %q, want %q", DefaultListenAddr, ":8443")
	}
	if DefaultQUICAddr != "" {
		t.Errorf("DefaultQUICAddr = %q, want empty (QUIC listener off by default)", DefaultQUICAddr)
	}
	if DefaultSTUNAddr != "" {
		t.Errorf("DefaultSTUNAddr = %q, want empty (STUN listener off by default)", DefaultSTUNAddr)
	}
	if DefaultPlain {
		t.Error("DefaultPlain = true, want false (TLS by default)")
	}
}
