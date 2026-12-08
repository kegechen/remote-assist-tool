package mcp

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/proto"
)

// TestBridgeSkipsDuplicateChunk share 端出口写失败时会改走另一条连接重发同一帧
// （见 agent.Daemon.sendLane），UDP 重传也可能让「Write 报错但消息最终送达」发生。
// 重复帧不能再交付一次：桌面流另有 GUI 层按帧头 Seq 去重，exec/pty 没有——重复输出
// 就是用户看得见的多余内容。同时重复帧不能被算成新的空洞，否则一次重发就会把
// 完整的调用判成不完整。
func TestBridgeSkipsDuplicateChunk(t *testing.T) {
	conn := &stubConn{sent: make(chan *proto.Message, 4)}
	br := NewBridge(conn, proto.Session{Key: streamKey})

	go func() {
		req := <-conn.sent
		var r proto.ToolReq
		proto.DecodePayload(req, &r)
		br.HandleInbound(sealChunk(t, r.ID, 0, "stdout", "a"))
		br.HandleInbound(sealChunk(t, r.ID, 0, "stdout", "a")) // 同一帧重发
		br.HandleInbound(sealChunk(t, r.ID, 1, "stdout", "b"))
		br.HandleInbound(sealChunk(t, r.ID, 1, "stdout", "b")) // 再来一次
		br.HandleInbound(sealFin(t, r.ID, 2))
		br.HandleInbound(sealResp(t, r.ID, `{"exit_code":0}`))
	}()

	var mu sync.Mutex
	var got string
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := br.CallToolStream(ctx, "exec", json.RawMessage(`{"argv":["x"],"stream":true}`),
		func(_ string, data []byte) { mu.Lock(); got += string(data); mu.Unlock() })

	if err != nil {
		t.Fatalf("重复帧不应把完整调用判成失败: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if got != "ab" {
		t.Fatalf("重复帧被重复交付，输出=%q，期望 %q", got, "ab")
	}
}

// TestBridgeDamagedThenRetriedSucceeds 「第一份损坏、换路重发的第二份完好」：这一帧
// 其实已经送达，不能因为先前记过 damaged 就把好帧当重复丢掉，也不能让一次已补上的
// 损坏把整次调用判成失败。
func TestBridgeDamagedThenRetriedSucceeds(t *testing.T) {
	conn := &stubConn{sent: make(chan *proto.Message, 4)}
	br := NewBridge(conn, proto.Session{Key: streamKey})

	go func() {
		req := <-conn.sent
		var r proto.ToolReq
		proto.DecodePayload(req, &r)
		br.HandleInbound(sealChunk(t, r.ID, 0, "stdout", "a"))
		// seq=1 第一份：传输损坏，密文中间字节被改（Tag 校验失败）。
		damaged := sealChunk(t, r.ID, 1, "stdout", "b")
		var c proto.StreamChunk
		proto.DecodePayload(damaged, &c)
		c.Data[3] ^= 0xff
		broken, _ := proto.NewMessage(proto.MsgToolStream, &c)
		br.HandleInbound(broken)
		// seq=1 第二份：完好。
		br.HandleInbound(sealChunk(t, r.ID, 1, "stdout", "b"))
		br.HandleInbound(sealFin(t, r.ID, 2))
		br.HandleInbound(sealResp(t, r.ID, `{"exit_code":0}`))
	}()

	var mu sync.Mutex
	var got string
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := br.CallToolStream(ctx, "exec", json.RawMessage(`{"argv":["x"],"stream":true}`),
		func(_ string, data []byte) { mu.Lock(); got += string(data); mu.Unlock() })

	if err != nil {
		t.Fatalf("损坏帧已由重发补上，不应判失败: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if got != "ab" {
		t.Fatalf("输出=%q，期望 %q", got, "ab")
	}
}

// corrupt 复制一条流帧并翻转密文里一个字节，模拟传输损坏（Tag 校验失败）。
func corrupt(t *testing.T, msg *proto.Message) *proto.Message {
	t.Helper()
	var c proto.StreamChunk
	if err := proto.DecodePayload(msg, &c); err != nil {
		t.Fatalf("decode: %v", err)
	}
	c.Data[3] ^= 0xff
	out, err := proto.NewMessage(proto.MsgToolStream, &c)
	if err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	return out
}

// TestBridgeGoodThenDamagedCopySucceeds 好副本先到并已交付，同一帧的坏副本随后才到：
// 不能把那笔损坏记上去——输出其实完整无误，记了就会把一次正常调用判成失败。
// 换路重发时两条连接各送一份、其中备份那份在 UDP 隧道上被改坏，正是这个顺序。
func TestBridgeGoodThenDamagedCopySucceeds(t *testing.T) {
	conn := &stubConn{sent: make(chan *proto.Message, 4)}
	br := NewBridge(conn, proto.Session{Key: streamKey})

	go func() {
		req := <-conn.sent
		var r proto.ToolReq
		proto.DecodePayload(req, &r)
		br.HandleInbound(sealChunk(t, r.ID, 0, "stdout", "a"))
		good := sealChunk(t, r.ID, 1, "stdout", "b")
		br.HandleInbound(good)
		br.HandleInbound(corrupt(t, good)) // 同一帧的坏副本迟到
		br.HandleInbound(sealFin(t, r.ID, 2))
		br.HandleInbound(sealResp(t, r.ID, `{"exit_code":0}`))
	}()

	var mu sync.Mutex
	var got string
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := br.CallToolStream(ctx, "exec", json.RawMessage(`{"argv":["x"],"stream":true}`),
		func(_ string, data []byte) { mu.Lock(); got += string(data); mu.Unlock() })

	if err != nil {
		t.Fatalf("已交付帧的坏副本不应把调用判失败: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if got != "ab" {
		t.Fatalf("输出=%q，期望 %q", got, "ab")
	}
}

// TestBridgeDamagedThenGoodConcurrent 同一帧的好、坏副本从两条读循环并发到达：
// 「到达记账」与「损坏账」必须在同一临界区里完成，否则对不上账——好副本被当重复
// 丢掉、坏账却留下了。用 -race 反复跑这条用例才有意义。
func TestBridgeDamagedThenGoodConcurrent(t *testing.T) {
	for i := 0; i < 50; i++ {
		conn := &stubConn{sent: make(chan *proto.Message, 4)}
		br := NewBridge(conn, proto.Session{Key: streamKey})

		go func() {
			req := <-conn.sent
			var r proto.ToolReq
			proto.DecodePayload(req, &r)
			br.HandleInbound(sealChunk(t, r.ID, 0, "stdout", "a"))
			good := sealChunk(t, r.ID, 1, "stdout", "b")
			bad := corrupt(t, good)
			start := make(chan struct{})
			done := make(chan struct{}, 2)
			go func() { <-start; br.HandleInbound(bad); done <- struct{}{} }()
			go func() { <-start; br.HandleInbound(good); done <- struct{}{} }()
			close(start)
			<-done
			<-done
			br.HandleInbound(sealFin(t, r.ID, 2))
			br.HandleInbound(sealResp(t, r.ID, `{"exit_code":0}`))
		}()

		var mu sync.Mutex
		var got string
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := br.CallToolStream(ctx, "exec", json.RawMessage(`{"argv":["x"],"stream":true}`),
			func(_ string, data []byte) { mu.Lock(); got += string(data); mu.Unlock() })
		cancel()

		mu.Lock()
		if err != nil || got != "ab" {
			mu.Unlock()
			t.Fatalf("第 %d 轮：err=%v 输出=%q，期望成功且为 %q", i, err, got, "ab")
		}
		mu.Unlock()
	}
}

// TestBridgeSkipsDuplicateChunkMultiLane 多 lane 下每个 lane 独立判重：
// 两条路各自的序号都从 0 起，不能因为 lane1 的 seq0 与 lane0 的 seq0 相同就当成重复。
func TestBridgeSkipsDuplicateChunkMultiLane(t *testing.T) {
	conn := &stubConn{sent: make(chan *proto.Message, 4)}
	br := NewBridge(conn, proto.Session{Key: laneKey, StreamLanes: true})

	go func() {
		req := <-conn.sent
		var r proto.ToolReq
		proto.DecodePayload(req, &r)
		br.HandleInbound(sealLaneChunk(t, r.ID, 0, 0, "stdout", "a"))
		br.HandleInbound(sealLaneChunk(t, r.ID, 1, 0, "stdout", "b")) // 同 seq、不同 lane
		br.HandleInbound(sealLaneChunk(t, r.ID, 0, 0, "stdout", "a")) // 真重复
		br.HandleInbound(sealLaneChunk(t, r.ID, 1, 0, "stdout", "b")) // 真重复
		br.HandleInbound(sealLaneFin(t, r.ID, 0, 1))
		br.HandleInbound(sealLaneResp(t, r.ID, `{"exit_code":0}`))
	}()

	var mu sync.Mutex
	var got string
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := br.CallToolStream(ctx, "exec", json.RawMessage(`{"argv":["x"],"stream":true}`),
		func(_ string, data []byte) { mu.Lock(); got += string(data); mu.Unlock() })

	if err != nil {
		t.Fatalf("多 lane 重复帧不应影响完整性: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if got != "ab" {
		t.Fatalf("输出=%q，期望 %q", got, "ab")
	}
}

// TestBridgeDeliversLateGapFillOnce 迟到帧补上先前登记的空洞时必须交付（它是新内容），
// 而不是被当成「重复」丢掉 —— 两者在 observe 里都满足 seq < next，判据只能看空洞表。
func TestBridgeDeliversLateGapFillOnce(t *testing.T) {
	conn := &stubConn{sent: make(chan *proto.Message, 4)}
	br := NewBridge(conn, proto.Session{Key: streamKey})

	go func() {
		req := <-conn.sent
		var r proto.ToolReq
		proto.DecodePayload(req, &r)
		br.HandleInbound(sealChunk(t, r.ID, 1, "stdout", "b")) // 0 还没到，先记空洞
		br.HandleInbound(sealChunk(t, r.ID, 0, "stdout", "a")) // 迟到补洞：是新内容
		br.HandleInbound(sealChunk(t, r.ID, 0, "stdout", "a")) // 再重发：真重复
		br.HandleInbound(sealFin(t, r.ID, 2))
		br.HandleInbound(sealResp(t, r.ID, `{"exit_code":0}`))
	}()

	var mu sync.Mutex
	var got string
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := br.CallToolStream(ctx, "exec", json.RawMessage(`{"argv":["x"],"stream":true}`),
		func(_ string, data []byte) { mu.Lock(); got += string(data); mu.Unlock() })

	if err != nil {
		t.Fatalf("迟到帧补齐后调用应完整: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if got != "ba" {
		t.Fatalf("迟到补洞帧应交付且只交付一次，输出=%q，期望 %q", got, "ba")
	}
}
