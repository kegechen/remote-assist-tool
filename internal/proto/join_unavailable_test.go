package proto

import "testing"

// 标记的线上取值是协议的一部分：relay 暂停新加入时对所有 JoinResponse 一律回这个原文，
// 客户端按原文识别，改一个字就是断协议（旧客户端会把它当成普通的 join 失败，提示去核对码）。
func TestJoinUnavailableMarkerValue(t *testing.T) {
	if ErrJoinUnavailable != "service unavailable" {
		t.Fatalf("暂停加入的标记 = %q，应为 \"service unavailable\"", ErrJoinUnavailable)
	}
}
