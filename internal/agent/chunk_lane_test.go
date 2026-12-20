package agent

import (
	"errors"
	"strings"
	"testing"
	"time"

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

// TestChunkSinkDesktopStaysSingleLane 可靠流桌面视频不再跨 P2P/relay 双 lane 分流：
// 相邻 P 帧若经两条带宽/延迟不同的路径到达，GUI 重排超时跳帧会让浏览器参考链断裂花屏。
// 全部帧（含终止帧）必须走 lane 0 连续序号，lane 1 不出现，不留不必要终值声明。
func TestChunkSinkDesktopStaysSingleLane(t *testing.T) {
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
	if len(got1) != 0 {
		t.Fatalf("可靠流桌面帧不应分流到 lane1，实际收到 %d 帧", len(got1))
	}
	if len(got0) != 5 { // 4 数据帧 + fin
		t.Fatalf("lane0 应收到 5 帧，实际 %d: %+v", len(got0), got0)
	}
	for i, c := range got0 {
		if c.Lane != 0 || c.Seq != uint32(i) {
			t.Fatalf("lane0 第 %d 帧 = lane%d seq%d，应为 lane0 seq%d", i, c.Lane, c.Seq, i)
		}
	}
	fin := got0[4]
	if !fin.Fin || len(fin.Lanes) != 0 || len(fin.LaneEnds) != 0 {
		t.Fatalf("未用 lane1 时终止帧应保持旧形态，实际 %+v", fin)
	}
}

// TestChunkSinkFinishWithoutLane1KeepsOldShape 本次调用从没走过 lane1 时终止帧保持
// 旧形态：不声明终值，AAD 与老版本逐字节一致，不额外引入兼容面。
func TestChunkSinkFinishWithoutLane1KeepsOldShape(t *testing.T) {
	d, relay, _ := newLaneTestDaemon(t, proto.Session{StreamLanes: true})
	s := &chunkSink{daemon: d, id: 12}

	if err := s.Send("stdout", []byte("x")); err != nil { // 非桌面流，永远走 lane0
		t.Fatal(err)
	}
	if err := s.Finish(); err != nil {
		t.Fatal(err)
	}
	got := drainChunks(t, relay)
	fin := got[len(got)-1]
	if !fin.Fin {
		t.Fatalf("最后一帧应是终止帧，实际 %+v", fin)
	}
	if len(fin.Lanes) != 0 || len(fin.LaneEnds) != 0 {
		t.Fatalf("没走过 lane1 时不应声明终值，实际 %v %v", fin.Lanes, fin.LaneEnds)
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

// failingConn 模拟写失败的出口：记录调用次数，从不真正落帧。
type failingConn struct {
	in    chan *proto.Message
	calls int
}

func (c *failingConn) SendMessage(proto.MessageType, interface{}) error {
	c.calls++
	return errors.New("write failed")
}
func (c *failingConn) Recv() *proto.Message { return <-c.in }

// TestChunkSinkLane1FallsBackToMain 只有 lane 1 的帧允许换路重发：第二通道可能在两次
// 检查之间死掉，而这一帧是桌面流的真实画面，丢掉就是接收侧一个空洞。重发的帧 Lane
// 不变，接收端仍按原 lane 的序号记账。
//
// lane 0 的帧不换路：它上面跑的是 exec/pty 这类对顺序敏感、又没有重排层的流，跨连接
// 重发会让内容错位（见 sendLane 的注释）。
func TestChunkSinkLane1FallsBackToMain(t *testing.T) {
	t.Run("lane0 写失败不换路", func(t *testing.T) {
		main := &failingConn{in: make(chan *proto.Message, 1)}
		p2p := &fakeConn{in: make(chan *proto.Message, 1), out: make(chan *proto.Message, 64)}
		d := NewDaemon(NewRegistry(), main, proto.Session{StreamLanes: true})
		d.SetLane1(p2p)
		s := &chunkSink{daemon: d, id: 21}

		if err := s.Send("desktop", []byte{0}); err == nil { // 本该走 lane0 主出口
			t.Fatal("lane0 写失败应返回错误，而不是改走第二通道")
		}
		if got := drainChunks(t, p2p); len(got) != 0 {
			t.Fatalf("lane0 的帧不得被重发到第二通道，实际 %+v", got)
		}
	})

	t.Run("第二通道失败退回主出口", func(t *testing.T) {
		relay := &fakeConn{in: make(chan *proto.Message, 1), out: make(chan *proto.Message, 64)}
		p2p := &failingConn{in: make(chan *proto.Message, 1)}
		d := NewDaemon(NewRegistry(), relay, proto.Session{StreamLanes: true})
		d.SetLane1(p2p)

		// 可靠桌面流现已固定单路，不再产生 lane1 帧；这里直接驱动 sendLane 验证
		// 兼容期第二通道写失败的换路重发逻辑仍然安全。
		c := proto.StreamChunk{ID: 22, Seq: 0, Lane: 1, Stream: "desktop", Data: []byte{1}}
		if err := d.sendLane(1, proto.MsgToolStream, &c); err != nil {
			t.Fatalf("第二通道失败但主出口可用时发送不应失败: %v", err)
		}
		got := drainChunks(t, relay)
		if len(got) != 1 {
			t.Fatalf("回退帧应经主出口送达，实际 %d 帧: %+v", len(got), got)
		}
		if got[0].Lane != 1 || got[0].Seq != 0 {
			t.Fatalf("回退帧必须保持 lane1 seq0，实际 lane%d seq%d", got[0].Lane, got[0].Seq)
		}
		if p2p.calls != 1 {
			t.Fatalf("第二通道应先被尝试一次，实际 %d 次", p2p.calls)
		}
	})
}

// TestNoteLaneSwitchRateLimits 换路日志必须限流：lane1 死掉到 SetLane1(nil) 生效
// 之间，桌面流每帧都会换路成功，逐帧打日志会刷屏。同一条 lane 的同类错误在窗口内
// 只留一条；错误变了或换了 lane 才再打。
func TestNoteLaneSwitchRateLimits(t *testing.T) {
	d := NewDaemon(NewRegistry(), &fakeConn{in: make(chan *proto.Message, 1), out: make(chan *proto.Message, 1)}, proto.Session{})
	err := errors.New("p2p write timeout")
	d.noteLaneSwitch(1, err)
	d.switchMu.Lock()
	first := d.switchLogged[1]
	d.switchMu.Unlock()
	if first.msg != err.Error() {
		t.Fatalf("首条日志未记录: %+v", first)
	}

	// 窗口内同样的错误：不更新记录时间（也就不会再打一行）。
	d.noteLaneSwitch(1, err)
	d.switchMu.Lock()
	same := d.switchLogged[1]
	d.switchMu.Unlock()
	if !same.at.Equal(first.at) {
		t.Fatal("限流窗口内同类错误不应刷新记录，否则会退化成逐条打印")
	}

	// 把记录时间挪到窗口之外，同样的错误必须重新记录。
	d.switchMu.Lock()
	d.switchLogged[1] = laneSwitchNote{msg: first.msg, at: time.Now().Add(-2 * time.Minute)}
	d.switchMu.Unlock()
	d.noteLaneSwitch(1, err)
	d.switchMu.Lock()
	again := d.switchLogged[1]
	d.switchMu.Unlock()
	if !again.at.After(time.Now().Add(-time.Minute)) {
		t.Fatal("过了限流窗口后同类错误应重新记录")
	}

	// 错误内容变了：即使还在窗口内也应重新记录。
	d.noteLaneSwitch(1, errors.New("p2p closed"))
	d.switchMu.Lock()
	changed := d.switchLogged[1]
	d.switchMu.Unlock()
	if changed.msg != "p2p closed" {
		t.Fatalf("错误变化后应重新记录: %+v", changed)
	}
}

// TestSendLaneBothFailuresReturned lane1 帧换路到主出口后也失败时，两条出口的错误
// 都要留在返回值里——第二通道往往才是根因，只报主出口会把它吞掉。
func TestSendLaneBothFailuresReturned(t *testing.T) {
	main := &failingConn{in: make(chan *proto.Message, 1)}
	alt := &failingConn{in: make(chan *proto.Message, 1)}
	d := NewDaemon(NewRegistry(), main, proto.Session{StreamLanes: true})
	d.SetLane1(alt)
	c := proto.StreamChunk{ID: 31, Seq: 0, Lane: 1, Stream: "desktop", Data: []byte{1}}

	if err := d.sendLane(0, proto.MsgToolStream, &c); err == nil {
		t.Fatal("lane0 写失败必须返回错误")
	}
	err := d.sendLane(1, proto.MsgToolStream, &c)
	if err == nil {
		t.Fatal("两条出口都写失败时必须返回错误")
	}
	if !strings.Contains(err.Error(), "write failed") {
		t.Fatalf("错误信息应保留写失败原因，实际: %v", err)
	}
	if alt.calls != 1 {
		t.Fatalf("第二通道应被尝试一次，实际 %d 次", alt.calls)
	}
	if main.calls != 2 {
		t.Fatalf("主出口应被尝试两次（lane0 一次、回退一次），实际 %d 次", main.calls)
	}
}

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
