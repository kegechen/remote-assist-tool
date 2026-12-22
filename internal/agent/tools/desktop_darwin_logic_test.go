package tools

import (
	"image"
	"testing"
)

func TestMacFrameTrackerDirtyAndStatic(t *testing.T) {
	tr := newMacFrameTracker()
	f1 := image.NewRGBA(image.Rect(0, 0, 128, 96))
	// 首帧：无 prev
	img, prev, dirty := tr.update(0, f1)
	if img != f1 || prev != nil || !dirty.Empty() {
		t.Fatalf("首帧异常: prev=%v dirty=%v", prev != nil, dirty)
	}
	// 静止帧：与 f1 像素完全一致 → 返回 f1, f1, Empty
	f2 := image.NewRGBA(image.Rect(0, 0, 128, 96))
	img, prev, dirty = tr.update(0, f2)
	if img != f1 || prev != f1 || !dirty.Empty() {
		t.Fatalf("静止帧应复用 f1 且 dirty 为空: same=%v dirty=%v", img == f1, dirty)
	}
	// 局部变化：仅修改 (20,30)-(40,50)
	f3 := image.NewRGBA(image.Rect(0, 0, 128, 96))
	for y := 30; y < 50; y++ {
		for x := 20; x < 40; x++ {
			off := f3.PixOffset(x, y)
			f3.Pix[off] = 200
			f3.Pix[off+3] = 255
		}
	}
	img, prev, dirty = tr.update(0, f3)
	if img != f3 || prev != f1 {
		t.Fatalf("变化帧应返回新图与旧 prev")
	}
	wantDirty := image.Rect(20, 30, 40, 50)
	if !wantDirty.In(dirty) {
		t.Fatalf("dirty=%v 未覆盖变化区域 %v", dirty, wantDirty)
	}
	// 空闲释放后下一帧重新按首帧处理
	tr.releaseAll()
	_, prev, _ = tr.update(0, f3)
	if prev != nil {
		t.Fatal("releaseAll 后 prev 应为 nil")
	}
}

func TestMacKeyCodeCaseInsensitiveAndAliases(t *testing.T) {
	cases := []struct {
		key       string
		wantCode  uint16
		wantShift bool
	}{
		{"Escape", 53, false},
		{"escape", 53, false},
		{"ESCAPE", 53, false},
		{"Space", 49, false},
		{"space", 49, false},
		{"enter", macKeyReturn, false},
		{"Super", 55, false},
		{"os", 55, false},
		{"winright", 54, false},
		{"A", 0, true},
		{"a", 0, false},
	}
	for _, tc := range cases {
		code, shift, ok := macKeyCode(tc.key)
		if !ok || code != tc.wantCode || shift != tc.wantShift {
			t.Fatalf("macKeyCode(%q)=(%d,%v,%v), want (%d,%v,true)", tc.key, code, shift, ok, tc.wantCode, tc.wantShift)
		}
	}
}
