package agent

import (
	"testing"

	"github.com/remote-assist/tool/internal/proto"
)

// newLaneTestDaemon 构造一个已协商多 lane 的 daemon：主出口 relay + 第二出口 p2p。
// 会话不带 key，流帧保持明文，断言只看 Lane/Seq，不牵扯加解密。
func newLaneTestDaemon(t *testing.T, sess proto.Session) (d *Daemon, relay, p2p *fakeConn) {
	t.Helper()
	relay = &fakeConn{in: make(chan *proto.Message, 1), out: make(chan *proto.Message, 64)}
	p2p = &fakeConn{in: make(chan *proto.Message, 1), out: make(chan *proto.Message, 64)}
	d = NewDaemon(NewRegistry(), relay, sess)
	return d, relay, p2p
}

func drainChunks(t *testing.T, c *fakeConn) []proto.StreamChunk {
	t.Helper()
	var out []proto.StreamChunk
	for {
		select {
		case msg := <-c.out:
			if msg.Type != proto.MsgToolStream {
				t.Fatalf("非流帧混进了通道: %s", msg.Type)
			}
			var c proto.StreamChunk
			if err := proto.DecodePayload(msg, &c); err != nil {
				t.Fatal(err)
			}
			out = append(out, c)
		default:
			return out
		}
	}
}

// TestChunkSinkSplitsDesktopAcrossLanes 桌面帧要在两条通道间交替，且每条 lane 的 Seq
// 各自从 0 连续递增——接收侧是按 lane 独立查空洞的，一条 lane 上混进另一条路的序号
// 会被误判成丢帧。终止帧固定走 lane 0，并接着 lane 0 的序列，保证它自己的丢失也可检出。
func TestChunkSinkSplitsDesktopAcrossLanes(t *testing.T) {
	d, relay, p2p := newLaneTestDaemon(t, proto.Session{StreamLanes: true})
	d.SetLane1(p2p)
	s := &chunkSink{daemon: d, id: 7}

	for i := 0; i < 4; i++ {
		if err := s.Send("desktop", []byte{byte(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Finish(); err != nil {
		t.Fatal(err)
	}

	got0 := drainChunks(t, relay)
	got1 := drainChunks(t, p2p)

	if len(got0) != 3 { // 帧0、帧2、fin
		t.Fatalf("lane0 应收到 3 帧，实际 %d: %+v", len(got0), got0)
	}
	if len(got1) != 2 { // 帧1、帧3
		t.Fatalf("lane1 应收到 2 帧，实际 %d: %+v", len(got1), got1)
	}
	for i, c := range got0 {
		if c.Lane != 0 || c.Seq != uint32(i) {
			t.Fatalf("lane0 第 %d 帧 = lane%d seq%d，应为 lane0 seq%d", i, c.Lane, c.Seq, i)
		}
	}
	for i, c := range got1 {
		if c.Lane != 1 || c.Seq != uint32(i) {
			t.Fatalf("lane1 第 %d 帧 = lane%d seq%d，应为 lane1 seq%d", i, c.Lane, c.Seq, i)
		}
	}
	if !got0[2].Fin || got0[2].Seq != 2 {
		t.Fatalf("终止帧应接在 lane0 的 seq2 上，实际 %+v", got0[2])
	}
}

// TestChunkSinkKeepsNonDesktopOnLaneZero exec/tail_log 的输出不分流：它们量小、突发，
// 拆两路只会增加重排成本并让排障看不出帧走了哪条路。
func TestChunkSinkKeepsNonDesktopOnLaneZero(t *testing.T) {
	d, relay, p2p := newLaneTestDaemon(t, proto.Session{StreamLanes: true})
	d.SetLane1(p2p)
	s := &chunkSink{daemon: d, id: 8}

	for i := 0; i < 3; i++ {
		if err := s.Send("stdout", []byte{byte(i)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Finish(); err != nil {
		t.Fatal(err)
	}

	got0 := drainChunks(t, relay)
	got1 := drainChunks(t, p2p)
	if len(got1) != 0 {
		t.Fatalf("非桌面流不应走 lane1，实际收到 %d 帧", len(got1))
	}
	if len(got0) != 4 {
		t.Fatalf("lane0 应收到 3 数据帧 + 1 终止帧，实际 %d", len(got0))
	}
	for i, c := range got0 {
		if c.Lane != 0 || c.Seq != uint32(i) {
			t.Fatalf("lane0 第 %d 帧 = lane%d seq%d，应为 lane0 seq%d", i, c.Lane, c.Seq, i)
		}
	}
}

// TestChunkSinkIgnoresLane1WhenItIsTheMainConn P2P 隧道刚建好、daemon 出口还没切过去
// 的那几秒，lane1 与主出口是同一条连接：分两路没有收益，必须退回单路。
func TestChunkSinkIgnoresLane1WhenItIsTheMainConn(t *testing.T) {
	d, relay, _ := newLaneTestDaemon(t, proto.Session{StreamLanes: true})
	d.SetLane1(relay) // 与主出口同一条连接
	s := &chunkSink{daemon: d, id: 11}

	for i := 0; i < 2; i++ {
		if err := s.Send("desktop", []byte{byte(i)}); err != nil {
			t.Fatal(err)
		}
	}
	got := drainChunks(t, relay)
	if len(got) != 2 {
		t.Fatalf("应收到 2 帧，实际 %d", len(got))
	}
	for i, c := range got {
		if c.Lane != 0 || c.Seq != uint32(i) {
			t.Fatalf("第 %d 帧 = lane%d seq%d，应全部走 lane0 且连续", i, c.Lane, c.Seq)
		}
	}
}

// TestChunkSinkWithoutNegotiationIgnoresLane1 第二通道就绪但会话没协商过多 lane 时，
// 帧必须全部留在 lane 0：老对端按旧格式算 AAD，收到非 0 Lane 会验签失败。
func TestChunkSinkWithoutNegotiationIgnoresLane1(t *testing.T) {
	d, relay, p2p := newLaneTestDaemon(t, proto.Session{})
	d.SetLane1(p2p)
	s := &chunkSink{daemon: d, id: 9}

	for i := 0; i < 4; i++ {
		if err := s.Send("desktop", []byte{byte(i)}); err != nil {
			t.Fatal(err)
		}
	}

	got0 := drainChunks(t, relay)
	got1 := drainChunks(t, p2p)
	if len(got1) != 0 {
		t.Fatalf("未协商多 lane 时不得使用 lane1，实际收到 %d 帧", len(got1))
	}
	for i, c := range got0 {
		if c.Lane != 0 || c.Seq != uint32(i) {
			t.Fatalf("第 %d 帧 = lane%d seq%d，应为 lane0 seq%d", i, c.Lane, c.Seq, i)
		}
	}
}
