package tools

import (
	"context"
	"encoding/json"
	"image"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/proto"
)

// cursorPtr 是并发安全的光标采样：推流协程每个周期读、测试协程在外部改位置。
// 线上 DXGI 侧自有锁，这里只是让测试本身不产生数据竞争（-race 能过）。
type cursorPtr struct {
	mu   sync.Mutex
	x, y int32
	vis  bool
}

func (c *cursorPtr) set(x, y int32, vis bool) {
	c.mu.Lock()
	c.x, c.y, c.vis = x, y, vis
	c.mu.Unlock()
}

func (c *cursorPtr) read() (int32, int32, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.x, c.y, c.vis
}

// cursorLaneOps 构造一个 Windows 风格的静态画面 ops，并带 Cursor 采样：画面永远不变，
// 只有光标在动。这正是"只移动鼠标不动画面"的线上场景。
func cursorLaneOps(cur *cursorPtr) *DesktopOps {
	a := image.NewRGBA(image.Rect(0, 0, 64, 48))
	return &DesktopOps{
		Displays: func() (int, error) { return 1, nil },
		Bounds:   func(int) (image.Rectangle, error) { return image.Rect(0, 0, 64, 48), nil },
		CaptureHint: func(int) (*image.RGBA, image.Rectangle, *image.RGBA, image.Rectangle, error) {
			// prev == img 且空 dirty：画面「未变化」，走静止分支。
			return a, image.Rect(0, 0, 64, 48), a, image.Rectangle{}, nil
		},
		Cursor: func(int) (int32, int32, bool, int, int, bool) {
			if cur == nil {
				return 0, 0, false, 0, 0, false
			}
			x, y, vis := cur.read()
			return x, y, vis, 64, 48, true
		},
	}
}

// collectCursorFrames 从 sink 里收集光标帧；画面帧与心跳帧一律忽略。
func collectCursorFrames(t *testing.T, sink *memStreamSink, want int, d time.Duration) []DesktopCursor {
	t.Helper()
	deadline := time.After(d)
	var out []DesktopCursor
	var mu sync.Mutex
	for {
		mu.Lock()
		n := len(out)
		mu.Unlock()
		if n >= want {
			return out
		}
		select {
		case pkt := <-sink.ch:
			if !IsDesktopCursorFrame(pkt) {
				continue
			}
			c, err := DecodeDesktopCursorFrame(pkt)
			if err != nil {
				t.Fatalf("光标帧解码失败: %v", err)
			}
			mu.Lock()
			out = append(out, c)
			mu.Unlock()
		case <-deadline:
			mu.Lock()
			defer mu.Unlock()
			return out
		}
	}
}

// TestDesktopStreamCursorOnlyWhenCapabilityAdvertised 关键兼容性约束：只有会话通告了
// CapDeskCursor 才发光标帧。旧 help 遇到不认识的 RATC 会直接终止整条流（黑屏），
// 所以"没通告就一帧都不能发"。
func TestDesktopStreamCursorOnlyWhenCapabilityAdvertised(t *testing.T) {
	for _, tc := range []struct {
		name string
		sess proto.Session
		want bool
	}{
		{"通告能力", proto.Session{DeskCursor: true}, true},
		{"未通告能力", proto.Session{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cur := &cursorPtr{x: 10, y: 20, vis: true}
			tool := &DesktopStreamTool{enabled: true, ops: cursorLaneOps(cur)}
			sink := newMemStreamSink()
			ctx, cancel := context.WithTimeout(proto.WithSession(context.Background(), tc.sess), 800*time.Millisecond)
			defer cancel()
			go func() { _, _ = tool.Run(ctx, json.RawMessage(`{"max_fps":30,"codecs":["jpeg"]}`), sink) }()

			got := collectCursorFrames(t, sink, 1, 500*time.Millisecond)
			if tc.want {
				if len(got) == 0 {
					t.Fatal("通告了 desk_cursor 却始终没发光标帧")
				}
				if got[0].X != 10 || got[0].Y != 20 || !got[0].Visible {
					t.Fatalf("光标采样不一致: %+v", got[0])
				}
			} else if len(got) != 0 {
				t.Fatalf("未通告 desk_cursor 却发了 %d 帧光标（会让旧前端黑屏）", len(got))
			}
		})
	}
}

// TestDesktopStreamCursorSeqMonotonic 光标 seq 必须严格递增，且位置变化时才发；
// 双 lane/重排后前端靠 seq 丢弃旧帧，非单调会让指针回跳。
func TestDesktopStreamCursorSeqMonotonic(t *testing.T) {
	cur := &cursorPtr{x: 1, y: 1, vis: true}
	tool := &DesktopStreamTool{enabled: true, ops: cursorLaneOps(cur)}
	sink := newMemStreamSink()
	ctx, cancel := context.WithTimeout(proto.WithSession(context.Background(), proto.Session{DeskCursor: true}), 1500*time.Millisecond)
	defer cancel()
	go func() { _, _ = tool.Run(ctx, json.RawMessage(`{"max_fps":30,"codecs":["jpeg"]}`), sink) }()

	// 逐步移动光标，每步等够一轮，采集若干帧
	var got []DesktopCursor
	for i := int32(0); i < 5; i++ {
		cur.set(i*10, 1, true)
		got = append(got, collectCursorFrames(t, sink, 1, 300*time.Millisecond)...)
	}
	if len(got) < 3 {
		t.Fatalf("光标样本太少（%d），无法验证单调性", len(got))
	}
	for i := 1; i < len(got); i++ {
		if got[i].Seq <= got[i-1].Seq {
			t.Fatalf("光标 seq 非单调: %d 之后是 %d", got[i-1].Seq, got[i].Seq)
		}
	}
}

// TestDesktopStreamCursorNotSentWhenPlatformLacksSample 平台没有 Cursor 实现时，
// 即便会话通告了能力也一帧不发（macOS/Linux 保持现状）。
func TestDesktopStreamCursorNotSentWhenPlatformLacksSample(t *testing.T) {
	ops := cursorLaneOps(nil)
	ops.Cursor = nil
	tool := &DesktopStreamTool{enabled: true, ops: ops}
	sink := newMemStreamSink()
	ctx, cancel := context.WithTimeout(proto.WithSession(context.Background(), proto.Session{DeskCursor: true}), 600*time.Millisecond)
	defer cancel()
	go func() { _, _ = tool.Run(ctx, json.RawMessage(`{"max_fps":30,"codecs":["jpeg"]}`), sink) }()

	if got := collectCursorFrames(t, sink, 1, 400*time.Millisecond); len(got) != 0 {
		t.Fatalf("平台无光标采样却发了 %d 帧", len(got))
	}
}

// TestDesktopStreamCursorShapeHashSkipsCopy 验证提供 CursorShapeHash 后：
// 光标移动但形状未变（命中 KEEP_SHAPE）时不再反复调用 CursorShape 深拷贝 RGBA 位图。
func TestDesktopStreamCursorShapeHashSkipsCopy(t *testing.T) {
	cur := &cursorPtr{x: 10, y: 10, vis: true}
	ops := cursorLaneOps(cur)
	shape := CursorShapeInfo{
		W: 4, H: 4, HotX: 1, HotY: 2, Color: true,
		Pix: make([]byte, 4*4*4),
	}
	shape.Pix[0] = 0xff
	h := shapeHashOf(shape, true)

	var copyCalls atomic.Int32
	ops.CursorShape = func(int) (CursorShapeInfo, bool) {
		copyCalls.Add(1)
		return shape, true
	}
	ops.CursorShapeHash = func(int) (uint64, int16, int16, bool) {
		return h, shape.HotX, shape.HotY, true
	}

	tool := &DesktopStreamTool{enabled: true, ops: ops}
	sink := newMemStreamSink()
	sess := proto.Session{DeskCursor: true, DeskCursorCache: true}
	ctx, cancel := context.WithTimeout(proto.WithSession(context.Background(), sess), 1500*time.Millisecond)
	defer cancel()
	go func() { _, _ = tool.Run(ctx, json.RawMessage(`{"max_fps":30,"codecs":["jpeg"]}`), sink) }()

	// 首次发出完整形状帧，随后移动 4 次仅需发 KEEP_SHAPE，不应再次深拷贝形状位图。
	var got []DesktopCursor
	got = append(got, collectCursorFrames(t, sink, 1, 500*time.Millisecond)...)
	for i := int32(1); i <= 4; i++ {
		cur.set(10+i*15, 20, true)
		got = append(got, collectCursorFrames(t, sink, 1, 300*time.Millisecond)...)
	}
	if len(got) < 3 {
		t.Fatalf("光标帧样本太少: %d", len(got))
	}
	if calls := copyCalls.Load(); calls != 1 {
		t.Fatalf("形状未变时 CursorShape 深拷贝应仅在首帧调用 1 次，实际 %d 次", calls)
	}
	keepCnt := 0
	for _, c := range got[1:] {
		if c.KeepShape {
			keepCnt++
		}
	}
	if keepCnt == 0 {
		t.Fatalf("后续光标移动应命中 KEEP_SHAPE，实际帧: %+v", got)
	}
}
