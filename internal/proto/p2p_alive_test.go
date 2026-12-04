package proto

import (
	"bytes"
	"encoding/json"
	"testing"
)

// p2p_alive 是注册请求与心跳里的可选字段：share 端用它向 relay 上报 P2P 直连隧道是否
// 存活，relay 据此维护会话的 P2P 租约。指针类型区分两种情况：nil（旧客户端，无上报能力，
// 字段不出现在线上 JSON 里）与「明确报告断开」（&false，字段显式序列化为 false）。
// relay 只对非 nil 的值记账——老客户端的心跳不带字段，绝不能被当成「报告断开」。

// nil 时序列化不出现 p2p_alive（旧线上格式不变）。
func TestP2PAliveOmittedWhenNil(t *testing.T) {
	for _, tc := range []struct {
		name string
		msg  interface{}
	}{
		{"RegisterRequest", &RegisterRequest{ClientID: "cli-1"}},
		{"Heartbeat", &Heartbeat{Timestamp: 1700000000}},
	} {
		data, err := json.Marshal(tc.msg)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if bytes.Contains(data, []byte("p2p_alive")) {
			t.Errorf("%s 为 nil 时不应出现 p2p_alive: %s", tc.name, data)
		}
	}
}

// 明确报告断开（&false）时必须出现 p2p_alive:false：relay 靠「字段存在」区分
// 「明确断开」与「无上报能力」，false 被 omitempty 吞掉会让断开信号丢失。
func TestP2PAlivePresentWhenExplicitlyFalse(t *testing.T) {
	f := false
	req, err := json.Marshal(&RegisterRequest{ClientID: "cli-1", P2PAlive: &f})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(req, []byte(`"p2p_alive":false`)) {
		t.Errorf("RegisterRequest 明确置 false 时应含 p2p_alive:false: %s", req)
	}
	hb, err := json.Marshal(&Heartbeat{Timestamp: 1700000000, P2PAlive: &f})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(hb, []byte(`"p2p_alive":false`)) {
		t.Errorf("Heartbeat 明确置 false 时应含 p2p_alive:false: %s", hb)
	}
}

// 置 true 时出现 p2p_alive。
func TestP2PAlivePresentWhenTrue(t *testing.T) {
	tru := true
	req, err := json.Marshal(&RegisterRequest{ClientID: "cli-1", P2PAlive: &tru})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(req, []byte(`"p2p_alive":true`)) {
		t.Errorf("RegisterRequest 置 true 时应含 p2p_alive: %s", req)
	}
	hb, err := json.Marshal(&Heartbeat{Timestamp: 1700000000, P2PAlive: &tru})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(hb, []byte(`"p2p_alive":true`)) {
		t.Errorf("Heartbeat 置 true 时应含 p2p_alive: %s", hb)
	}
}

// 解码：缺字段时 P2PAlive 为 nil（无上报能力）；显式 false 时为非 nil 的 false。
func TestP2PAliveDecodeDistinguishesMissingFromFalse(t *testing.T) {
	var absent Heartbeat
	if err := json.Unmarshal([]byte(`{"timestamp":1}`), &absent); err != nil {
		t.Fatal(err)
	}
	if absent.P2PAlive != nil {
		t.Fatalf("缺字段时应为 nil，得到 %v", *absent.P2PAlive)
	}
	var explicit Heartbeat
	if err := json.Unmarshal([]byte(`{"timestamp":1,"p2p_alive":false}`), &explicit); err != nil {
		t.Fatal(err)
	}
	if explicit.P2PAlive == nil || *explicit.P2PAlive {
		t.Fatalf("显式 false 应解码为非 nil 的 false，得到 %v", explicit.P2PAlive)
	}
}

// 旧版 relay 的结构体没有该字段：解码带 p2p_alive 的 payload 必须成功且忽略未知字段
// （DecodePayload 走 encoding/json 非严格解析），旧程序不会被新字段卡住。
func TestP2PAliveIgnoredByStructWithoutField(t *testing.T) {
	payload, err := json.Marshal(map[string]interface{}{
		"timestamp": 1700000000,
		"p2p_alive": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	msg := &Message{Type: MsgHeartbeat, Payload: payload}

	var legacy struct {
		Timestamp int64 `json:"timestamp"`
	}
	if err := DecodePayload(msg, &legacy); err != nil {
		t.Fatalf("旧结构体解码带 p2p_alive 的心跳不应报错: %v", err)
	}
	if legacy.Timestamp != 1700000000 {
		t.Fatalf("timestamp = %d，期望 1700000000", legacy.Timestamp)
	}
}
