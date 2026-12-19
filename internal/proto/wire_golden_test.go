package proto

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// 线上格式金标准（wire format golden tests）。
//
// 本文件冻结的是**跨版本、跨进程**的线上契约：消息类型串、JSON 字段名、omitempty
// 行为、AAD 字节布局、能力集与固定哨兵串。它们一旦改动，新旧两端的互通就断了，
// 而这种断裂在单元测试里往往"能跑通"（两端都用同一个结构体），只在线上才暴露。
//
// 改动这些值之前必须先改设计文档 docs/design/specs/ 下对应的 spec，并同步把这里的
// 期望值一起改掉——测试变红就是提醒你"这是一次线上协议变更"，不是代码重构。

// TestMessageTypeLiterals 钉死全部消息类型串。它们出现在 Message.Type 里，是两端
// 分派的唯一依据；改一个字面量，旧对端所有该类型消息都会落进 default 分支。
func TestMessageTypeLiterals(t *testing.T) {
	want := map[MessageType]string{
		MsgRegisterRequest:   "register_request",
		MsgRegisterResponse:  "register_response",
		MsgJoinRequest:       "join_request",
		MsgJoinResponse:      "join_response",
		MsgTunnelData:        "tunnel_data",
		MsgHeartbeat:         "heartbeat",
		MsgError:             "error",
		MsgSessionReady:      "session_ready",
		MsgPeerAddrAdvertise: "peer_addr_advertise",
		MsgPeerAddrReady:     "peer_addr_ready",
		MsgP2PTestPacket:     "p2p_test_packet",
		MsgP2PConnected:      "p2p_connected",
		MsgToolHello:         "tool_hello",
		MsgToolHelloAck:      "tool_hello_ack",
		MsgToolReq:           "tool_req",
		MsgToolResp:          "tool_resp",
		MsgToolStream:        "tool_stream",
		MsgToolCancel:        "tool_cancel",
		MsgP2PResumeAck:      "p2p_resume_ack",
	}
	for got, wantStr := range want {
		if string(got) != wantStr {
			t.Errorf("消息类型变了: %q -> 期望 %q（线上协议变更，先改 spec）", string(got), wantStr)
		}
	}
	// 常量总数也要钉：新增类型意味着老 relay 会把它当未知消息断开，必须显式确认。
	if got, wantN := len(want), 19; got != wantN {
		t.Errorf("消息类型数量 %d，期望 %d；新增类型请同步本表并确认 relay 兼容性", got, wantN)
	}
}

// TestEnvelopeShape 钉死信封形态：只有 type 与 payload 两个字段，payload 为空时整个
// 字段消失（omitempty）。旧端靠这一点判断"没有载荷"。
func TestEnvelopeShape(t *testing.T) {
	b, err := json.Marshal(Message{Type: MsgHeartbeat})
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"type":"heartbeat"}` {
		t.Fatalf("空载荷信封应为 {\"type\":\"heartbeat\"}，实际 %s", b)
	}
	b, err = json.Marshal(Message{Type: MsgToolReq, Payload: json.RawMessage(`{"id":1}`)})
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"type":"tool_req","payload":{"id":1}}` {
		t.Fatalf("带载荷信封不符: %s", b)
	}
	// 反序列化：缺 payload 时 Must 为 nil，不得报错。
	var m Message
	if err := json.Unmarshal([]byte(`{"type":"heartbeat"}`), &m); err != nil {
		t.Fatal(err)
	}
	if m.Type != MsgHeartbeat || len(m.Payload) != 0 {
		t.Fatalf("解出 %q / payload=%q", m.Type, m.Payload)
	}
}

// TestToolReqFields 钉死 ToolReq 的线上字段名与 omitempty：args 必须总是出现
// （即便为 null），deadline_ms 总是出现。
func TestToolReqFields(t *testing.T) {
	b, _ := json.Marshal(ToolReq{ID: 7, Tool: "exec", ArgsJSON: nil, DeadlineMs: 0})
	s := string(b)
	for _, want := range []string{`"id":7`, `"tool":"exec"`, `"args":null`, `"deadline_ms":0`} {
		if !strings.Contains(s, want) {
			t.Errorf("ToolReq 缺少 %s: %s", want, s)
		}
	}
	// 反向：字段名必须能被解出来。
	var r ToolReq
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	if r.ID != 7 || r.Tool != "exec" || r.DeadlineMs != 0 {
		t.Fatalf("回环失败: %+v", r)
	}
}

// TestToolRespOmitEmpty 钉死 ToolResp 的空值省略：成功响应不得带上 error_*，
// 失败响应不得带上 result。
func TestToolRespOmitEmpty(t *testing.T) {
	ok, _ := json.Marshal(ToolResp{ID: 1, OK: true, ResultJSON: json.RawMessage(`{"a":1}`)})
	if strings.Contains(string(ok), "error_code") || strings.Contains(string(ok), "error_msg") {
		t.Errorf("成功响应不应含 error_*: %s", ok)
	}
	if !strings.Contains(string(ok), `"result":{"a":1}`) {
		t.Errorf("成功响应缺少 result: %s", ok)
	}
	bad, _ := json.Marshal(ToolResp{ID: 2, OK: false, ErrorCode: "E", ErrorMsg: "m"})
	if strings.Contains(string(bad), "result") {
		t.Errorf("失败响应不应含 result: %s", bad)
	}
	if !strings.Contains(string(bad), `"ok":false`) {
		t.Errorf("失败响应必须显式带 ok:false: %s", bad)
	}
}

// TestStreamChunkEncoding 钉死流帧的线上形态：Data 是 base64、Lanes（[]uint8）也是
// base64，LaneEnds（[]uint32）是数字数组。这是最容易在别的语言里写错的一处。
func TestStreamChunkEncoding(t *testing.T) {
	c := StreamChunk{
		ID: 3, Seq: 5, Lane: 0, Fin: true, Stream: "stdout",
		Data:     []byte("hi"),
		Lanes:    []uint8{0, 1},
		LaneEnds: []uint32{5, 4},
	}
	b, _ := json.Marshal(c)
	s := string(b)
	if !strings.Contains(s, `"data":"aGk="`) {
		t.Errorf("Data 应为 base64: %s", s)
	}
	if !strings.Contains(s, `"lanes":"AAE="`) {
		t.Errorf("Lanes 应为 base64（不是 [0,1]）: %s", s)
	}
	if !strings.Contains(s, `"lane_ends":[5,4]`) {
		t.Errorf("LaneEnds 应为数字数组: %s", s)
	}
	// Lane 为 0 时省略（旧对端不认这个字段）。
	noLane, _ := json.Marshal(StreamChunk{ID: 1, Seq: 0})
	if strings.Contains(string(noLane), "lane") {
		t.Errorf("Lane=0 时应省略（含 lanes/lane_ends）: %s", noLane)
	}
}

// TestHelloFields 钉死握手字段名：version / versions / capabilities / nonce_b64，
// 以及 ack 上的 accept / error_msg。
func TestHelloFields(t *testing.T) {
	b, _ := json.Marshal(Hello{Version: "2", Versions: []string{"2", "1"}, Capabilities: []string{"exec"}, NonceB64: "AA=="})
	for _, want := range []string{`"version":"2"`, `"versions":["2","1"]`, `"capabilities":["exec"]`, `"nonce_b64":"AA=="`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("Hello 缺少 %s: %s", want, b)
		}
	}
	ack, _ := json.Marshal(HelloAck{Version: "2", Accept: true})
	if strings.Contains(string(ack), "error_msg") {
		t.Errorf("成功 ack 不应带 error_msg: %s", ack)
	}
	fail, _ := json.Marshal(HelloAck{Version: "2", Accept: false, ErrorMsg: "nope"})
	if !strings.Contains(string(fail), `"accept":false`) || !strings.Contains(string(fail), `"error_msg":"nope"`) {
		t.Errorf("失败 ack 形态不符: %s", fail)
	}
}

// TestErrorCodeConstants 钉死有语义的错误码。它们跨进程传递，改了字符串旧端就认不出。
func TestErrorCodeConstants(t *testing.T) {
	want := map[string]string{
		ErrCodePeerDisconnected:    "PEER_DISCONNECTED",
		ErrCodePeerReconnected:     "PEER_RECONNECTED",
		ErrCodeClientIDConflict:    "CLIENT_ID_CONFLICT",
		ErrJoinSessionBusySameAddr: "session busy: same address",
		ErrCodeNodeDraining:        "NODE_DRAINING",
		ErrCodeNodeDisabled:        "NODE_DISABLED",
		ErrCodeOutdatedRelayLimit:  "OUTDATED_RELAY_LIMIT",
	}
	for got, wantStr := range want {
		if got != wantStr {
			t.Errorf("错误码变了: %q -> 期望 %q", got, wantStr)
		}
	}
}

// TestFixedSentinelStrings 钉死固定哨兵串：路径常量、协助阻塞文案、无认证码。
func TestFixedSentinelStrings(t *testing.T) {
	if P2PPathDirect != "direct" {
		t.Errorf("P2PPathDirect = %q", P2PPathDirect)
	}
	if P2PPathUDPRelay != "udp_relay" {
		t.Errorf("P2PPathUDPRelay = %q", P2PPathUDPRelay)
	}
	if NoAuthCode != "noauth" {
		t.Errorf("NoAuthCode = %q（变化会同时破坏 relay 查表与两端密钥派生）", NoAuthCode)
	}
	// 用户可见文案，relay 与客户端共用同一常量；改字等于改线上观感，需走设计流程。
	if BlockedMessage != "访问受限，请联系管理员。" {
		t.Errorf("BlockedMessage = %q", BlockedMessage)
	}
	if CapStreamLanes != "stream_lanes" {
		t.Errorf("CapStreamLanes = %q", CapStreamLanes)
	}
	if CapDeskCursor != "desk_cursor" {
		t.Errorf("CapDeskCursor = %q", CapDeskCursor)
	}
	if CapDeskCursorCache != "desk_cursor_cache" {
		t.Errorf("CapDeskCursorCache = %q", CapDeskCursorCache)
	}
	if CapDeskDatagram != "desk_datagram" {
		t.Errorf("CapDeskDatagram = %q", CapDeskDatagram)
	}
	if CapQuicDatagram != "quic_datagram" {
		t.Errorf("CapQuicDatagram = %q", CapQuicDatagram)
	}
	if RelayCapDgramFwd != "dgram_fwd" {
		t.Errorf("RelayCapDgramFwd = %q", RelayCapDgramFwd)
	}
}

// TestToolCapabilitiesSet 钉死能力集的内容与条数。多一条会让老对端多看到一个不认识
// 的串（无害），少一条则会让新对端误判能力缺失。
func TestToolCapabilitiesSet(t *testing.T) {
	got := ToolCapabilities()
	// desk_cursor 不在静态表里：它由持有前端页面的进程（GUI）经 REMOTE_FRONTEND_CAPS 显式
	// 追加，避免「新 cli + 旧页面」错配把旧页面打黑屏。见 TestToolCapabilitiesWithFrontendCaps。
	want := []string{
		"exec", "read_file", "write_file", "list_dir", "stat", "glob", "grep",
		"process_list", "process_kill", "tail_log", "screen_capture", "input",
		"list_windows", "focus_window",
		"pty_open", "pty_write", "pty_resize", "pty_close", "stream_lanes",
		"desk_datagram",
	}
	if len(got) != len(want) {
		t.Fatalf("能力集条数 %d，期望 %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("能力集第 %d 项 %q，期望 %q", i, got[i], want[i])
		}
	}
	// 返回的必须是副本：调用方改它不能污染全局。
	got[0] = "x"
	if ToolCapabilities()[0] != "exec" {
		t.Fatal("ToolCapabilities 返回了内部切片，调用方可改写全局能力集")
	}
}

// TestToolCapabilitiesWithFrontendCaps 钉死"前端页面能力必须显式声明"这条兼容性硬约束：
//   - 默认（不声明）的能力集里没有 desk_cursor —— 旧页面/命令行 help 行为一字不变；
//   - 显式声明 CapDeskCursor 后它出现在末尾；
//   - 声明的位去重，不重复追加已有的静态能力；
//   - 返回副本，调用方改它不影响调用方自己的入参或后续调用。
func TestToolCapabilitiesWithFrontendCaps(t *testing.T) {
	if HasCapability(ToolCapabilitiesWith(), CapDeskCursor) {
		t.Fatal("未声明前端页面能力时不应出现 desk_cursor")
	}
	with := ToolCapabilitiesWith(CapDeskCursor)
	if !HasCapability(with, CapDeskCursor) {
		t.Fatalf("声明后应含 desk_cursor，实际 %v", with)
	}
	if len(with) != len(ToolCapabilities())+1 {
		t.Fatalf("应只多出一条，实际多出 %d 条", len(with)-len(ToolCapabilities()))
	}
	// 重复声明不重复追加。
	dup := ToolCapabilitiesWith(CapDeskCursor, CapDeskCursor, CapStreamLanes)
	n := 0
	for _, c := range dup {
		if c == CapDeskCursor {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("desk_cursor 应只出现一次，实际 %d 次", n)
	}
	// 返回副本：改它不污染全局。
	with[0] = "x"
	if ToolCapabilities()[0] != "exec" {
		t.Fatal("ToolCapabilitiesWith 返回了内部切片")
	}
}

// TestAADVectors 冻结 AAD 的字节布局。AAD 不进网络，但两端各自构造它：一端多拼/少拼
// 一个字段，Open 就在**所有**请求上失败，而错误现象只是 "decrypt failed"，极难定位。
func TestAADVectors(t *testing.T) {
	// 期望 = 标签长度前缀 + 标签 + 各字段（u64 大端 / u32 大端 / 字符串长度前缀 4 字节 / bool 1 字节）。
	hexOf := func(b []byte) string { return fmt.Sprintf("%x", b) }

	// ToolReqAAD("req", id=1, tool="exec", deadline=1000)
	wantReq := "00000003" + "726571" + // tag "req"
		"0000000000000001" + // id
		"00000004" + "65786563" + // "exec"
		"000003e8" // 1000
	if got := hexOf(ToolReqAAD(1, "exec", 1000)); got != wantReq {
		t.Errorf("ToolReqAAD 布局变了\n got  %s\n want %s", got, wantReq)
	}

	// ToolRespAAD("resp", id=1, ok=true, "", "")：空串仍带 4 字节长度 0。
	wantResp := "00000004" + "72657370" + "0000000000000001" + "01" + "00000000" + "00000000"
	if got := hexOf(ToolRespAAD(1, true, "", "")); got != wantResp {
		t.Errorf("ToolRespAAD 布局变了\n got  %s\n want %s", got, wantResp)
	}

	// StreamChunkAAD("chunk", id=2, seq=1, stream="", fin=false)
	wantChunk := "00000005" + "6368756e6b" + "0000000000000002" + "00000001" + "00000000" + "00"
	if got := hexOf(StreamChunkAAD(2, 1, "", false)); got != wantChunk {
		t.Errorf("StreamChunkAAD 布局变了\n got  %s\n want %s", got, wantChunk)
	}

	// 多 lane 标签必须是 "chunkl"，与旧标签在任何取值下都不重合。
	lane := StreamChunkAADLane(2, 1, "", false, 0, nil, nil)
	if !strings.HasPrefix(hexOf(lane), "00000006"+"6368756e6b6c") {
		t.Errorf("StreamChunkAADLane 标签应为 \"chunkl\": %s", hexOf(lane))
	}
	if string(lane) == string(StreamChunkAAD(2, 1, "", false)) {
		t.Error("多 lane AAD 与旧 AAD 撞了")
	}
	// 空切片与 nil 必须拼出同一串（注释承诺的语义）。
	if hexOf(StreamChunkAADLane(2, 1, "", false, 1, []uint8{}, nil)) !=
		hexOf(StreamChunkAADLane(2, 1, "", false, 1, nil, []uint32{})) {
		t.Error("空切片与 nil 的 AAD 不一致")
	}
}

// TestStreamChunkAADBindsLane 改 lane 必须改变 AAD（防止中间人把帧改挂到另一条 lane）。
func TestStreamChunkAADBindsLane(t *testing.T) {
	a := StreamChunkAADLane(1, 1, "stdout", false, 0, nil, nil)
	b := StreamChunkAADLane(1, 1, "stdout", false, 1, nil, nil)
	if string(a) == string(b) {
		t.Fatal("lane 未进 AAD：改挂 lane 不会被发现")
	}
	// 改 lane 终值也必须改变 AAD。
	c := StreamChunkAADLane(1, 1, "stdout", true, 0, []uint8{0}, []uint32{1})
	d := StreamChunkAADLane(1, 1, "stdout", true, 0, []uint8{0}, []uint32{2})
	if string(c) == string(d) {
		t.Fatal("lane_ends 未进 AAD：篡改终值不会被发现")
	}
}
