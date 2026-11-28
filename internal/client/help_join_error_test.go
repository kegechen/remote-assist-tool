package client

import (
	"errors"
	"strings"
	"testing"

	"github.com/remote-assist/tool/internal/proto"
)

// TestJoinFailureErrorMapping 验证 join 失败文案映射：
// relay 下发同源占用标记时给专用文案，暂停加入时给「稍后重试」，其余统一给并列原因提示。
func TestJoinFailureErrorMapping(t *testing.T) {
	if err := joinFailureError(proto.ErrJoinSessionBusySameAddr); !errors.Is(err, ErrSessionBusySameAddr) {
		t.Fatalf("同源占用应映射为 ErrSessionBusySameAddr，实际 %v", err)
	}
	// 封禁最先判：不能被归进 ErrJoinFailed，否则会提示用户去核对协助码。
	if err := joinFailureError(proto.BlockedMessage); !errors.Is(err, proto.ErrBlocked) || errors.Is(err, ErrJoinFailed) {
		t.Fatalf("封禁应映射为 proto.ErrBlocked，实际 %v", err)
	}
	// 暂停加入的专用标记：给「稍后重试」，不归进 ErrJoinFailed，否则用户会去核对协助码。
	err := joinFailureError(proto.ErrJoinUnavailable)
	if !errors.Is(err, ErrJoinUnavailable) || errors.Is(err, ErrJoinFailed) {
		t.Fatalf("暂停加入应映射为 ErrJoinUnavailable，实际 %v", err)
	}
	if got, want := err.Error(), "服务暂时不可用，请稍后重试"; got != want {
		t.Fatalf("暂停加入的文案 = %q，应为 %q", got, want)
	}
	// 文案不能带会被界面文本分类误判的词：join failed 像协助码错误、拒绝像连接被拒、timeout 像网络超时。
	for _, bad := range []string{"join failed", "拒绝", "timeout"} {
		if strings.Contains(strings.ToLower(err.Error()), bad) {
			t.Fatalf("暂停加入的文案不应含 %q：%q", bad, err.Error())
		}
	}
	// relay 暂停期间没有为它计失败：不算被拒，续会话重连不能把它计入「连续被拒就放弃」的节制。
	if isJoinRejected(err) {
		t.Fatal("ErrJoinUnavailable 不应算作 join 被拒")
	}
	for _, raw := range []string{"join failed", "", "something else"} {
		err := joinFailureError(raw)
		if !errors.Is(err, ErrJoinFailed) {
			t.Fatalf("普通失败 %q 应映射为 ErrJoinFailed，实际 %v", raw, err)
		}
		if !strings.Contains(err.Error(), "已有另一个协助端") {
			t.Fatalf("普通失败文案应提示可能已有协助端在线，实际 %q", err.Error())
		}
	}
}
