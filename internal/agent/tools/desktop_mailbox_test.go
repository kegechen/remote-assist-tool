package tools

import (
	"context"
	"testing"
	"time"
)

// TestMailboxCursorNotOverwrittenByFrames 锁定 S2：光标帧走独立游标槽，不会被紧随其后的
// 画面帧/心跳（走 put）覆盖掉。慢链路下左指针若被顶掉，会停在旧位置直到下次移动。
func TestMailboxCursorNotOverwrittenByFrames(t *testing.T) {
	mb := newDesktopLatestMailbox()
	defer mb.close()
	if !mb.putCursor([]byte("RATC-cursor")) {
		t.Fatal("putCursor 应成功")
	}
	// 之后连续塞画面帧（put 是最新覆盖语义）：不得把游标槽里的帧顶掉。
	mb.put([]byte("video-1"))
	mb.put([]byte("video-2"))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	// 先取到的应是光标帧（优先级更高，且未被覆盖）。
	pkt, ok := mb.take(ctx)
	if !ok || string(pkt) != "RATC-cursor" {
		t.Fatalf("光标帧被覆盖/丢失，先取到 %q", pkt)
	}
	// 再取到最新的画面帧（video-2）。
	pkt, ok = mb.take(ctx)
	if !ok || string(pkt) != "video-2" {
		t.Fatalf("画面帧应是最新覆盖语义，实际 %q", pkt)
	}
}

// TestMailboxCursorLatestWins 光标槽本身是最新覆盖：同一时刻多帧光标，取到的应是最后一帧。
func TestMailboxCursorLatestWins(t *testing.T) {
	mb := newDesktopLatestMailbox()
	defer mb.close()
	mb.putCursor([]byte("c1"))
	mb.putCursor([]byte("c2"))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if pkt, ok := mb.take(ctx); !ok || string(pkt) != "c2" {
		t.Fatalf("光标槽应最新覆盖，取到 %q", pkt)
	}
}

// TestMailboxPutsCursorAfterClose putCursor 在关闭后返回 false，调用方据此不更新"上次已发"。
func TestMailboxPutsCursorAfterClose(t *testing.T) {
	mb := newDesktopLatestMailbox()
	mb.close()
	if mb.putCursor([]byte("x")) {
		t.Fatal("关闭后 putCursor 应返回 false")
	}
}

// TestMailboxCursorDoesNotStarveFrames 锁定公平轮转：两槽持续有数据时，光标帧与画面帧
// 必须 1:1 交替出队，不能因持续移动鼠标让画面帧永久饥饿（0 fps 冻结）。
func TestMailboxCursorDoesNotStarveFrames(t *testing.T) {
	mb := newDesktopLatestMailbox()
	defer mb.close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	mb.put([]byte("frame-1"))
	mb.putCursor([]byte("cursor-1"))

	// 第 1 次：先发光标。
	pkt, ok := mb.take(ctx)
	if !ok || string(pkt) != "cursor-1" {
		t.Fatalf("第 1 次应取光标，实际 %q", pkt)
	}
	// 立刻再次塞入新光标（模拟弱网下主循环在发送耗时内不断重填 cursor 槽）。
	mb.putCursor([]byte("cursor-2"))
	// 第 2 次：虽然光标槽已满，但上一帧刚发过光标，本次必须轮到画面帧，防止饥饿。
	pkt, ok = mb.take(ctx)
	if !ok || string(pkt) != "frame-1" {
		t.Fatalf("第 2 次应轮转取画面帧防饥饿，实际 %q", pkt)
	}
	// 第 3 次：再轮回光标帧。
	mb.put([]byte("frame-2"))
	pkt, ok = mb.take(ctx)
	if !ok || string(pkt) != "cursor-2" {
		t.Fatalf("第 3 次应轮回光标帧，实际 %q", pkt)
	}
}

// TestMailboxPutIfEmpty 锁定静止心跳绝不覆盖未发出的实体画面帧（保护 H.264/H.265 参考链与 JPEG 增量链）。
func TestMailboxPutIfEmpty(t *testing.T) {
	mb := newDesktopLatestMailbox()
	defer mb.close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	// 槽空时写入成功
	if !mb.putIfEmpty([]byte("hb-1")) {
		t.Fatal("空槽 putIfEmpty 应返回 true")
	}
	// 槽非空时拒绝覆盖
	if mb.putIfEmpty([]byte("hb-2")) {
		t.Fatal("非空槽 putIfEmpty 应返回 false")
	}
	pkt, ok := mb.take(ctx)
	if !ok || string(pkt) != "hb-1" {
		t.Fatalf("应取到原包 hb-1，实际 %q", pkt)
	}
	// 放入实体帧后，心跳不得覆盖实体帧
	if !mb.putBlocking(ctx, []byte("video-pframe")) {
		t.Fatal("putBlocking 应成功")
	}
	if mb.putIfEmpty([]byte("hb-3")) {
		t.Fatal("存在在途视频帧时 putIfEmpty 不得覆盖")
	}
	pkt, ok = mb.take(ctx)
	if !ok || string(pkt) != "video-pframe" {
		t.Fatalf("实体视频帧被心跳覆盖，实际 %q", pkt)
	}
	mb.close()
	if mb.putIfEmpty([]byte("hb-4")) {
		t.Fatal("关闭后 putIfEmpty 应返回 false")
	}
}

// TestMailboxPutFrameReusesSeqAndIgnoresHeartbeatDrop 验证：
// 1. 覆盖 36 字节心跳帧不算丢数据帧（dropped=false, reusedSeq=false）；
// 2. 覆盖尚未发出的 RATF 数据帧时返回 dropped=true 且新帧复用旧帧的 Seq（reusedSeq=true），
//    确保真正发上链路的帧序号连续无空洞，避免重排层白等 150ms 并误降级。
func TestMailboxPutFrameReusesSeqAndIgnoresHeartbeatDrop(t *testing.T) {
	mb := newDesktopLatestMailbox()
	defer mb.close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	hb := EncodeDesktopFrame(DesktopFrameHeader{
		Version: desktopFrameVersion,
		Codec:   DesktopCodecJPEG,
		Flags:   DesktopFlagUnchanged,
		Seq:     4,
	}, nil)
	if !mb.putIfEmpty(hb) {
		t.Fatal("写入心跳帧失败")
	}
	f5 := EncodeDesktopFrame(DesktopFrameHeader{
		Version: desktopFrameVersion,
		Codec:   DesktopCodecJPEG,
		Flags:   DesktopFlagKeyframe,
		Seq:     5,
	}, []byte("jpeg-5"))
	if dropped, reused := mb.putFrame(f5); dropped || reused {
		t.Fatalf("覆盖心跳帧不应算丢帧或复用序号: dropped=%v reused=%v", dropped, reused)
	}
	// 槽中此时为尚未发出的 f5（Seq=5），再塞 f6（Seq=6）覆盖它：应复用 Seq=5。
	f6 := EncodeDesktopFrame(DesktopFrameHeader{
		Version: desktopFrameVersion,
		Codec:   DesktopCodecJPEG,
		Flags:   DesktopFlagDelta,
		Seq:     6,
	}, []byte("jpeg-6"))
	dropped, reused := mb.putFrame(f6)
	if !dropped || !reused {
		t.Fatalf("覆盖未发出数据帧应返回 dropped=true reused=true，实际 dropped=%v reused=%v", dropped, reused)
	}
	got, ok := mb.take(ctx)
	if !ok {
		t.Fatal("take 失败")
	}
	hdr, payload, err := DecodeDesktopFrame(got)
	if err != nil {
		t.Fatalf("DecodeDesktopFrame 失败: %v", err)
	}
	if hdr.Seq != 5 || string(payload) != "jpeg-6" {
		t.Fatalf("应发出新负载并沿用旧序号 5，实际 seq=%d payload=%q", hdr.Seq, payload)
	}
}
