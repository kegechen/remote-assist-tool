package proto

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"testing"
)

func testKey(t *testing.T) [32]byte {
	t.Helper()
	var k [32]byte
	if _, err := rand.Read(k[:]); err != nil {
		t.Fatal(err)
	}
	return k
}

func TestAEADAADMustMatch(t *testing.T) {
	key := testKey(t)
	plain := []byte(`{"path":"/etc/passwd"}`)
	ct, err := AEADSeal(&key, plain, ToolReqAAD(1, "read_file", 0))
	if err != nil {
		t.Fatal(err)
	}
	if out, err := AEADOpen(&key, ct, ToolReqAAD(1, "read_file", 0)); err != nil || !bytes.Equal(out, plain) {
		t.Fatalf("同 AAD 应能解开: out=%s err=%v", out, err)
	}
	// 换成别的工具名 —— 这正是「把 read_file 的 args 改挂到 write_file」的攻击。
	if _, err := AEADOpen(&key, ct, ToolReqAAD(1, "write_file", 0)); err == nil {
		t.Fatal("AAD 不一致却解开了")
	}
	if _, err := AEADOpen(&key, ct, nil); err == nil {
		t.Fatal("不带 AAD 却解开了")
	}
}

func TestAEADSealJSONAADMustMatch(t *testing.T) {
	key := testKey(t)
	wrapped, err := AEADSealJSON(&key, json.RawMessage(`{"ok":1}`), ToolRespAAD(7, true, "", ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AEADOpenJSON(&key, wrapped, ToolRespAAD(8, true, "", "")); err == nil {
		t.Fatal("换一个调用 ID 却解开了")
	}
	if _, err := AEADOpenJSON(&key, wrapped, ToolRespAAD(7, true, "", "")); err != nil {
		t.Fatalf("同 AAD 应能解开: %v", err)
	}
}

// TestAADDomainsAreDistinct 三个方向共用同一把 key，若标签不区分，请求的密文可以被
// 当作响应或流帧重放回去。
func TestAADDomainsAreDistinct(t *testing.T) {
	req := ToolReqAAD(1, "", 0)
	resp := ToolRespAAD(1, false, "", "")
	chunk := StreamChunkAAD(1, 0, "", false)
	if bytes.Equal(req, resp) || bytes.Equal(req, chunk) || bytes.Equal(resp, chunk) {
		t.Fatalf("三个方向的 AAD 出现重合: req=%x resp=%x chunk=%x", req, resp, chunk)
	}
}

// TestAADFieldsAreUnambiguous 长度前缀的意义：不加的话 tool="ab"+后续字段 "c" 会和
// tool="abc" 拼出同一串，绑定就形同虚设。
func TestAADFieldsAreUnambiguous(t *testing.T) {
	if bytes.Equal(ToolReqAAD(1, "ab", 0), ToolReqAAD(1, "abc", 0)) {
		t.Fatal("不同工具名产生了相同 AAD")
	}
	if bytes.Equal(StreamChunkAAD(1, 0, "stdout", false), StreamChunkAAD(1, 0, "stderr", false)) {
		t.Fatal("不同流别产生了相同 AAD")
	}
	if bytes.Equal(StreamChunkAAD(1, 0, "stdout", false), StreamChunkAAD(1, 1, "stdout", false)) {
		t.Fatal("不同 seq 产生了相同 AAD")
	}
	if bytes.Equal(ToolReqAAD(1, "exec", 1000), ToolReqAAD(1, "exec", 600000)) {
		t.Fatal("不同 deadline 产生了相同 AAD")
	}
}

// TestAADLaneIsBoundAndDistinct 多 lane 会话的 AAD 必须绑定 Lane，且与旧格式互不相等
// ——否则同一帧从 lane 1 改挂到 lane 0 会被当作另一条路的序号，绕开空洞检测。
func TestAADLaneIsBoundAndDistinct(t *testing.T) {
	base := StreamChunkAADLane(1, 0, "stdout", false, 0, nil, nil)
	if bytes.Equal(base, StreamChunkAADLane(1, 0, "stdout", false, 1, nil, nil)) {
		t.Fatal("不同 lane 产生了相同 AAD")
	}
	if bytes.Equal(base, StreamChunkAAD(1, 0, "stdout", false)) {
		t.Fatal("多 lane 与旧格式 AAD 出现重合")
	}
}

// TestToolProtocolVersionIsV2 v2 的几项变更（AAD / 强制密文 args / 抗重放）改变了线上
// 格式，必须由版本号承载，这样不匹配的两端在握手阶段就能谈出结论，而不是在每条请求上
// 收到 decrypt_failed。
//
// 互通性现在由版本协商负责（见 handshake.go），不再靠"两端编译期常量恰好相等"。
func TestToolProtocolVersionIsV3(t *testing.T) {
	if ToolProtocolVersion != "3" {
		t.Fatalf("ToolProtocolVersion = %q，期望 v3（v3 保留 v2 全部认证规则，新增数据报语义）", ToolProtocolVersion)
	}
	// v3 继承 v2 的全部认证强制项：AAD、强制封响应、终止帧、抗重放。
	v3 := Session{Key: [32]byte{1}, Version: ToolProtocolVersionV3}
	if v3.Legacy() || !v3.RequireSealedResp() || !v3.RequireStreamTerminator() || !v3.AntiReplay() {
		t.Fatal("v3 会话必须保留 v2 的全部认证强制项")
	}
	if v3.ReqAAD(1, "exec", 0) == nil || v3.StreamAAD(1, 0, "stdout", false, 0, nil, nil) == nil {
		t.Fatal("v3 会话必须产出 AAD")
	}
}

// TestDefaultMinProtoRefusesV1 锁定默认不降级到 v1。
//
// 这是整个兼容方案的安全支点：一旦默认值放宽到 v1，不可信的 relay 只要从 Hello 里删掉
// versions 字段，就能把两个 v2 端悄悄打回无 AAD、无抗重放的通道。兼容性由
// --min-proto=1 显式承担，不能靠改这个默认值来换。
//
// 断言的是"拒绝 v1"这个行为，而不是"等于 ToolProtocolVersion"这个恒等式 —— 后者会在
// 下次升版本时把 v3 默认拒绝 v2 一并锁成正确答案，理由见
// TestDefaultMinProtoIsLowestAuthenticatedVersion。
func TestDefaultMinProtoRefusesV1(t *testing.T) {
	if versionRank(DefaultMinProto) >= versionRank(ToolProtocolVersionV1) {
		t.Fatalf("DefaultMinProto = %q，默认不得接受 v1", DefaultMinProto)
	}
}

// 数据报 AAD 与旧语义各自独立：标签不同，任何字段变化都会改变 AAD。
func TestDeskDatagramAADDomainSeparated(t *testing.T) {
	a := DeskFrameAAD(7, 1, 100, 1, 32, 8)
	if bytes.Equal(a, StreamChunkAAD(7, 1, "desktop", false)) {
		t.Fatal("数据报 AAD 不得与流帧 AAD 重合")
	}
	if bytes.Equal(a, DeskReportAAD(7)) {
		t.Fatal("帧 AAD 不得与反馈报告 AAD 重合")
	}
	// 任一绑定字段变化都必须改变 AAD（防混帧/改结构）。
	variants := [][]byte{
		DeskFrameAAD(8, 1, 100, 1, 32, 8),
		DeskFrameAAD(7, 2, 100, 1, 32, 8),
		DeskFrameAAD(7, 1, 101, 1, 32, 8),
		DeskFrameAAD(7, 1, 100, 2, 32, 8),
		DeskFrameAAD(7, 1, 100, 1, 33, 8),
		DeskFrameAAD(7, 1, 100, 1, 32, 9),
	}
	for i, v := range variants {
		if bytes.Equal(a, v) {
			t.Errorf("variants[%d] 与基准 AAD 相同", i)
		}
	}
	if !bytes.Equal(DeskReportAAD(7), DeskReportAAD(7)) {
		t.Fatal("相同输入应产出相同 AAD")
	}
	if bytes.Equal(DeskReportAAD(7), DeskReportAAD(8)) {
		t.Fatal("不同调用 ID 的报告 AAD 应不同")
	}
}
