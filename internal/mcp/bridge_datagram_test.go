package mcp

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/deskfec"
	"github.com/remote-assist/tool/internal/proto"
)

// sealDesktopDatagramFrame 复刻 share 侧 chunkSink 的数据报封帧：整帧 AEAD（AAD 绑分片
// 参数）→ deskfec 分片。返回密文分片列表。
func sealDesktopDatagramFrame(t *testing.T, key *[32]byte, callID uint64, seq uint32, frame []byte) [][]byte {
	t.Helper()
	const k, m = 8, 2
	cipherLen := len(frame) + 24 + 16
	blocks := deskfec.BlocksFor(cipherLen, k)
	sealed, err := proto.AEADSeal(key, frame, proto.DeskFrameAAD(callID, seq, cipherLen, blocks, k, m))
	if err != nil {
		t.Fatal(err)
	}
	dgs, err := deskfec.Encode(callID, seq, sealed, k, m)
	if err != nil {
		t.Fatal(err)
	}
	return dgs
}

func makeDesktopFrame(marker string, size int) []byte {
	f := makeDesktopFrameFlags(marker, size, 1<<1) // 默认关键帧（首帧/可独立解码）
	return f
}

func makeDesktopFrameFlags(marker string, size int, flags byte) []byte {
	f := make([]byte, size)
	copy(f, "RATF")
	f[6] = flags
	copy(f[36:], marker)
	for i := 36 + len(marker); i < size; i++ {
		f[i] = byte(i * 7)
	}
	return f
}

// 乱序完成的数据报帧必须按 frameSeq 顺序交付（H.264 参考链）；缺帧时不得把后续 P 帧
// 送进解码器，要等关键帧重同步（否则浏览器马赛克到下一个关键帧）。
func TestBridgeDatagramInOrderAndKeyframeResync(t *testing.T) {
	key := streamKey
	sess := proto.Session{Key: key, Version: proto.ToolProtocolVersionV3, DeskDatagram: true}
	conn := &stubConn{sent: make(chan *proto.Message, 4)}
	br := NewBridge(conn, sess)
	gotCh := make(chan string, 16)

	go func() {
		req := <-conn.sent
		var r proto.ToolReq
		proto.DecodePayload(req, &r)
		id := r.ID
		send := func(seq uint32, f []byte) {
			for _, dg := range sealDesktopDatagramFrame(t, &key, id, seq, f) {
				br.HandleDatagram(dg)
			}
		}
		// 乱序：seq=2 先完成，seq=1 后完成 → 必须按 1,2 交付。
		send(2, makeDesktopFrameFlags("f2", 1500, 0))
		time.Sleep(20 * time.Millisecond)
		send(1, makeDesktopFrameFlags("f1", 1500, 1<<1))
		// 缺 seq=3：seq=4（P 帧）完成也不能交付；seq=5 关键帧到达后重同步交付 5。
		send(4, makeDesktopFrameFlags("f4", 1500, 0))
		send(5, makeDesktopFrameFlags("f5", 1500, 1<<1))
		// 再缺 seq=6：seq=7 P 帧只缓存，超时后丢弃；seq=8 P 丢弃；seq=9 关键帧恢复。
		send(7, makeDesktopFrameFlags("f7", 1500, 0))
		if v, ok := br.dgramCalls.Load(id); ok {
			dc := v.(*dgramCall)
			dc.mu.Lock()
			dc.gapSince = time.Now().Add(-2 * dgramReorderWait)
			dc.mu.Unlock()
		}
		send(8, makeDesktopFrameFlags("f8", 1500, 0))
		send(9, makeDesktopFrameFlags("f9", 1500, 1<<1))
		br.HandleInbound(sealFin(t, id, 0))
		br.HandleInbound(sealResp(t, id, `{"frames":5}`))
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := br.CallToolStream(ctx, "desktop_stream", json.RawMessage(`{"max_fps":60}`), func(stream string, data []byte) {
		if stream == "desktop" && len(data) >= 38 {
			gotCh <- string(data[36:38])
		}
	})
	if err != nil {
		t.Fatalf("call err: %v", err)
	}
	if string(out) != `{"frames":5}` {
		t.Fatalf("out=%s", out)
	}
	close(gotCh)
	var got []string
	for s := range gotCh {
		got = append(got, s)
	}
	// 期望：f1,f2,f5,f9（f4/f7/f8 不可解码，不得交付）
	want := []string{"f1", "f2", "f5", "f9"}
	if len(got) != len(want) {
		t.Fatalf("交付序列=%v 期望 %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("交付序列=%v 期望 %v", got, want)
		}
	}
}

// 缺失关键帧（P 帧丢、超时）后 waitKey：期间到达的 P 帧一律丢弃、不交付。
func TestBridgeDatagramGapTimeoutWaitsForKeyframe(t *testing.T) {
	key := streamKey
	sess := proto.Session{Key: key, Version: proto.ToolProtocolVersionV3, DeskDatagram: true}
	conn := &stubConn{sent: make(chan *proto.Message, 4)}
	br := NewBridge(conn, sess)
	delivered := make(chan string, 8)

	go func() {
		req := <-conn.sent
		var r proto.ToolReq
		proto.DecodePayload(req, &r)
		id := r.ID
		send := func(seq uint32, f []byte) {
			for _, dg := range sealDesktopDatagramFrame(t, &key, id, seq, f) {
				br.HandleDatagram(dg)
			}
		}
		send(1, makeDesktopFrameFlags("a1", 1200, 1<<1))
		// 缺 seq=2、3：seq=4 到达 → 进入乱序缓存，手动把 gapSince 拨老后 seq=5 触发超时。
		send(4, makeDesktopFrameFlags("p4", 1200, 0))
		if v, ok := br.dgramCalls.Load(id); ok {
			dc := v.(*dgramCall)
			dc.mu.Lock()
			dc.gapSince = time.Now().Add(-2 * dgramReorderWait)
			dc.mu.Unlock()
		}
		send(5, makeDesktopFrameFlags("p5", 1200, 0))
		send(6, makeDesktopFrameFlags("p6", 1200, 0)) // waitKey 期间丢弃
		send(7, makeDesktopFrameFlags("k7", 1200, 1<<1))
		br.HandleInbound(sealFin(t, id, 0))
		br.HandleInbound(sealResp(t, id, `{"frames":2}`))
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := br.CallToolStream(ctx, "desktop_stream", json.RawMessage(`{"max_fps":60}`), func(stream string, data []byte) {
		if stream == "desktop" && len(data) >= 38 {
			delivered <- string(data[36:38])
		}
	}); err != nil {
		t.Fatal(err)
	}
	close(delivered)
	var got []string
	for s := range delivered {
		got = append(got, s)
	}
	want := []string{"a1", "k7"}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("交付=%v 期望 %v（缺帧后 P 帧必须全部丢弃直到关键帧）", got, want)
	}
}

// 数据报路径：整帧 AEAD 验真后直接交给 onChunk；乱序、丢片（FEC 恢复）都可交付；不可信
// 数据报（错 key / 篡改）一律丢弃；整次调用仍以可靠 Fin+ToolResp 正常收尾，不因数据报
// 丢帧判 stream_incomplete。
func TestBridgeDesktopDatagramDeliversFrames(t *testing.T) {
	key := streamKey
	sess := proto.Session{Key: key, Version: proto.ToolProtocolVersionV3, DeskDatagram: true}
	conn := &stubConn{sent: make(chan *proto.Message, 4)}
	br := NewBridge(conn, sess)

	frame1 := makeDesktopFrame("frame-1", 4000) // 1 块多片，能容忍丢 2 片
	frame2 := makeDesktopFrame("frame-2", 1500)

	go func() {
		req := <-conn.sent
		var r proto.ToolReq
		proto.DecodePayload(req, &r)
		id := r.ID

		d1 := sealDesktopDatagramFrame(t, &key, id, 1, frame1)
		// 倒序 + 丢 2 片（k=8,m=2 可恢复）。
		for i := len(d1) - 1; i >= 2; i-- {
			br.HandleDatagram(d1[i])
		}
		// 错 key 的帧（同一 seq/参数，但密钥不同）：不能交付。
		var wrongKey [32]byte
		wrongKey[0] = 0xEE
		for _, dg := range sealDesktopDatagramFrame(t, &wrongKey, id, 2, frame2) {
			br.HandleDatagram(dg)
		}
		// 篡改一片载荷的帧（全片到齐也不做 RS，AEAD 应失败）：不能交付。
		tampered := sealDesktopDatagramFrame(t, &key, id, 2, frame2)
		tampered[0][deskfec.HeaderSize] ^= 0xFF
		for _, dg := range tampered {
			br.HandleDatagram(dg)
		}
		// 垃圾 / 未知调用的数据报不能影响后续。
		br.HandleDatagram([]byte{0x00, 0x01, 0x02})
		br.HandleDatagram(nil)
		if d2 := sealDesktopDatagramFrame(t, &key, id+1000, 1, frame2); len(d2) > 0 {
			br.HandleDatagram(d2[0]) // 未知 callID
		}

		// 合法 seq=2 全片交付。
		for _, dg := range sealDesktopDatagramFrame(t, &key, id, 2, frame2) {
			br.HandleDatagram(dg)
		}
		// 可靠流终止帧 + ToolResp（seq 从 0 计，尽管没有任何可靠数据帧）。
		br.HandleInbound(sealFin(t, id, 0))
		br.HandleInbound(sealResp(t, id, `{"frames":2}`))
	}()

	var mu sync.Mutex
	var got [][]byte
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := br.CallToolStream(ctx, "desktop_stream", json.RawMessage(`{"max_fps":30}`), func(stream string, data []byte) {
		if stream != "desktop" {
			return
		}
		mu.Lock()
		got = append(got, append([]byte(nil), data...))
		mu.Unlock()
	})
	if err != nil {
		t.Fatalf("数据报丢帧不应让调用失败（不能判 stream_incomplete）: %v", err)
	}
	if string(out) != `{"frames":2}` {
		t.Fatalf("结果不符: %s", out)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("应交付 2 帧（frame1/frame2），实际 %d", len(got))
	}
	seen := map[string]bool{}
	for _, f := range got {
		seen[string(f[:64])] = true
	}
	if !seen[string(frame1[:64])] || !seen[string(frame2[:64])] {
		t.Fatal("交付内容与发送帧不一致或混入不可信帧")
	}
}

// 非 desktop_stream 调用不登记数据报重组器：同 callID 的数据报被忽略。
func TestBridgeDatagramIgnoredForNonDesktopTool(t *testing.T) {
	key := streamKey
	sess := proto.Session{Key: key, Version: proto.ToolProtocolVersionV3, DeskDatagram: true}
	conn := &stubConn{sent: make(chan *proto.Message, 4)}
	br := NewBridge(conn, sess)
	go func() {
		req := <-conn.sent
		var r proto.ToolReq
		proto.DecodePayload(req, &r)
		for _, dg := range sealDesktopDatagramFrame(t, &key, r.ID, 1, makeDesktopFrame("x", 500)) {
			br.HandleDatagram(dg)
		}
		br.HandleInbound(sealChunk(t, r.ID, 0, "stdout", "hi"))
		br.HandleInbound(sealFin(t, r.ID, 1))
		br.HandleInbound(sealResp(t, r.ID, `{"ok":1}`))
	}()
	var got atomic.Int32
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := br.CallToolStream(ctx, "exec", json.RawMessage(`{"argv":["x"],"stream":true}`), func(stream string, data []byte) {
		if stream == "desktop" {
			got.Add(1)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if got.Load() != 0 {
		t.Fatal("非 desktop_stream 调用不应接收数据报帧")
	}
}

// fakeDgramReceiver 模拟 client.Client 的数据报接收端。
type fakeDgramReceiver struct {
	ch   chan []byte
	done chan struct{}
}

func newFakeDgramReceiver() *fakeDgramReceiver {
	return &fakeDgramReceiver{ch: make(chan []byte, 64), done: make(chan struct{})}
}

func (f *fakeDgramReceiver) ReceiveDatagram(ctx context.Context) ([]byte, error) {
	select {
	case b := <-f.ch:
		return b, nil
	case <-ctx.Done():
		close(f.done)
		return nil, ctx.Err()
	}
}

// SetDatagram 启动接收循环：投进接收器的数据报自动喂到对应调用；SetDatagram(nil) 让循环退出。
func TestBridgeSetDatagramLoopAndCancel(t *testing.T) {
	key := streamKey
	sess := proto.Session{Key: key, Version: proto.ToolProtocolVersionV3, DeskDatagram: true}
	conn := &stubConn{sent: make(chan *proto.Message, 4)}
	br := NewBridge(conn, sess)
	recv := newFakeDgramReceiver()
	br.SetDatagram(recv)

	frame := makeDesktopFrame("loop", 900)
	delivered := make(chan []byte, 1)
	gotOne := make(chan struct{})
	go func() {
		req := <-conn.sent
		var r proto.ToolReq
		proto.DecodePayload(req, &r)
		for _, dg := range sealDesktopDatagramFrame(t, &key, r.ID, 1, frame) {
			recv.ch <- dg
		}
		// 等数据报真的交付到回调之后再收尾：ToolResp 一到 bridge 就注销该调用的重组器，
		// 收尾太早会让还在途的数据报被丢（真实链路里收尾总在最后，不会与首帧竞争）。
		select {
		case <-gotOne:
		case <-time.After(2 * time.Second):
		}
		br.HandleInbound(sealFin(t, r.ID, 0))
		br.HandleInbound(sealResp(t, r.ID, `{"ok":1}`))
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := br.CallToolStream(ctx, "desktop_stream", json.RawMessage(`{}`), func(stream string, data []byte) {
		if stream == "desktop" {
			select {
			case delivered <- append([]byte(nil), data...):
			default:
			}
			select {
			case <-gotOne:
			default:
				close(gotOne)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-delivered:
		if string(got) != string(frame) {
			t.Fatal("接收循环交付的帧内容不符")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("接收循环未交付数据报帧")
	}
	br.SetDatagram(nil)
	select {
	case <-recv.done:
	case <-time.After(2 * time.Second):
		t.Fatal("SetDatagram(nil) 后接收循环未退出")
	}
}

// datagram:false 的 desktop_stream 请求：不登记数据报重组器（收到数据报也忽略），
// 且不启动数据报反馈循环（否则会误报停摆触发回退）。
func TestDesktopStreamDatagramDisabledSkipsReportLoop(t *testing.T) {
	key := streamKey
	sess := proto.Session{Key: key, Version: proto.ToolProtocolVersionV3, DeskDatagram: true}
	conn := &stubConn{sent: make(chan *proto.Message, 16)}
	br := NewBridge(conn, sess)
	old := dgramReportInterval
	dgramReportInterval = 20 * time.Millisecond
	defer func() { dgramReportInterval = old }()

	go func() {
		req := <-conn.sent
		var r proto.ToolReq
		proto.DecodePayload(req, &r)
		id := r.ID
		// 即使对端错误地发了数据报，也不该交付。
		for _, dg := range sealDesktopDatagramFrame(t, &key, id, 1, makeDesktopFrame("dgram", 600)) {
			br.HandleDatagram(dg)
		}
		time.Sleep(80 * time.Millisecond)
		br.HandleInbound(sealChunk(t, id, 0, "desktop", "RATF-reliable"))
		br.HandleInbound(sealFin(t, id, 1))
		br.HandleInbound(sealResp(t, id, `{"ok":1}`))
	}()

	var mu sync.Mutex
	var got []string
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := br.CallToolStream(ctx, "desktop_stream", json.RawMessage(`{"max_fps":30,"datagram":false}`), func(stream string, data []byte) {
		mu.Lock()
		got = append(got, string(data))
		mu.Unlock()
	}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0] != "RATF-reliable" {
		t.Fatalf("datagram:false 时只应交付可靠流帧，实际 %v", got)
	}
	// conn.sent 里除初始 ToolReq 外不应有 MsgDeskReport。
	for {
		select {
		case m := <-conn.sent:
			if m.Type == proto.MsgDeskReport {
				t.Fatalf("datagram:false 不应发数据报反馈报告")
			}
		default:
			return
		}
	}
}

func TestDesktopStreamDatagramDisabledHelper(t *testing.T) {
	cases := []struct {
		args string
		want bool
	}{
		{``, false},
		{`{}`, false},
		{`{"datagram":true}`, false},
		{`{"datagram":false}`, true},
		{`not-json`, false},
	}
	for _, c := range cases {
		if got := desktopStreamDatagramDisabled(json.RawMessage(c.args)); got != c.want {
			t.Errorf("desktopStreamDatagramDisabled(%s)=%v want %v", c.args, got, c.want)
		}
	}
	hb := make([]byte, 36)
	copy(hb, "RATF")
	hb[6] = 1 << 2
	if !isDesktopHeartbeatData(hb) {
		t.Fatal("应识别 36B Unchanged 保活心跳")
	}
	if isDesktopHeartbeatData(make([]byte, 40)) {
		t.Fatal("带载荷帧不应识别为心跳")
	}
}

// 静止画面只有可靠流保活心跳、没有数据报视频帧：心跳到达应刷新数据报 liveness，
// 不能把流误判成数据报停摆。
func TestBridgeHeartbeatKeepsDatagramAlive(t *testing.T) {
	key := streamKey
	sess := proto.Session{Key: key, Version: proto.ToolProtocolVersionV3, DeskDatagram: true}
	conn := &stubConn{sent: make(chan *proto.Message, 128)}
	br := NewBridge(conn, sess)
	oldInt, oldStall := dgramReportInterval, dgramStallAfter
	dgramReportInterval, dgramStallAfter = 30*time.Millisecond, 150*time.Millisecond
	defer func() { dgramReportInterval, dgramStallAfter = oldInt, oldStall }()

	done := make(chan error, 1)
	go func() {
		_, err := br.CallToolStream(context.Background(), "desktop_stream", json.RawMessage(`{"max_fps":30}`), func(string, []byte) {})
		done <- err
	}()
	var req proto.ToolReq
	proto.DecodePayload(<-conn.sent, &req)
	for _, dg := range sealDesktopDatagramFrame(t, &key, req.ID, 1, makeDesktopFrame("first", 800)) {
		br.HandleDatagram(dg)
	}
	hb := make([]byte, 36)
	copy(hb, "RATF")
	hb[6] = 1 << 2
	sawStalled := false
	for i := 0; i < 8; i++ {
		time.Sleep(30 * time.Millisecond)
		br.HandleInbound(sealChunk(t, req.ID, uint32(i), "desktop", string(hb)))
		drain := true
		for drain {
			select {
			case msg := <-conn.sent:
				if msg.Type != proto.MsgDeskReport {
					continue
				}
				var r proto.DeskReport
				if proto.DecodePayload(msg, &r) == nil {
					plain, err := proto.AEADOpen(&key, r.Body, proto.DeskReportAAD(r.ID))
					if err == nil {
						var body proto.DeskReportBody
						if json.Unmarshal(plain, &body) == nil && body.Stalled {
							sawStalled = true
						}
					}
				}
			default:
				drain = false
			}
		}
	}
	if sawStalled {
		t.Fatal("保活心跳持续到达时不应报告 Stalled")
	}
	br.HandleInbound(sealFin(t, req.ID, 8))
	br.HandleInbound(sealResp(t, req.ID, `{"ok":1}`))
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("调用未返回")
	}
}

// TestBridgeWaitKeySkippedPFramesDoNotInflateFramesBad 回归：单帧丢包进入 waitKey 后，
// 期间到达的完好 P 帧跳过交付，但不得累加 framesBad（避免 1 帧丢包放大成 100% 假坏帧率）。
func TestBridgeWaitKeySkippedPFramesDoNotInflateFramesBad(t *testing.T) {
	dc := &dgramCall{
		dec:     deskfec.NewDecoder(),
		started: time.Now(),
	}
	now := time.Now()
	// 帧 1 关键帧同步
	dc.acceptFrameLocked(1, makeDesktopFrameFlags("k1", 100, 1<<1), true, now)
	// 缺帧 2，帧 3 乱序入 pending
	dc.acceptFrameLocked(3, makeDesktopFrameFlags("p3", 100, 0), false, now)
	// 超时后帧 4 触发 waitKey
	dc.acceptFrameLocked(4, makeDesktopFrameFlags("p4", 100, 0), false, now.Add(2*dgramReorderWait))
	if !dc.waitKey {
		t.Fatal("超重排窗后应进入 waitKey")
	}
	badBefore := dc.framesBad
	// waitKey 期间连续到达 20 个完好 P 帧
	for seq := uint32(5); seq < 25; seq++ {
		if out := dc.acceptFrameLocked(seq, makeDesktopFrameFlags("px", 100, 0), false, now.Add(3*dgramReorderWait)); len(out) != 0 {
			t.Fatalf("waitKey 期间不应交付 P 帧 seq=%d", seq)
		}
	}
	if dc.framesBad != badBefore {
		t.Fatalf("waitKey 跳过的完好 P 帧不应增加 framesBad: before=%d after=%d", badBefore, dc.framesBad)
	}
}

// TestBridgeWaitKeySmallPFrameDoesNotKillInFlightKeyframe 回归：waitKey 期间，若大关键帧 K
// 仍在收片重组，后续小 P 帧 K+1 先到达并跳过，不得推进 highWater 把 K 的剩余分片当迟到丢弃。
func TestBridgeWaitKeySmallPFrameDoesNotKillInFlightKeyframe(t *testing.T) {
	key := streamKey
	sess := proto.Session{Key: key, Version: proto.ToolProtocolVersionV3, DeskDatagram: true}
	conn := &stubConn{sent: make(chan *proto.Message, 8)}
	br := NewBridge(conn, sess)
	delivered := make(chan string, 8)

	go func() {
		var r proto.ToolReq
		proto.DecodePayload(<-conn.sent, &r)
		id := r.ID
		sendAll := func(seq uint32, f []byte) {
			for _, dg := range sealDesktopDatagramFrame(t, &key, id, seq, f) {
				br.HandleDatagram(dg)
			}
		}
		// 帧 1 关键帧同步；缺帧 2；帧 3 进 pending 后超时转入 waitKey。
		sendAll(1, makeDesktopFrameFlags("k1", 1000, 1<<1))
		sendAll(3, makeDesktopFrameFlags("p3", 1000, 0))
		if v, ok := br.dgramCalls.Load(id); ok {
			dc := v.(*dgramCall)
			dc.mu.Lock()
			dc.gapSince = time.Now().Add(-2 * dgramReorderWait)
			dc.mu.Unlock()
		}
		sendAll(4, makeDesktopFrameFlags("p4", 1000, 0))

		// 大关键帧 seq=5 先到一半片（尚未凑齐），紧随的小 P 帧 seq=6 先凑齐到达。
		kf5 := sealDesktopDatagramFrame(t, &key, id, 5, makeDesktopFrameFlags("k5", 6000, 1<<1))
		for _, dg := range kf5[:4] {
			br.HandleDatagram(dg)
		}
		sendAll(6, makeDesktopFrameFlags("p6", 500, 0))
		// 再送关键帧 seq=5 剩余分片：必须顺利重组并交付 k5。
		for _, dg := range kf5[4:] {
			br.HandleDatagram(dg)
		}
		br.HandleInbound(sealFin(t, id, 0))
		br.HandleInbound(sealResp(t, id, `{"ok":1}`))
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := br.CallToolStream(ctx, "desktop_stream", json.RawMessage(`{"max_fps":60}`), func(stream string, data []byte) {
		if stream == "desktop" && len(data) >= 38 {
			delivered <- string(data[36:38])
		}
	}); err != nil {
		t.Fatal(err)
	}
	close(delivered)
	var got []string
	for s := range delivered {
		got = append(got, s)
	}
	if len(got) != 2 || got[0] != "k1" || got[1] != "k5" {
		t.Fatalf("waitKey 期间小 P 帧不应杀死在途关键帧 k5，实际交付=%v", got)
	}
}

// TestBridgeHeartbeatDoesNotMaskInitialDatagramBlackhole 回归：从未收到过任何完整数据报帧时
// （UDP 数据报被防火墙丢弃且桌面静止），可靠流保活心跳不得刷新 alive 掩盖停摆，必须按启动宽限触发 Stalled。
func TestBridgeHeartbeatDoesNotMaskInitialDatagramBlackhole(t *testing.T) {
	key := streamKey
	sess := proto.Session{Key: key, Version: proto.ToolProtocolVersionV3, DeskDatagram: true}
	conn := &stubConn{sent: make(chan *proto.Message, 128)}
	br := NewBridge(conn, sess)
	oldInt, oldStartup := dgramReportInterval, dgramStartupStallAfter
	dgramReportInterval, dgramStartupStallAfter = 25*time.Millisecond, 100*time.Millisecond
	defer func() { dgramReportInterval, dgramStartupStallAfter = oldInt, oldStartup }()

	done := make(chan error, 1)
	go func() {
		_, err := br.CallToolStream(context.Background(), "desktop_stream", json.RawMessage(`{"max_fps":30}`), func(string, []byte) {})
		done <- err
	}()
	var req proto.ToolReq
	proto.DecodePayload(<-conn.sent, &req)

	// 不发任何数据报帧，只持续发可靠流保活心跳。
	hb := make([]byte, 36)
	copy(hb, "RATF")
	hb[6] = 1 << 2
	sawStalled := false
	for i := 0; i < 10 && !sawStalled; i++ {
		time.Sleep(25 * time.Millisecond)
		br.HandleInbound(sealChunk(t, req.ID, uint32(i), "desktop", string(hb)))
		drain := true
		for drain {
			select {
			case msg := <-conn.sent:
				if msg.Type != proto.MsgDeskReport {
					continue
				}
				var r proto.DeskReport
				if proto.DecodePayload(msg, &r) == nil {
					if plain, err := proto.AEADOpen(&key, r.Body, proto.DeskReportAAD(r.ID)); err == nil {
						var body proto.DeskReportBody
						if json.Unmarshal(plain, &body) == nil && body.Stalled {
							sawStalled = true
						}
					}
				}
			default:
				drain = false
			}
		}
	}
	br.HandleInbound(sealFin(t, req.ID, 10))
	br.HandleInbound(sealResp(t, req.ID, `{"ok":1}`))
	<-done
	if !sawStalled {
		t.Fatal("从未收到完整数据报帧时，可靠流心跳不得掩盖停摆，必须报告 Stalled")
	}
}

// TestBridgeWaitKeyTriggersImmediatePLI 验证缺帧进入 waitKey 时不必死等 500ms 周期定时器，
// 立即发出带 NeedKeyframe=true 的 DeskReport；收到新关键帧后恢复 NeedKeyframe=false。
func TestBridgeWaitKeyTriggersImmediatePLI(t *testing.T) {
	key := streamKey
	sess := proto.Session{Key: key, Version: proto.ToolProtocolVersionV3, DeskDatagram: true}
	conn := &stubConn{sent: make(chan *proto.Message, 64)}
	br := NewBridge(conn, sess)
	oldInt, oldPLI := dgramReportInterval, dgramPLIMinInterval
	// 故意拉长周期定时器至 5s，确保收到的 PLI 一定来自立即唤醒而非周期滴答。
	dgramReportInterval, dgramPLIMinInterval = 5*time.Second, 50*time.Millisecond
	defer func() { dgramReportInterval, dgramPLIMinInterval = oldInt, oldPLI }()

	done := make(chan error, 1)
	go func() {
		_, err := br.CallToolStream(context.Background(), "desktop_stream", json.RawMessage(`{"max_fps":60}`), func(string, []byte) {})
		done <- err
	}()

	var req proto.ToolReq
	proto.DecodePayload(<-conn.sent, &req)
	sendAll := func(seq uint32, f []byte) {
		for _, dg := range sealDesktopDatagramFrame(t, &key, req.ID, seq, f) {
			br.HandleDatagram(dg)
		}
	}
	// 关键帧 1 建立基线；缺帧 2；帧 3 进 pending，推进 gapSince 后送帧 4 触发 waitKey + 立即 PLI。
	sendAll(1, makeDesktopFrameFlags("k1", 1200, 1<<1))
	sendAll(3, makeDesktopFrameFlags("p3", 1200, 0))
	if v, ok := br.dgramCalls.Load(req.ID); ok {
		dc := v.(*dgramCall)
		dc.mu.Lock()
		dc.gapSince = time.Now().Add(-2 * dgramReorderWait)
		dc.mu.Unlock()
	}
	sendAll(4, makeDesktopFrameFlags("p4", 1200, 0))

	gotPLI := false
	deadline := time.After(500 * time.Millisecond)
	for !gotPLI {
		select {
		case msg := <-conn.sent:
			if msg.Type != proto.MsgDeskReport {
				continue
			}
			var r proto.DeskReport
			if proto.DecodePayload(msg, &r) == nil {
				if plain, err := proto.AEADOpen(&key, r.Body, proto.DeskReportAAD(r.ID)); err == nil {
					var body proto.DeskReportBody
					if json.Unmarshal(plain, &body) == nil && body.NeedKeyframe && body.PLIOnly {
						gotPLI = true
					}
				}
			}
		case <-deadline:
			t.Fatal("进入 waitKey 后 500ms 内未收到立即 PLI（NeedKeyframe=true, PLIOnly=true）报告")
		}
	}

	// 收到新关键帧 seq=5 恢复正常后，再发一次周期报告应清除 NeedKeyframe。
	sendAll(5, makeDesktopFrameFlags("k5", 1200, 1<<1))
	if v, ok := br.dgramCalls.Load(req.ID); ok {
		br.sendDeskReport(req.ID, v.(*dgramCall), time.Now(), false)
	}
	checkedClear := false
	deadline2 := time.After(500 * time.Millisecond)
	for !checkedClear {
		select {
		case msg := <-conn.sent:
			if msg.Type != proto.MsgDeskReport {
				continue
			}
			var r proto.DeskReport
			if proto.DecodePayload(msg, &r) == nil {
				if plain, err := proto.AEADOpen(&key, r.Body, proto.DeskReportAAD(r.ID)); err == nil {
					var body proto.DeskReportBody
					if json.Unmarshal(plain, &body) == nil && !body.NeedKeyframe {
						checkedClear = true
					}
				}
			}
		case <-deadline2:
			t.Fatal("新关键帧到达后报告应清除 NeedKeyframe 标志")
		}
	}

	br.HandleInbound(sealFin(t, req.ID, 0))
	br.HandleInbound(sealResp(t, req.ID, `{"ok":1}`))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
