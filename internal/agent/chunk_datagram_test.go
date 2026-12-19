package agent

import (
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/deskfec"
	"github.com/remote-assist/tool/internal/proto"
)

// fakeDgramSender 收集 SendDatagram 发出的数据报；err 非 nil 时全部返回它。
type fakeDgramSender struct {
	mu  sync.Mutex
	dgs [][]byte
	err error
}

func (f *fakeDgramSender) SendDatagram(p []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.dgs = append(f.dgs, append([]byte(nil), p...))
	return nil
}

func (f *fakeDgramSender) snapshot() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]byte(nil), f.dgs...)
}

// decodeDatagramFrames 把收到的数据报按 frameSeq 重组并经整帧 AEAD 解开，返回 seq→明文。
// 只用于断言，独立于被测的实现。
func decodeDatagramFrames(t *testing.T, key *[32]byte, callID uint64, dgs [][]byte) map[uint32][]byte {
	t.Helper()
	bySeq := map[uint32][][]byte{}
	for _, b := range dgs {
		h, ok := deskfec.ParseHeader(b)
		if !ok {
			t.Fatalf("发出的数据报头不合法: % x", b[:min(8, len(b))])
		}
		if h.CallID != callID {
			t.Fatalf("callID=%d 期望 %d", h.CallID, callID)
		}
		bySeq[h.FrameSeq] = append(bySeq[h.FrameSeq], b)
	}
	out := map[uint32][]byte{}
	for seq, shards := range bySeq {
		d := deskfec.NewDecoder()
		var done *deskfec.Completed
		for i, s := range shards {
			c, err := d.Feed(s, time.Now())
			if err != nil {
				t.Fatalf("seq=%d Feed %d: %v", seq, i, err)
			}
			if c != nil {
				done = c
			}
		}
		if done == nil {
			t.Fatalf("seq=%d 未凑齐", seq)
		}
		hdr := done.Header
		plain, err := proto.AEADOpen(key, done.Sealed, proto.DeskFrameAAD(hdr.CallID, hdr.FrameSeq, hdr.CipherLen, int(hdr.BlockCount), hdr.DataShards, hdr.ParityShards))
		if err != nil {
			t.Fatalf("seq=%d AEAD open: %v", seq, err)
		}
		out[seq] = plain
	}
	return out
}

func dgramTestSession() (proto.Session, [32]byte) {
	key := [32]byte{9, 8, 7}
	sess := proto.Session{Key: key, Version: proto.ToolProtocolVersionV3, DeskDatagram: true}
	return sess, key
}

// 桌面视频帧走数据报、不进可靠流：Finish 只剩一条 Seq=0 的 Fin；内容经 FEC/AEAD 还原一致。
func TestChunkSinkDesktopDatagramPath(t *testing.T) {
	sess, _ := dgramTestSession()
	d, relay, _ := newLaneTestDaemon(t, sess)
	sender := &fakeDgramSender{}
	d.SetDatagram(sender)
	s := &chunkSink{daemon: d, id: 7, dgramAllowed: true}

	f1 := append([]byte("RATF"), make([]byte, 3000)...)
	f2 := append([]byte("RATF"), make([]byte, 5000)...)
	f3 := append([]byte("RATF"), make([]byte, 1200)...)
	for i, f := range [][]byte{f1, f2, f3} {
		f[i+4] = byte(i + 1)
		if err := s.Send("desktop", f); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Finish(); err != nil {
		t.Fatal(err)
	}
	chunks := drainChunks(t, relay)
	if len(chunks) != 1 || !chunks[0].Fin || chunks[0].Seq != 0 {
		t.Fatalf("数据报路径下可靠流应只剩 Seq=0 的终止帧，实际 %+v", chunks)
	}
	frames := decodeDatagramFrames(t, &sess.Key, 7, sender.snapshot())
	if len(frames) != 3 {
		t.Fatalf("应收到 3 帧数据报，实际 %d", len(frames))
	}
	if string(frames[1]) != string(f1) || string(frames[2]) != string(f2) || string(frames[3]) != string(f3) {
		t.Fatal("数据报还原出的帧与发送不一致")
	}
	// 分片数应为每块 32+8=40 片（按块）。
	for seq, f := range map[uint32][]byte{1: f1, 2: f2, 3: f3} {
		cipherLen := len(f) + 24 + 16
		wantShards := deskfec.BlocksFor(cipherLen, deskfec.DefaultDataShards) * (deskfec.DefaultDataShards + deskfec.DefaultParityShards)
		got := 0
		for _, dg := range sender.snapshot() {
			if h, ok := deskfec.ParseHeader(dg); ok && h.FrameSeq == seq {
				got++
			}
		}
		if got != wantShards {
			t.Errorf("seq=%d 分片数=%d 期望 %d", seq, got, wantShards)
		}
	}
}

// 光标帧（RATC）永远走可靠流；datagram:false（dgramAllowed=false）时桌面帧也走可靠流。
func TestChunkSinkCursorAndDisabledDatagramStayReliable(t *testing.T) {
	sess, _ := dgramTestSession()
	d, relay, _ := newLaneTestDaemon(t, sess)
	sender := &fakeDgramSender{}
	d.SetDatagram(sender)
	s := &chunkSink{daemon: d, id: 8, dgramAllowed: true}
	cursor := []byte("RATC-0123456789")
	if err := s.Send("desktop", cursor); err != nil {
		t.Fatal(err)
	}
	// datagram 开关关闭（desktop_stream 的 datagram:false）。
	s2 := &chunkSink{daemon: d, id: 9, dgramAllowed: false}
	if err := s2.Send("desktop", []byte("RATF-frame")); err != nil {
		t.Fatal(err)
	}
	if err := s2.Finish(); err != nil {
		t.Fatal(err)
	}
	chunks := drainChunks(t, relay)
	var gotCursor, gotFrame bool
	for _, c := range chunks {
		if c.ID == 8 && c.Seq == 0 && !c.Fin && len(c.Data) > 0 {
			plain, err := proto.AEADOpen(&sess.Key, c.Data, sess.StreamAAD(8, 0, c.Stream, false, c.Lane, c.Lanes, c.LaneEnds))
			if err != nil || string(plain) != string(cursor) {
				t.Fatalf("光标帧应走可靠流且内容一致: err=%v plain=%q", err, plain)
			}
			gotCursor = true
		}
		if c.ID == 9 && c.Seq == 0 && !c.Fin {
			gotFrame = true
		}
	}
	if !gotCursor {
		t.Fatal("RATC 光标帧应走可靠流")
	}
	if !gotFrame {
		t.Fatal("dgramAllowed=false 时桌面帧应走可靠流")
	}
	if len(sender.snapshot()) != 0 {
		t.Fatalf("这两种情况都不应发数据报，实际发了 %d 条", len(sender.snapshot()))
	}
}

// 数据报发送失败：本次调用余下帧自动回退可靠流，且可靠流的 Seq 仍从 0 连续（接收侧不会
// 判空洞）。丢掉的帧由接收端等待下一关键帧/前端自愈处理。
func TestChunkSinkDatagramFailureFallsBackToReliable(t *testing.T) {
	sess, _ := dgramTestSession()
	d, relay, _ := newLaneTestDaemon(t, sess)
	sender := &fakeDgramSender{err: errors.New("datagram too large")}
	d.SetDatagram(sender)
	s := &chunkSink{daemon: d, id: 10, dgramAllowed: true}

	f1 := append([]byte("RATF"), make([]byte, 1500)...)
	f2 := append([]byte("RATF"), make([]byte, 1500)...)
	f3 := append([]byte("RATF"), make([]byte, 1500)...)
	f2[4], f3[4] = 2, 3
	if err := s.Send("desktop", f1); err != nil { // 进 pacer 后发送失败
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for !s.dgramErr.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !s.dgramErr.Load() {
		t.Fatal("发送失败后应置 dgramErr")
	}
	if err := s.Send("desktop", f2); err != nil { // 走可靠流 seq=0
		t.Fatal(err)
	}
	if err := s.Send("desktop", f3); err != nil { // 走可靠流 seq=1
		t.Fatal(err)
	}
	if err := s.Finish(); err != nil {
		t.Fatal(err)
	}
	chunks := drainChunks(t, relay)
	if len(chunks) != 3 {
		t.Fatalf("应回退可靠流发出 2 帧 + Fin，实际 %d: %+v", len(chunks), chunks)
	}
	for i, c := range chunks[:2] {
		if c.Seq != uint32(i) || c.Fin {
			t.Fatalf("第 %d 帧 Seq=%d fin=%v，应从 0 连续", i, c.Seq, c.Fin)
		}
		plain, err := proto.AEADOpen(&sess.Key, c.Data, sess.StreamAAD(10, c.Seq, c.Stream, false, c.Lane, c.Lanes, c.LaneEnds))
		if err != nil {
			t.Fatalf("可靠帧解密失败: %v", err)
		}
		want := f2
		if i == 1 {
			want = f3
		}
		if string(plain) != string(want) {
			t.Fatalf("回退帧内容不符 (i=%d)", i)
		}
	}
	if !chunks[2].Fin || chunks[2].Seq != 2 {
		t.Fatalf("终止帧应接 Seq=2，实际 %+v", chunks[2])
	}
}

// 会话未协商数据报（DeskDatagram=false）时不发数据报，全部走可靠流。
func TestChunkSinkNoDatagramWhenSessionDoesNotNegotiate(t *testing.T) {
	sess := proto.Session{Key: [32]byte{5}, Version: proto.ToolProtocolVersionV3, DeskDatagram: false}
	d, relay, _ := newLaneTestDaemon(t, sess)
	sender := &fakeDgramSender{}
	d.SetDatagram(sender)
	s := &chunkSink{daemon: d, id: 11, dgramAllowed: true}
	if err := s.Send("desktop", []byte("RATF-x")); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(); err != nil {
		t.Fatal(err)
	}
	chunks := drainChunks(t, relay)
	if len(chunks) != 2 || chunks[0].Fin || !chunks[1].Fin {
		t.Fatalf("应走可靠流（1 帧 + Fin），实际 %+v", chunks)
	}
	if len(sender.snapshot()) != 0 {
		t.Fatal("未协商数据报时不应发数据报")
	}
}

func TestRequestDisablesDatagram(t *testing.T) {
	cases := map[string]bool{
		`{}`:                       false,
		`{"stream":true}`:          false,
		`{"datagram":true}`:        false,
		`{"datagram":false}`:       true,
		`{"datagram":false,"x":1}`: true,
		`{"datagram":null}`:        false,
	}
	for raw, want := range cases {
		if got := requestDisablesDatagram(json.RawMessage(raw)); got != want {
			t.Errorf("requestDisablesDatagram(%s)=%v want %v", raw, got, want)
		}
	}
}
