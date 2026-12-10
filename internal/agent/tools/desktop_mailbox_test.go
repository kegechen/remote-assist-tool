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
