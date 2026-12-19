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
	f := make([]byte, size)
	copy(f, "RATF")
	copy(f[36:], marker)
	for i := 36 + len(marker); i < size; i++ {
		f[i] = byte(i * 7)
	}
	return f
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
