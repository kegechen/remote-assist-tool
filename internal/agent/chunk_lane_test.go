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
	// 终止帧必须声明两条 lane 的终值：一条 lane 的后缀丢帧形不成空洞，只有说出来
	// 接收端才检得出。lane0 = 3（含 fin 自身），lane1 = 2。
	fin := got0[2]
	if len(fin.Lanes) != 2 || fin.Lanes[0] != 0 || fin.Lanes[1] != 1 {
		t.Fatalf("终止帧应声明用过的 lane [0 1]，实际 %v", fin.Lanes)
	}
	if len(fin.LaneEnds) != 2 || fin.LaneEnds[0] != 3 || fin.LaneEnds[1] != 2 {
		t.Fatalf("终止帧终值应为 [3 2]，实际 %v", fin.LaneEnds)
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
		s := &chunkSink{daemon: d, id: 22}

		if err := s.Send("desktop", []byte{0}); err != nil {
			t.Fatal(err)
		}
		if err := s.Send("desktop", []byte{1}); err != nil { // lane1 写失败，应退回主出口
			t.Fatalf("第二通道失败但主出口可用时发送不应失败: %v", err)
		}
		got := drainChunks(t, relay)
		// lane0 一帧 + 从第二通道回退过来的那帧。
		if len(got) != 2 {
			t.Fatalf("两帧都应经主出口送达，实际 %d 帧: %+v", len(got), got)
		}
		if got[1].Lane != 1 || got[1].Seq != 0 {
			t.Fatalf("回退帧必须保持 lane1 seq0，实际 lane%d seq%d", got[1].Lane, got[1].Seq)
		}
		// 必须先真的试过第二通道：若实现退化成「lane1 帧直接走主出口」，上面的断言
		// 依然成立，测不出「第二通道本来可用」这条前提被破坏。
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
	s := &chunkSink{daemon: d, id: 31}

	// 第 0 帧走 lane0（写失败，不换路）；第 1 帧走 lane1（写失败后回退主出口也失败）。
	if err := s.Send("desktop", []byte{0}); err == nil {
		t.Fatal("lane0 写失败必须返回错误")
	}
	err := s.Send("desktop", []byte{1})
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
