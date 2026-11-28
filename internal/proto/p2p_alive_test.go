package proto

import (
	"bytes"
	"encoding/json"
	"testing"
)

// p2p_alive 是注册请求与心跳里的可选布尔字段：share 端用它向 relay 上报 P2P 直连隧道是否
// 存活，relay 据此维护会话的 P2P 租约。字段为 false 时不得出现在线上 JSON 里，与旧版客户端
// 的编码保持一致。

// 不带该字段时序列化不出现 p2p_alive（旧线上格式不变）。
func TestP2PAliveOmittedWhenFalse(t *testing.T) {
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
			t.Errorf("%s 为 false 时不应出现 p2p_alive: %s", tc.name, data)
		}
	}
}

// 置 true 时出现 p2p_alive。
func TestP2PAlivePresentWhenTrue(t *testing.T) {
	req, err := json.Marshal(&RegisterRequest{ClientID: "cli-1", P2PAlive: true})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(req, []byte(`"p2p_alive":true`)) {
		t.Errorf("RegisterRequest 置 true 时应含 p2p_alive: %s", req)
	}
	hb, err := json.Marshal(&Heartbeat{Timestamp: 1700000000, P2PAlive: true})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(hb, []byte(`"p2p_alive":true`)) {
		t.Errorf("Heartbeat 置 true 时应含 p2p_alive: %s", hb)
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
