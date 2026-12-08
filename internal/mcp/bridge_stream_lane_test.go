package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/proto"
)

// laneKey 多 lane 会话用的独立密钥，避免与 streamKey 的用例互相干扰。
var laneKey = [32]byte{9, 8, 7, 6, 5}

// sealLaneChunk 按多 lane 会话的 AAD（带 Lane）加封一帧。
func sealLaneChunk(t *testing.T, id uint64, lane uint8, seq uint32, stream, text string) *proto.Message {
	t.Helper()
	ct, err := proto.AEADSeal(&laneKey, []byte(text),
		proto.StreamChunkAADLane(id, seq, stream, false, lane, nil, nil))
	if err != nil {
		t.Fatalf("seal lane chunk: %v", err)
	}
	msg, err := proto.NewMessage(proto.MsgToolStream, &proto.StreamChunk{
		ID: id, Seq: seq, Lane: lane, Stream: stream, Data: ct,
	})
	if err != nil {
		t.Fatalf("new lane msg: %v", err)
	}
	return msg
}

func sealLaneFin(t *testing.T, id uint64, lane uint8, seq uint32) *proto.Message {
	t.Helper()
	ct, err := proto.AEADSeal(&laneKey, nil,
		proto.StreamChunkAADLane(id, seq, "", true, lane, nil, nil))
	if err != nil {
		t.Fatalf("seal lane fin: %v", err)
	}
	msg, err := proto.NewMessage(proto.MsgToolStream, &proto.StreamChunk{
		ID: id, Seq: seq, Lane: lane, Fin: true, Data: ct,
	})
	if err != nil {
		t.Fatalf("new lane fin: %v", err)
	}
	return msg
}

func sealLaneResp(t *testing.T, id uint64, result string) *proto.Message {
	t.Helper()
	wrapped, err := proto.AEADSealJSON(&laneKey, json.RawMessage(result),
		proto.ToolRespAAD(id, true, "", ""))
	if err != nil {
		t.Fatalf("seal lane resp: %v", err)
	}
	msg, err := proto.NewMessage(proto.MsgToolResp, &proto.ToolResp{
		ID: id, OK: true, ResultJSON: wrapped,
	})
	if err != nil {
		t.Fatalf("new lane resp msg: %v", err)
	}
	return msg
}

// TestBridgeStreamTwoLanesInterleaved 两条 lane 各自从 0 递增、到达顺序完全交错，
// 不能因「Seq 不连续」被误判成丢帧。这正是双路并行的常态，也是把 Seq 按 lane 分开
// 维护的原因。
func TestBridgeStreamTwoLanesInterleaved(t *testing.T) {
	conn := &stubConn{sent: make(chan *proto.Message, 4)}
	br := NewBridge(conn, proto.Session{Key: laneKey, StreamLanes: true})

	go func() {
		req := <-conn.sent
		var r proto.ToolReq
		proto.DecodePayload(req, &r)
		// 严格交错：lane0 seq0, lane1 seq0, lane0 seq1, lane1 seq1 ...
		br.HandleInbound(sealLaneChunk(t, r.ID, 0, 0, "stdout", "a0"))
		br.HandleInbound(sealLaneChunk(t, r.ID, 1, 0, "stdout", "b0"))
		br.HandleInbound(sealLaneChunk(t, r.ID, 0, 1, "stdout", "a1"))
		br.HandleInbound(sealLaneChunk(t, r.ID, 1, 1, "stdout", "b1"))
		// 终止帧只走一条 lane 即可：fin 是整次调用级信号。
		br.HandleInbound(sealLaneFin(t, r.ID, 0, 2))
		br.HandleInbound(sealLaneResp(t, r.ID, `{"exit_code":0}`))
	}()

	var got []string
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := br.CallToolStream(ctx, "exec", json.RawMessage(`{"argv":["x"],"stream":true}`),
		func(_ string, data []byte) { got = append(got, string(data)) })
	if err != nil {
		t.Fatalf("两 lane 正常交错不应报错: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("应收到 4 块，实际 %d: %v", len(got), got)
	}
}

// TestBridgeStreamLaneGapStillDetected 按 lane 分开排序不等于放弃检测：某条 lane 内部
// 真的漏了一帧，仍然必须判 stream_incomplete。
func TestBridgeStreamLaneGapStillDetected(t *testing.T) {
	conn := &stubConn{sent: make(chan *proto.Message, 4)}
	br := NewBridge(conn, proto.Session{Key: laneKey, StreamLanes: true})

	go func() {
		req := <-conn.sent
		var r proto.ToolReq
		proto.DecodePayload(req, &r)
		br.HandleInbound(sealLaneChunk(t, r.ID, 0, 0, "stdout", "a0"))
		br.HandleInbound(sealLaneChunk(t, r.ID, 1, 0, "stdout", "b0"))
		// lane0 的 seq1 被丢弃
		br.HandleInbound(sealLaneChunk(t, r.ID, 0, 2, "stdout", "a2"))
		br.HandleInbound(sealLaneFin(t, r.ID, 0, 3))
		br.HandleInbound(sealLaneResp(t, r.ID, `{"exit_code":0}`))
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := br.CallToolStream(ctx, "exec", json.RawMessage(`{"argv":["x"],"stream":true}`),
		func(string, []byte) {})
	if err == nil || !strings.Contains(err.Error(), "stream_incomplete") {
		t.Fatalf("lane 内丢帧仍须判不完整，实际: %v", err)
	}
}

// sealLaneFinEnds 造一条带「各 lane 终值声明」的终止帧，模拟新版 share 的 Finish。
func sealLaneFinEnds(t *testing.T, id uint64, lane uint8, seq uint32, lanes []uint8, ends []uint32) *proto.Message {
	t.Helper()
	ct, err := proto.AEADSeal(&laneKey, nil,
		proto.StreamChunkAADLane(id, seq, "", true, lane, lanes, ends))
	if err != nil {
		t.Fatalf("seal lane fin ends: %v", err)
	}
	msg, err := proto.NewMessage(proto.MsgToolStream, &proto.StreamChunk{
		ID: id, Seq: seq, Lane: lane, Fin: true, Data: ct, Lanes: lanes, LaneEnds: ends,
	})
	if err != nil {
		t.Fatalf("new lane fin ends: %v", err)
	}
	return msg
}

// TestBridgeStreamLaneTailLossDetected 一条 lane 的**后缀**丢帧：只看空洞永远发现不了
// ——空洞只能由同 lane 更大的 Seq 反推。终止帧声明各 lane 终值之后必须能检出。
// 这正是多 lane 最容易静默丢帧的路径：Fin 走 lane0，lane1 最后在途的那帧被丢掉。
func TestBridgeStreamLaneTailLossDetected(t *testing.T) {
	conn := &stubConn{sent: make(chan *proto.Message, 4)}
	br := NewBridge(conn, proto.Session{Key: laneKey, StreamLanes: true})

	go func() {
		req := <-conn.sent
		var r proto.ToolReq
		proto.DecodePayload(req, &r)
		br.HandleInbound(sealLaneChunk(t, r.ID, 0, 0, "stdout", "a0"))
		br.HandleInbound(sealLaneChunk(t, r.ID, 1, 0, "stdout", "b0"))
		// lane1 的 seq1 是最后一帧，丢了；Fin 走 lane0 说明 lane1 应有 seq0 和 seq1。
		br.HandleInbound(sealLaneChunk(t, r.ID, 0, 1, "stdout", "a1"))
		br.HandleInbound(sealLaneFinEnds(t, r.ID, 0, 2, []uint8{0, 1}, []uint32{3, 2}))
		br.HandleInbound(sealLaneResp(t, r.ID, `{"exit_code":0}`))
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := br.CallToolStream(ctx, "exec", json.RawMessage(`{"argv":["x"],"stream":true}`),
		func(string, []byte) {})
	if err == nil || !strings.Contains(err.Error(), "stream_incomplete") {
		t.Fatalf("lane1 后缀缺帧必须判不完整，实际: %v", err)
	}
}

// TestBridgeStreamLaneEndsComplete 声明了终值且确实收齐时必须判成功——别把正常流
// 误判成不完整（那是比静默丢帧更难查的假报警）。
func TestBridgeStreamLaneEndsComplete(t *testing.T) {
	conn := &stubConn{sent: make(chan *proto.Message, 4)}
	br := NewBridge(conn, proto.Session{Key: laneKey, StreamLanes: true})

	go func() {
		req := <-conn.sent
		var r proto.ToolReq
		proto.DecodePayload(req, &r)
		br.HandleInbound(sealLaneChunk(t, r.ID, 0, 0, "stdout", "a0"))
		br.HandleInbound(sealLaneChunk(t, r.ID, 1, 0, "stdout", "b0"))
		br.HandleInbound(sealLaneChunk(t, r.ID, 0, 1, "stdout", "a1"))
		br.HandleInbound(sealLaneChunk(t, r.ID, 1, 1, "stdout", "b1"))
		br.HandleInbound(sealLaneFinEnds(t, r.ID, 0, 2, []uint8{0, 1}, []uint32{3, 2}))
		br.HandleInbound(sealLaneResp(t, r.ID, `{"exit_code":0}`))
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := br.CallToolStream(ctx, "exec", json.RawMessage(`{"argv":["x"],"stream":true}`),
		func(string, []byte) {})
	if err != nil {
		t.Fatalf("收齐所有声明帧时应成功，实际: %v", err)
	}
}

// TestBridgeStreamRejectsLaneWithoutNegotiation 未协商多 lane 的会话收到非 0 Lane
// 必须直接丢弃：否则改一条外层明文就能把帧挪到一条空闲 lane，那条 lane 的 Seq 从 0
// 重新计数，空洞检测被绕开。
func TestBridgeStreamRejectsLaneWithoutNegotiation(t *testing.T) {
	conn := &stubConn{sent: make(chan *proto.Message, 4)}
	// StreamLanes=false 的会话：非 0 Lane 帧必须被拒。会话按旧格式 AAD 建，
	// 这样这里只考察「lane 过滤」本身，不与 AAD 格式混在一起。
	br := NewBridge(conn, proto.Session{Key: laneKey})

	go func() {
		req := <-conn.sent
		var r proto.ToolReq
		proto.DecodePayload(req, &r)
		// 旧格式（不带 Lane）的正常帧，用同一把 laneKey 加封
		okCT, _ := proto.AEADSeal(&laneKey, []byte("ok"), proto.StreamChunkAAD(r.ID, 0, "stdout", false))
		okMsg, _ := proto.NewMessage(proto.MsgToolStream, &proto.StreamChunk{ID: r.ID, Seq: 0, Stream: "stdout", Data: okCT})
		finCT, _ := proto.AEADSeal(&laneKey, nil, proto.StreamChunkAAD(r.ID, 1, "", true))
		finMsg, _ := proto.NewMessage(proto.MsgToolStream, &proto.StreamChunk{ID: r.ID, Seq: 1, Fin: true, Data: finCT})

		br.HandleInbound(sealLaneChunk(t, r.ID, 1, 0, "stdout", "evil"))
		br.HandleInbound(okMsg)
		br.HandleInbound(finMsg)
		br.HandleInbound(sealLaneResp(t, r.ID, `{"exit_code":0}`))
	}()

	var got []string
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := br.CallToolStream(ctx, "exec", json.RawMessage(`{"argv":["x"],"stream":true}`),
		func(_ string, data []byte) { got = append(got, string(data)) })
	if err != nil {
		t.Fatalf("应正常收尾: %v", err)
	}
	if len(got) != 1 || got[0] != "ok" {
		t.Fatalf("未协商多 lane 时只应收到 lane0 的 ok，实际 %v", got)
	}
}
