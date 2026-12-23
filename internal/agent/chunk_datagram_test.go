package agent

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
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
		// 每帧被 pacer 取走后再发下一帧：真实推流按帧间隔到达，测试连发 3 帧会超过
		// 队列深度 2，最旧帧按设计（保最新低延迟）丢弃；这样写也对慢 CI 调度稳定。
		deadline := time.Now().Add(2 * time.Second)
		for len(s.dgramCh) > 0 {
			if time.Now().After(deadline) {
				t.Fatal("pacer 未取走数据报帧")
			}
			time.Sleep(time.Millisecond)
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
	// 分片数按密文长度自适应（data 片取实际所需，parity 按比例缩放），不再固定 32+8。
	for seq, f := range map[uint32][]byte{1: f1, 2: f2, 3: f3} {
		cipherLen := len(f) + 24 + 16
		k, m := datagramShardParams(cipherLen, deskfec.DefaultParityShards)
		wantShards := deskfec.BlocksFor(cipherLen, k) * (k + m)
		got := 0
		for _, dg := range sender.snapshot() {
			if h, ok := deskfec.ParseHeader(dg); ok && h.FrameSeq == seq {
				got++
			}
		}
		if got != wantShards {
			t.Errorf("seq=%d 分片数=%d 期望 %d (k=%d m=%d)", seq, got, wantShards, k, m)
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

// 数据报反馈：坏帧率高时自适应调高 FEC 校验片数，连续干净窗口回落；Stalled 让本次调用
// 余下帧切回可靠流；DatagramStats 暴露近期坏帧率供 ABR 降档。
func TestChunkSinkAdaptiveFECAndStalled(t *testing.T) {
	sess, _ := dgramTestSession()
	d, relay, _ := newLaneTestDaemon(t, sess)
	sender := &fakeDgramSender{}
	d.SetDatagram(sender)
	s := &chunkSink{daemon: d, id: 20, dgramAllowed: true}

	paritySeen := func() int {
		t.Helper()
		snapshot := sender.snapshot()
		if len(snapshot) == 0 {
			t.Fatal("没有发出数据报")
		}
		// 取最新一帧的第一个分片的头。
		last := snapshot[len(snapshot)-1]
		h, ok := deskfec.ParseHeader(last)
		if !ok {
			t.Fatal("分片头不合法")
		}
		return h.ParityShards
	}
	// 3960B 载荷 → 密文 4000B → k=4 片；校验片按 desiredParity 比例缩放（8/32→1）。
	if err := s.Send("desktop", append([]byte("RATF"), make([]byte, 3956)...)); err != nil {
		t.Fatal(err)
	}
	waitSent := func(n int) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for len(sender.snapshot()) < n && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
	}
	// 等这一帧全部发完（4+1=5 片），后面清除时 pacer 才空闲。
	waitSent(5)
	if got := paritySeen(); got != 1 {
		t.Fatalf("默认 FEC 校验片数(k=4)=%d 期望 1", got)
	}
	if st := s.DatagramStats(); st.Active {
		t.Fatalf("尚未收到反馈不应 Active: %+v", st)
	}

	// 反馈：10 帧里 2 帧坏（20%）→ 校验片升到 16；LossPct EWMA=8%。
	s.applyDeskReport(proto.DeskReportBody{FramesOK: 8, FramesBad: 2})
	if got := int(s.dgramParity.Load()); got != 16 {
		t.Fatalf("20%% 坏帧后校验片=%d 期望 16", got)
	}
	if st := s.DatagramStats(); !st.Active || st.LossPct < 7 || st.LossPct > 9 {
		t.Fatalf("DatagramStats 不符: %+v", st)
	}
	// 紧接着再来一轮 42% 坏帧 → 校验片升到 24。
	s.applyDeskReport(proto.DeskReportBody{FramesOK: 18, FramesBad: 12})
	if got := int(s.dgramParity.Load()); got != 24 {
		t.Fatalf("40%% 坏帧后校验片=%d 期望 24", got)
	}
	// 连续 4 个干净窗口 → 校验片回落 (24 -> 12)。
	ok, bad := uint32(18), uint32(12)
	for i := 0; i < 4; i++ {
		ok += 10
		s.applyDeskReport(proto.DeskReportBody{FramesOK: ok, FramesBad: bad})
		if i < 3 {
			if int(s.dgramParity.Load()) != 24 {
				t.Fatalf("干净窗口不足不应回落: %d", s.dgramParity.Load())
			}
		}
	}
	if got := int(s.dgramParity.Load()); got != 12 {
		t.Fatalf("4 个干净窗口后校验片=%d 期望 12", got)
	}
	// 发一帧确认实际分片用了新校验片数。
	sender.mu.Lock()
	sender.dgs = nil
	sender.mu.Unlock()
	if err := s.Send("desktop", append([]byte("RATF"), make([]byte, 3956)...)); err != nil {
		t.Fatal(err)
	}
	waitSent(1)
	// desiredParity=12/32，k=4 → ceil(4*12/32)=2 片。
	if got := paritySeen(); got != 2 {
		t.Fatalf("降 FEC 后新帧校验片=%d 期望 2", got)
	}

	// 对端报告 stalled：置 dgramOff，下一次 Send 走可靠流。
	s.applyDeskReport(proto.DeskReportBody{FramesOK: ok + 10, FramesBad: bad, Stalled: true})
	if st := s.DatagramStats(); !st.Stalled || st.Active {
		t.Fatalf("stalled 后 Stats 不符: %+v", st)
	}
	if err := s.Send("desktop", []byte("RATF-after-stall")); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(); err != nil {
		t.Fatal(err)
	}
	chunks := drainChunks(t, relay)
	if len(chunks) != 2 || chunks[0].Fin || !chunks[1].Fin {
		t.Fatalf("stalled 后应走可靠流（1 帧 + Fin），实际 %+v", chunks)
	}
}

// Daemon 收到 help 的 MsgDeskReport：AEAD 验真（AAD 绑调用 ID）后交给对应 chunkSink；
// 伪造/未知调用/坏体静默丢弃。
func TestDaemonRoutesDeskReport(t *testing.T) {
	sess, key := dgramTestSession()
	conn := &fakeConn{in: make(chan *proto.Message, 1), out: make(chan *proto.Message, 16)}
	d := NewDaemon(NewRegistry(), conn, sess)
	sink := &chunkSink{daemon: d, id: 77, dgramAllowed: true}
	d.reportSinks.Store(uint64(77), sink)

	seal := func(b proto.DeskReportBody) *proto.Message {
		raw, _ := json.Marshal(b)
		ct, err := proto.AEADSeal(&sess.Key, raw, proto.DeskReportAAD(77))
		if err != nil {
			t.Fatal(err)
		}
		msg, _ := proto.NewMessage(proto.MsgDeskReport, &proto.DeskReport{ID: 77, Body: ct})
		return msg
	}
	// 未知调用（ID=78）与坏密文：不生效。
	bad, _ := proto.NewMessage(proto.MsgDeskReport, &proto.DeskReport{ID: 77, Body: []byte("garbage")})
	unknownMsg, _ := proto.NewMessage(proto.MsgDeskReport, &proto.DeskReport{ID: 78, Body: nil})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.RunLoop(ctx)
	d.Inject(bad)
	d.Inject(unknownMsg)
	d.Inject(seal(proto.DeskReportBody{FramesOK: 10, FramesBad: 0}))
	deadline := time.Now().Add(2 * time.Second)
	for !sink.DatagramStats().Active && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !sink.DatagramStats().Active {
		t.Fatal("良构报告未被路由到 sinks")
	}
	// 带 stalled 的报告：dgramOff 置位。
	d.Inject(seal(proto.DeskReportBody{FramesOK: 10, FramesBad: 0, Stalled: true}))
	deadline = time.Now().Add(2 * time.Second)
	for !sink.dgramOff.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !sink.dgramOff.Load() {
		t.Fatal("stalled 报告未生效")
	}
	_ = key
}

// 数据报连续 3 个反馈窗口坏帧率 ≥50%：FEC/ABR 已经救不回来，置 Fallback 停止数据报，
// 本次调用余下帧走可靠流（desktop_stream 据 Fallback 把帧率收到 30）。
func TestChunkSinkHighLossFallsBackToReliable(t *testing.T) {
	sess, _ := dgramTestSession()
	d, relay, _ := newLaneTestDaemon(t, sess)
	sender := &fakeDgramSender{}
	d.SetDatagram(sender)
	s := &chunkSink{daemon: d, id: 31, dgramAllowed: true}

	if err := s.Send("desktop", append([]byte("RATF"), make([]byte, 900)...)); err != nil {
		t.Fatal(err)
	}
	// 等 pacer 发出第一帧（dgramWasActive 置位）。
	deadline := time.Now().Add(2 * time.Second)
	for !s.dgramWasActive.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !s.dgramWasActive.Load() {
		t.Fatal("首帧未走数据报")
	}
	// 三个窗口各 10 帧里 6 帧坏（60% ≥ 50%）。
	ok, bad := uint32(0), uint32(0)
	for i := 0; i < 3; i++ {
		ok += 4
		bad += 6
		s.applyDeskReport(proto.DeskReportBody{FramesOK: ok, FramesBad: bad})
	}
	if st := s.DatagramStats(); !st.Fallback || st.Active {
		t.Fatalf("连续高坏帧率应回退可靠流: %+v", st)
	}
	// 之后发帧必须落到可靠流。
	if err := s.Send("desktop", []byte("RATF-reliable")); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(); err != nil {
		t.Fatal(err)
	}
	chunks := drainChunks(t, relay)
	found := false
	for _, c := range chunks {
		if !c.Fin && len(c.Data) > 0 && c.Seq == 0 {
			found = true
		}
	}
	if !found {
		t.Fatalf("回退后帧应走可靠流，实际块: %+v", chunks)
	}
}

// datagramShardParams 小帧不再固定 32+8 片（每帧至少 40×1028B≈41KB 的恒定开销），
// data 片按实际密文长度取，parity 按反馈比例缩放且至少 1 片。
func TestDatagramShardParamsAdaptive(t *testing.T) {
	cases := []struct {
		cipherLen, desired, wantK, wantM int
	}{
		{76, 8, 1, 1},     // 36B 心跳级小帧
		{1000, 8, 1, 1},   // 1 片
		{1001, 8, 2, 1},   // 2 片 → ceil(16/32)=1
		{4000, 8, 4, 1},   // 4 → 1
		{4000, 16, 4, 2},  // 4*16/32=2
		{4000, 24, 4, 3},  // 4*24/32=3
		{16000, 8, 16, 4}, // 16 → 4
		{32000, 8, 32, 8}, // 满 32 片 → 8（与原默认一致）
		{64000, 8, 32, 8}, // 大帧仍按 32 数据片分多块
	}
	for _, c := range cases {
		k, m := datagramShardParams(c.cipherLen, c.desired)
		if k != c.wantK || m != c.wantM {
			t.Errorf("datagramShardParams(%d,%d)=(%d,%d) want (%d,%d)", c.cipherLen, c.desired, k, m, c.wantK, c.wantM)
		}
	}
	if k, m := datagramShardParams(200, 0); k != 1 || m != 1 {
		t.Errorf("desiredParity<=0 应用默认并按比例缩放，实际 k=%d m=%d", k, m)
	}
}

// 36B 无载荷保活心跳固定走可靠流：不占数据报 frameSeq（丢了不会制造缺帧假象），也不浪费 FEC。
func TestChunkSinkHeartbeatStaysReliable(t *testing.T) {
	sess, _ := dgramTestSession()
	d, relay, _ := newLaneTestDaemon(t, sess)
	sender := &fakeDgramSender{}
	d.SetDatagram(sender)
	s := &chunkSink{daemon: d, id: 41, dgramAllowed: true}
	hb := append([]byte("RATF"), make([]byte, 32)...)
	hb[6] = 1 << 2 // DesktopFlagUnchanged
	if err := s.Send("desktop", hb); err != nil {
		t.Fatal(err)
	}
	// 同时发一帧真视频数据报，确认只有视频帧走数据报。
	video := append([]byte("RATF"), make([]byte, 1500)...)
	if err := s.Send("desktop", video); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(sender.snapshot()) == 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if err := s.Finish(); err != nil {
		t.Fatal(err)
	}
	frames := decodeDatagramFrames(t, &sess.Key, 41, sender.snapshot())
	if len(frames) != 1 || string(frames[1]) != string(video) {
		t.Fatalf("数据报应只有视频帧，实际 %d 帧", len(frames))
	}
	foundHeatbeat := false
	for _, ch := range drainChunks(t, relay) {
		if ch.Fin {
			continue
		}
		plain, err := proto.AEADOpen(&sess.Key, ch.Data, sess.StreamAAD(ch.ID, ch.Seq, ch.Stream, ch.Fin, ch.Lane, nil, nil))
		if err == nil && string(plain) == string(hb) {
			foundHeatbeat = true
		}
	}
	if !foundHeatbeat {
		t.Fatal("保活心跳应走可靠流")
	}
}

// 数据报开关回退状态：还没发出首帧就被判停摆也算 Fallback（帧率同样要收到 30）；
// 显式 datagram:false 的调用收到任何反馈都不应进入回退状态。
func TestChunkSinkFallbackStatsBeforeFirstSendAndWhenDisallowed(t *testing.T) {
	sess, _ := dgramTestSession()
	d, _, _ := newLaneTestDaemon(t, sess)
	s := &chunkSink{daemon: d, id: 42, dgramAllowed: true}
	if st := s.DatagramStats(); st.Fallback {
		t.Fatalf("初始不应 Fallback: %+v", st)
	}
	s.applyDeskReport(proto.DeskReportBody{Stalled: true})
	if st := s.DatagramStats(); !st.Fallback || st.Active {
		t.Fatalf("启动停摆回退应标 Fallback 且非 Active: %+v", st)
	}
	s2 := &chunkSink{daemon: d, id: 43, dgramAllowed: false}
	s2.applyDeskReport(proto.DeskReportBody{FramesOK: 0, FramesBad: 5, Stalled: true})
	if s2.dgramOff.Load() || s2.DatagramStats().Fallback {
		t.Fatal("datagram:false 调用不应被反馈标成回退")
	}
}

// TestChunkSinkStaleReportStalledIgnored 回归：迟到/乱序的旧报告（FramesOK/FramesBad 倒退）
// 即使携带 Stalled=true 也不得关闭数据报通路。
func TestChunkSinkStaleReportStalledIgnored(t *testing.T) {
	sess, _ := dgramTestSession()
	d, _, _ := newLaneTestDaemon(t, sess)
	s := &chunkSink{daemon: d, id: 44, dgramAllowed: true}
	s.applyDeskReport(proto.DeskReportBody{FramesOK: 10, FramesBad: 1, Stalled: false})
	s.applyDeskReport(proto.DeskReportBody{FramesOK: 5, FramesBad: 0, Stalled: true})
	if s.dgramOff.Load() {
		t.Fatal("迟到的旧报告（计数倒退）不应因 Stalled=true 关闭数据报")
	}
}

// TestChunkSinkDatagramMarksDesktopUse 回归：数据报路径发送桌面视频帧同样必须记录桌面使用
// （noteDesktopUse），不能提前 return 漏打本机屏幕查看提示。
func TestChunkSinkDatagramMarksDesktopUse(t *testing.T) {
	sess, _ := dgramTestSession()
	d, _, _ := newLaneTestDaemon(t, sess)
	sender := &fakeDgramSender{}
	d.SetDatagram(sender)
	s := &chunkSink{daemon: d, id: 45, dgramAllowed: true}
	frame := append([]byte("RATF"), make([]byte, 1500)...)
	if err := s.Send("desktop", frame); err != nil {
		t.Fatal(err)
	}
	if err := s.Finish(); err != nil {
		t.Fatal(err)
	}
	d.deskMu.Lock()
	used := d.deskSeen["screen_capture"]
	d.deskMu.Unlock()
	if !used {
		t.Fatal("数据报发送桌面视频帧后应记录 screen_capture 桌面使用提示")
	}
}

// TestDgramPacerCapsBatchesForLargeKeyframe 回归：4K 大关键帧（300+ 片）必须受最大批数与
// 摊开预算限制，不能按每批 8 片无界拆成数十批导致发送耗时长达数百毫秒。
func TestDgramPacerCapsBatchesForLargeKeyframe(t *testing.T) {
	sess, _ := dgramTestSession()
	d, _, _ := newLaneTestDaemon(t, sess)
	sender := &fakeDgramSender{}
	s := &chunkSink{daemon: d, id: 46, dgramAllowed: true}
	ch := make(chan [][]byte, 1)
	done := make(chan struct{})
	big := make([][]byte, 320)
	for i := range big {
		big[i] = []byte("x")
	}
	t0 := time.Now()
	ch <- big
	close(ch)
	s.dgramPacer(ch, done, sender)
	elapsed := time.Since(t0)
	if len(sender.snapshot()) != 320 {
		t.Fatalf("应发出全部 320 片，实际 %d", len(sender.snapshot()))
	}
	// 批数封顶 8 批且带总预算检查：即使 Windows 15.6ms 粗时钟下也应远低于 200ms（旧实现 40 批会超 600ms）。
	if elapsed > 200*time.Millisecond {
		t.Fatalf("大关键帧 pacing 耗时过长: %v", elapsed)
	}
}

// TestChunkSinkDeskReportZeroTruncateAndIdleSeq 回归：
// 1. 短暂丢包后连续干净窗口必须把 EWMA LossPct 截断归零（避免 IEEE754 浮点尾数锁死 ABR 回升十余分钟）；
// 2. 画面静止空报告（FramesOK/FramesBad 无增量）不得递增 ReportSeq，避免把历史 LossPct 重复喂给 ABR。
func TestChunkSinkDeskReportZeroTruncateAndIdleSeq(t *testing.T) {
	sess, _ := dgramTestSession()
	d, _, _ := newLaneTestDaemon(t, sess)
	s := &chunkSink{daemon: d, id: 47, dgramAllowed: true}

	// 第 1 窗出现丢包：LossPct > 0 且 ReportSeq == 1
	s.applyDeskReport(proto.DeskReportBody{FramesOK: 18, FramesBad: 2})
	st := s.DatagramStats()
	if st.LossPct <= 0 || st.ReportSeq != 1 {
		t.Fatalf("首窗丢包后 stats 异常: %+v", st)
	}
	// 静止空报告：计数无增长，ReportSeq 不得递增
	s.applyDeskReport(proto.DeskReportBody{FramesOK: 18, FramesBad: 2})
	if st2 := s.DatagramStats(); st2.ReportSeq != st.ReportSeq {
		t.Fatalf("静止空报告不应递增 ReportSeq: got %d want %d", st2.ReportSeq, st.ReportSeq)
	}
	// 随后连续 12 个干净窗口：EWMA 必须衰减至噪底并归零，不能拖着极小正尾数
	okCnt := uint32(18)
	for i := 0; i < 12; i++ {
		okCnt += 20
		s.applyDeskReport(proto.DeskReportBody{FramesOK: okCnt, FramesBad: 2})
	}
	if st3 := s.DatagramStats(); st3.LossPct != 0 {
		t.Fatalf("连续干净窗口后 LossPct 应归零，实际 %.8f", st3.LossPct)
	}
}

type fakeFallbackDgramSender struct {
	fakeDgramSender
	canFallback atomic.Bool
	fallbackCnt atomic.Int32
}

func (f *fakeFallbackDgramSender) FallbackFromP2P() bool {
	if !f.canFallback.CompareAndSwap(true, false) {
		return false
	}
	f.fallbackCnt.Add(1)
	return true
}

// TestChunkSinkPLIBurstFECAndP2PFallback 覆盖：
// 1. PLI（NeedKeyframe）透传与读取清零；
// 2. 非拥塞无线突发丢包（MaxRunLost>=2, QueueMs<40, loss<25%）抬高 minParity 保底且标 BurstOnly；
// 3. P2P 路径停摆时优先可逆降级回 relay QUIC（保持 dgramOff=false 并请求关键帧），无法降级时回退可靠流并立即停 pacer。
func TestChunkSinkPLIBurstFECAndP2PFallback(t *testing.T) {
	sess, _ := dgramTestSession()
	d, _, _ := newLaneTestDaemon(t, sess)
	sender := &fakeFallbackDgramSender{}
	sender.canFallback.Store(true)
	d.SetDatagram(sender)
	s := &chunkSink{daemon: d, id: 48, dgramAllowed: true}

	// 1. 瞬态 PLIOnly 通知（dOK=0, dBad=1）必须消费 NeedKeyframe 与 MaxRunLost 抬高保底，
	// 但绝不得拿小样本算出 loss=100% 污染 LossPct 或累加 repHighLoss；且其 MaxRunLost 会并入下一周期窗。
	s.applyDeskReport(proto.DeskReportBody{
		FramesOK:     0,
		FramesBad:    1,
		NeedKeyframe: true,
		PLIOnly:      true,
		MaxRunLost:   4,
	})
	if !s.TakeDatagramKeyframeRequest() || s.TakeDatagramKeyframeRequest() {
		t.Fatal("PLIOnly 的 NeedKeyframe 应可读取一次并清零")
	}
	if _, m := datagramShardParamsWithMin(1000, deskfec.DefaultParityShards, int(s.dgramMinParity.Load())); m != 4 {
		t.Fatalf("PLIOnly 携带 4 连丢后小帧最小校验片应立即抬到 4，实际 %d", m)
	}
	if st := s.DatagramStats(); st.LossPct != 0 || st.ReportSeq != 0 {
		t.Fatalf("PLIOnly 不得污染周期窗口 LossPct 或 ReportSeq: %+v", st)
	}
	// 随后的完整 500ms 周期报告（19 OK + 1 Bad = 5% 丢帧，排队 8ms）应继承上文 MaxRunLost=4 判为 BurstOnly。
	s.applyDeskReport(proto.DeskReportBody{
		FramesOK:  19,
		FramesBad: 1,
		QueueMs:   8,
	})
	if st := s.DatagramStats(); !st.BurstOnly || st.LossPct >= 25 {
		t.Fatalf("完整周期报告应继承 PLIOnly 的连续缺片判 BurstOnly=true 且无 100%% 放大: %+v", st)
	}

	// 2. 真实排队拥塞（QueueMs=80）不再标 BurstOnly，允许 ABR 降档。
	s.applyDeskReport(proto.DeskReportBody{
		FramesOK:   36,
		FramesBad:  4,
		MaxRunLost: 3,
		QueueMs:    80,
	})
	if st := s.DatagramStats(); st.BurstOnly {
		t.Fatalf("高排队延迟拥塞不应标 BurstOnly: %+v", st)
	}

	// 3. P2P 停摆优先调用 FallbackFromP2P 切回 relay QUIC，不关数据报并主动请求关键帧。
	s.applyDeskReport(proto.DeskReportBody{FramesOK: 36, FramesBad: 4, Stalled: true})
	if sender.fallbackCnt.Load() != 1 {
		t.Fatalf("Stalled 应先尝试 FallbackFromP2P，调用次数=%d", sender.fallbackCnt.Load())
	}
	if s.dgramOff.Load() {
		t.Fatal("成功切回 relay QUIC 时不得关闭数据报通道")
	}
	if !s.TakeDatagramKeyframeRequest() {
		t.Fatal("切回 relay QUIC 后应立刻请求关键帧")
	}
	// 切路恢复宽限期内滞后的 Stalled 不得误杀刚切回的 relay QUIC。
	s.applyDeskReport(proto.DeskReportBody{FramesOK: 36, FramesBad: 4, Stalled: true})
	if s.dgramOff.Load() {
		t.Fatal("恢复宽限期内滞后 Stalled 不应关闭数据报")
	}

	// 4. 启动 pacer 后模拟宽限期外再次 Stalled 且无法继续降级：回退可靠流并在下一次 Send 立即停掉 pacer。
	frame := append([]byte("RATF"), make([]byte, 1500)...)
	if err := s.Send("desktop", frame); err != nil {
		t.Fatal(err)
	}
	s.reportMu.Lock()
	s.pathSwitchedUntil = time.Now().Add(-time.Second)
	s.reportMu.Unlock()
	s.applyDeskReport(proto.DeskReportBody{FramesOK: 36, FramesBad: 4, Stalled: true})
	if !s.dgramOff.Load() {
		t.Fatal("无法继续切路后 Stalled 必须回退可靠流")
	}
	if err := s.Send("desktop", frame); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	pacerStopped := s.dgramCh == nil
	s.mu.Unlock()
	if !pacerStopped {
		t.Fatal("回退可靠流后 Send 应立即停掉 dgramPacer 释放资源")
	}
	_ = s.Finish()
}
