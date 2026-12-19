package client

import (
	"testing"

	"github.com/remote-assist/tool/internal/proto"
)

// TestShareSendsDeskCursorOnlyWhenHelpAdvertises 锁定 G10 的兼容性硬约束的**消费端**：
// share 只有在 help 的 hello 里看到 desk_cursor 时才会令 Session.DeskCursor=true，
// 从而让 desktop_stream 发出 RATC 帧。旧页面不通告 → 完全不发 → 旧页面不会被不认识的
// 魔数打黑屏。
func TestShareSendsDeskCursorOnlyWhenHelpAdvertises(t *testing.T) {
	if _, sess, err := buildHelloAck(proto.NewHello(""), "CODE-1234", "", false); err != nil {
		t.Fatal(err)
	} else if sess.DeskCursor {
		t.Fatal("旧页面（不通告 desk_cursor）不应让 share 发 RATC")
	}

	hello := proto.NewHello("", proto.CapDeskCursor)
	if !proto.HasCapability(hello.Capabilities, proto.CapDeskCursor) {
		t.Fatalf("NewHello 带了前端能力却没并入通告: %v", hello.Capabilities)
	}
	_, sess, err := buildHelloAck(hello, "CODE-1234", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if !sess.DeskCursor {
		t.Fatal("help 显式声明 desk_cursor 后，share 应开启 RATC 发送")
	}
}

// TestHelpHelloCarriesFrontendCapsFromConfig 锁定 B1 的修法：前端能力必须来自持有页面的
// 进程（GUI → Config.FrontendCapabilities → HelpMode.frontendCaps），而不是 cli 的静态表。
// 这里直接构造 HelpMode 并核对它产出的 hello 能力集，防止有人又把 CapDeskCursor 塞回
// toolCapabilities 静态表（那会让「新 cli + 旧页面」的错配把旧页面打黑屏）。
func TestHelpHelloCarriesFrontendCapsFromConfig(t *testing.T) {
	// 默认（GUI 不声明）：字段为空、hello 不带 desk_cursor。
	hNo := NewHelpModeMCP(&Config{}, "CODE1234")
	if len(hNo.frontendCaps) != 0 {
		t.Fatalf("未配置时 frontendCaps 应为空，实际 %v", hNo.frontendCaps)
	}
	if proto.HasCapability(proto.NewHello(hNo.minProto, hNo.frontendCaps...).Capabilities, proto.CapDeskCursor) {
		t.Fatal("未配置 FrontendCapabilities 时 hello 不应含 desk_cursor")
	}

	// 声明后：构造函数必须把 Config 的值**原样填进字段**（用 NewHelpMode 也验证一遍，
	// 因为命令行 help 走的是它）。
	want := []string{proto.CapDeskCursor}
	for name, h := range map[string]*HelpMode{
		"mcp":  NewHelpModeMCP(&Config{FrontendCapabilities: want}, "CODE1234"),
		"sssh": NewHelpMode(&Config{FrontendCapabilities: want}, "CODE1234", "127.0.0.1:2222"),
	} {
		if len(h.frontendCaps) != 1 || h.frontendCaps[0] != proto.CapDeskCursor {
			t.Fatalf("[%s] 构造函数未把 Config.FrontendCapabilities 填进 HelpMode，实际 %v", name, h.frontendCaps)
		}
		// 真实握手入口就是 NewHello(h.minProto, h.frontendCaps...)（help_mcp.go / help_bootstrap.go 各一处）；
		// 只要字段正确，hello 必然带上该能力位。
		if !proto.HasCapability(proto.NewHello(h.minProto, h.frontendCaps...).Capabilities, proto.CapDeskCursor) {
			t.Fatalf("[%s] 配置了 FrontendCapabilities 后 hello 应含 desk_cursor", name)
		}
	}
}
