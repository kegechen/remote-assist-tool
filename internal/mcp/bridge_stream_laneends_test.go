package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/proto"
)

// TestBridgeUndeclaredLaneTailLossDetected 对端发过 lane1 的帧，却没有在 Fin 上声明
// lane1 的终值（旧版本、或 sawLane1 计算有误）。此时 lane1 的后缀丢帧只看空洞永远
// 发现不了——空洞只能由同 lane 更大 Seq 反推，后缀丢多少都形不成空洞。
//
// laneTailGapsLocked 必须遍历「实际收到过帧的 lane」而不是「已声明的 lane」：已经
// 确认用过的 lane 却没给出终值，说明无法确认它收全了，必须判不完整。否则这正是本
// 功能要消除的静默丢帧。
func TestBridgeUndeclaredLaneTailLossDetected(t *testing.T) {
	conn := &stubConn{sent: make(chan *proto.Message, 4)}
	br := NewBridge(conn, proto.Session{Key: laneKey, StreamLanes: true})

	go func() {
		req := <-conn.sent
		var r proto.ToolReq
		proto.DecodePayload(req, &r)
		// lane0 收齐 0、1；lane1 只收到 0，seq1 丢了。
		br.HandleInbound(sealLaneChunk(t, r.ID, 0, 0, "stdout", "a0"))
		br.HandleInbound(sealLaneChunk(t, r.ID, 1, 0, "stdout", "b0"))
		br.HandleInbound(sealLaneChunk(t, r.ID, 0, 1, "stdout", "a1"))
		// Fin 只声明 lane0，把 lane1 漏掉了。
		br.HandleInbound(sealLaneFinEnds(t, r.ID, 0, 2, []uint8{0}, []uint32{3}))
		br.HandleInbound(sealLaneResp(t, r.ID, `{"exit_code":0}`))
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := br.CallToolStream(ctx, "exec", json.RawMessage(`{"argv":["x"],"stream":true}`),
		func(string, []byte) {})
	if err == nil || !strings.Contains(err.Error(), "stream_incomplete") {
		t.Fatalf("lane1 用过却未声明终值时必须判不完整，实际: %v", err)
	}
}

// TestBridgeDeclaredLaneWithNoFramesDetected 声明里写了某条 lane 应有 N 帧，但那条
// lane 一帧都没到达。
//
// 这是**回归护栏**，不是 RED 用例：改动前的实现遍历「已声明的 lane」，对 lane1 会
// 用 lane(1) 创建出 next=0 的记录，同样算出缺 5 帧，新旧行为一致。加它是为了锁住
// 「改遍历方式之后这种情况仍被检出」——若只遍历实际收到的 lane 而不反向查声明，
// 这条就会静默通过，而那正是改动最容易踩的坑。
func TestBridgeDeclaredLaneWithNoFramesDetected(t *testing.T) {
	conn := &stubConn{sent: make(chan *proto.Message, 4)}
	br := NewBridge(conn, proto.Session{Key: laneKey, StreamLanes: true})

	go func() {
		req := <-conn.sent
		var r proto.ToolReq
		proto.DecodePayload(req, &r)
		// 只有 lane0 的帧；lane1 整条丢失。
		br.HandleInbound(sealLaneChunk(t, r.ID, 0, 0, "stdout", "a0"))
		br.HandleInbound(sealLaneChunk(t, r.ID, 0, 1, "stdout", "a1"))
		br.HandleInbound(sealLaneFinEnds(t, r.ID, 0, 2, []uint8{0, 1}, []uint32{3, 5}))
		// sealResp 固定用 streamKey，与本会话的 laneKey 不符，这里自行加封。
		wrapped, err := proto.AEADSealJSON(&laneKey, json.RawMessage(`{"exit_code":0}`),
			proto.ToolRespAAD(r.ID, true, "", ""))
		if err != nil {
			return
		}
		respMsg, err := proto.NewMessage(proto.MsgToolResp, &proto.ToolResp{
			ID: r.ID, OK: true, ResultJSON: wrapped,
		})
		if err != nil {
			return
		}
		br.HandleInbound(respMsg)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := br.CallToolStream(ctx, "exec", json.RawMessage(`{"argv":["x"],"stream":true}`),
		func(string, []byte) {})
	if err == nil || !strings.Contains(err.Error(), "stream_incomplete") {
		t.Fatalf("声明了 lane1 却零帧到达时必须判不完整，实际: %v", err)
	}
}

// TestBridgeIgnoresLaneEndsWithoutNegotiation 未协商多 lane 的会话里，Lanes/LaneEnds
// 不参与 AAD（走旧格式 StreamChunkAAD），是**未认证**的外层明文。无条件采信等于把
// 「整次调用是否成功」交给任何能改外层字段的一方——半可信 relay、中间人、对端 bug
// 都能把一次完整调用打成失败（fail-closed，不泄露数据，但可被用来使调用失败）。
//
// 未协商时 laneEnds 必须完全忽略，老语义保持：不看声明、只看空洞。
func TestBridgeIgnoresLaneEndsWithoutNegotiation(t *testing.T) {
	conn := &stubConn{sent: make(chan *proto.Message, 4)}
	br := NewBridge(conn, proto.Session{Key: laneKey}) // 未协商多 lane

	// goroutine 内不能调 t.Fatalf（vet 会报），错误经通道回传给主 goroutine。
	done := make(chan error, 1)
	go func() {
		req := <-conn.sent
		var r proto.ToolReq
		proto.DecodePayload(req, &r)
		// 旧格式 AAD 的正常两帧，走 lane0。
		for seq, txt := range []string{"a", "b"} {
			ct, err := proto.AEADSeal(&laneKey, []byte(txt),
				proto.StreamChunkAAD(r.ID, uint32(seq), "stdout", false))
			if err != nil {
				done <- err
				return
			}
			msg, err := proto.NewMessage(proto.MsgToolStream, &proto.StreamChunk{
				ID: r.ID, Seq: uint32(seq), Stream: "stdout", Data: ct,
			})
			if err != nil {
				done <- err
				return
			}
			br.HandleInbound(msg)
		}
		// Fin 带上伪造的终值声明：旧格式 AAD 不覆盖这两个字段，验签照样通过。
		finCT, err := proto.AEADSeal(&laneKey, nil, proto.StreamChunkAAD(r.ID, 2, "", true))
		if err != nil {
			done <- err
			return
		}
		finMsg, err := proto.NewMessage(proto.MsgToolStream, &proto.StreamChunk{
			ID: r.ID, Seq: 2, Fin: true, Data: finCT,
			Lanes: []uint8{0}, LaneEnds: []uint32{100}, // 恶意/畸变声明
		})
		if err != nil {
			done <- err
			return
		}
		br.HandleInbound(finMsg)
		// 响应也得用 laneKey 加封：sealResp 固定用 streamKey，与本会话的 key 不符。
		wrapped, err := proto.AEADSealJSON(&laneKey, json.RawMessage(`{"exit_code":0}`),
			proto.ToolRespAAD(r.ID, true, "", ""))
		if err != nil {
			done <- err
			return
		}
		respMsg, err := proto.NewMessage(proto.MsgToolResp, &proto.ToolResp{
			ID: r.ID, OK: true, ResultJSON: wrapped,
		})
		if err != nil {
			done <- err
			return
		}
		br.HandleInbound(respMsg)
		done <- nil
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := br.CallToolStream(ctx, "exec", json.RawMessage(`{"argv":["x"],"stream":true}`),
		func(string, []byte) {})
	if err != nil {
		t.Fatalf("未协商会话的未认证终值声明必须被忽略，实际把完整调用判成失败: %v", err)
	}
	if gerr := <-done; gerr != nil {
		t.Fatalf("构造帧时出错: %v", gerr)
	}
}
