//go:build windows

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"image/jpeg"
	"testing"
	"unsafe"
)

var pGetCursorPos = user32.NewProc("GetCursorPos")

type point struct{ X, Y int32 }

func cursorPos(t *testing.T) (int, int) {
	t.Helper()
	var p point
	if r, _, e := pGetCursorPos.Call(uintptr(unsafe.Pointer(&p))); r == 0 {
		t.Fatalf("GetCursorPos: %v", e)
	}
	return int(p.X), int(p.Y)
}

// 真实抓屏：要求在有交互桌面的会话中运行（锁屏/服务态会失败，此时跳过）。
func TestWindowsRealCapture(t *testing.T) {
	sc := NewScreenCapture(true)
	out, err := sc.Run(context.Background(), json.RawMessage(`{"max_width":800}`), nil)
	if err != nil {
		t.Skipf("当前会话无法抓屏（锁屏/非交互会话？）: %v", err)
	}
	var r ScreenCaptureResult
	if err := json.Unmarshal(out, &r); err != nil {
		t.Fatal(err)
	}
	if r.ScreenWidth <= 0 || r.ScreenHeight <= 0 || r.Width <= 0 || r.Width > 800 {
		t.Fatalf("尺寸异常: %+v", r)
	}
	if _, err := jpeg.Decode(bytes.NewReader(r.Data)); err != nil {
		t.Fatalf("JPEG 非法: %v", err)
	}
	t.Logf("抓屏 OK: 屏幕 %dx%d → 返回 %dx%d, %d 字节, 显示器数 %d", r.ScreenWidth, r.ScreenHeight, r.Width, r.Height, len(r.Data), r.Displays)
}

// 真实注入：把光标移到主屏 (0.25,0.5) 处，核对系统光标位置，随后恢复原位。
func TestWindowsRealMouseMove(t *testing.T) {
	ox, oy := cursorPos(t)
	defer winMouse("move", ox, oy, "", 0)

	rect, err := monitorRect(0)
	if err != nil {
		t.Fatal(err)
	}
	in := NewInput(true)
	if _, err := in.Run(context.Background(), json.RawMessage(`{"events":[{"type":"move","x":0.25,"y":0.5}]}`), nil); err != nil {
		t.Fatal(err)
	}
	gx, gy := cursorPos(t)
	wx, wy := toPixel(rect, 0.25, 0.5)
	if gx != wx || gy != wy {
		t.Fatalf("光标位置 (%d,%d)，期望 (%d,%d)", gx, gy, wx, wy)
	}
}

func TestWindowsResolveVK(t *testing.T) {
	cases := map[string]uint16{"Enter": 0x0D, "ArrowLeft": 0x25, "F5": 0x74, "F12": 0x7B, "Escape": 0x1B, "a": 'A', "A": 'A', "5": '5',
		"ControlRight": 0xA3, "AltRight": 0xA5, "ShiftRight": 0xA1, "MetaRight": 0x5C,
		"ScrollLock": 0x91, "PrintScreen": 0x2C, "Pause": 0x13}
	for k, want := range cases {
		if got, ok := resolveVK(k); !ok || got != want {
			t.Errorf("resolveVK(%q)=%#x,%v 期望 %#x", k, got, ok, want)
		}
	}
	if _, ok := resolveVK("NoSuchKey"); ok {
		t.Error("未知键名应返回 false")
	}
}

// 回归：listMonitors 曾每次调用都 syscall.NewCallback，Go 限制进程内回调约 2000 个，
// 5fps 抓屏+输入几分钟后就会 fatal 崩溃（被控端进程直接退出）。反复枚举远超上限次数必须不崩。
func TestWindowsListMonitorsManyCallsNoCallbackLeak(t *testing.T) {
	for i := 0; i < 5000; i++ {
		if _, err := listMonitors(); err != nil {
			t.Fatalf("第 %d 次枚举失败: %v", i, err)
		}
	}
}

// 真实窗口枚举：要求有交互桌面的会话（锁屏/服务态无法枚举，跳过）。至少应枚举出几个
// 可见顶层窗口（测试进程自身所在会话通常有任务栏、终端等），且每个都有 ID 与标题。
func TestWindowsRealListWindows(t *testing.T) {
	wins, err := winListWindows()
	if err != nil {
		t.Skipf("当前会话无法枚举窗口（锁屏/非交互会话？）: %v", err)
	}
	if len(wins) == 0 {
		t.Skip("当前桌面没有可见顶层窗口（可能是无头/最小化会话）")
	}
	for i, w := range wins {
		if w.ID == "" {
			t.Fatalf("窗口 #%d 没有 ID: %+v", i, w)
		}
		if w.Title == "" {
			t.Fatalf("窗口 #%d 没有标题（应跳过无标题窗口）: %+v", i, w)
		}
		if _, err := decodeWindowID(w.ID); err != nil {
			t.Fatalf("窗口 #%d ID 无法解码: %v", i, err)
		}
	}
	t.Logf("枚举到 %d 个窗口，首个: id=%s title=%q %dx%d @(%d,%d)",
		len(wins), wins[0].ID, wins[0].Title, wins[0].W, wins[0].H, wins[0].X, wins[0].Y)
}

// 回归：winListWindows 复用同一个 EnumWindows 回调（syscall.NewCallback 不释放），
// 反复枚举不能触发"too many callback functions"。
func TestWindowsListWindowsManyCallsNoCallbackLeak(t *testing.T) {
	for i := 0; i < 3000; i++ {
		if _, err := winListWindows(); err != nil {
			t.Fatalf("第 %d 次枚举失败: %v", i, err)
		}
	}
}

// 彩色光标：2x2 BGRA 输入，校验 BGRA→RGBA 转换正确、alpha 置满。
func TestDecodePointerShapeColor(t *testing.T) {
	// 2x2，每像素 BGRA。第 0 像素 B=1,G=2,R=3,A=0；期望输出 R=3,G=2,B=1,A=255。
	buf := make([]byte, 2*2*4)
	buf[0], buf[1], buf[2] = 1, 2, 3
	buf[4], buf[5], buf[6] = 4, 5, 6
	info := dxPointerShapeInfo{shapeType: dxShapeColor, width: 2, height: 2, pitch: 8}
	pix, w, h, ok := decodePointerShape(info, buf, uint32(len(buf)))
	if !ok || w != 2 || h != 2 || len(pix) != 16 {
		t.Fatalf("彩色解码失败: ok=%v w=%d h=%d len=%d", ok, w, h, len(pix))
	}
	if pix[0] != 3 || pix[1] != 2 || pix[2] != 1 || pix[3] != 0xff {
		t.Fatalf("像素0 RGBA = %v，期望 [3 2 1 255]", pix[0:4])
	}
	if pix[4] != 6 || pix[5] != 5 || pix[6] != 4 || pix[7] != 0xff {
		t.Fatalf("像素1 RGBA = %v，期望 [6 5 4 255]", pix[4:8])
	}
}

// 掩码彩色光标（MASKED_COLOR）：类型常量在 SDK 头文件里是 0x4（与 MONOCHROME/COLOR 不连号）。
// 用真实值构造，验证它走 32bpp 分支且 alpha=0 的像素按异或做反色，而不是落入 default 被丢弃。
func TestDecodePointerShapeMaskedColor(t *testing.T) {
	if dxShapeMaskedColor != 4 {
		t.Fatalf("dxShapeMaskedColor=%d，DXGI 头文件规定 MASKED_COLOR=0x4", dxShapeMaskedColor)
	}
	// 2x1：像素0 A=255（不反色，R=10,G=20,B=30）；像素1 A=0（异或反色）。
	buf := make([]byte, 2*1*4)
	buf[0], buf[1], buf[2], buf[3] = 30, 20, 10, 0xff
	buf[4], buf[5], buf[6], buf[7] = 0x00, 0x00, 0xFF, 0x00 // BGRA=(0,0,255,0) → 反色前 R=255
	info := dxPointerShapeInfo{shapeType: 4, width: 2, height: 1, pitch: 8}
	pix, w, h, ok := decodePointerShape(info, buf, uint32(len(buf)))
	if !ok || w != 2 || h != 1 || len(pix) != 8 {
		t.Fatalf("掩码彩色解码失败: ok=%v w=%d h=%d len=%d", ok, w, h, len(pix))
	}
	// 像素0 不反色：R=10,G=20,B=30,A=255。
	if pix[0] != 10 || pix[1] != 20 || pix[2] != 30 || pix[3] != 0xff {
		t.Fatalf("像素0 应保持原色 [10 20 30 255]，实际 %v", pix[0:4])
	}
	// 像素1 alpha=0 异或反色：R=255→0, G=0→255, B=0→255。
	if pix[4] != 0 || pix[5] != 255 || pix[6] != 255 || pix[7] != 0xff {
		t.Fatalf("像素1 应反色为 [0 255 255 255]，实际 %v", pix[4:8])
	}
}

// 单色光标：MS 文档规定缓冲区是 AND 掩码在前、XOR 掩码在后，各 Height/2 行，
// 结构体 Height 是总高（2× 单张）。这里 width=8、总 Height=2（实际 1 行），Pitch=4。
func TestDecodePointerShapeMono(t *testing.T) {
	// 8 像素宽，实际 1 行：每张 4 字节（DWORD 对齐）。AND 在前、XOR 在后，总缓冲 8 字节。
	buf := make([]byte, 8)
	buf[0] = 0b00001111 // AND 掩码（前半）
	buf[4] = 0b11110000 // XOR 颜色掩码（后半）
	info := dxPointerShapeInfo{shapeType: dxShapeMonochrome, width: 8, height: 2, pitch: 4}
	pix, w, h, ok := decodePointerShape(info, buf, uint32(len(buf)))
	// 返回的实际高度应是 h/2 = 1，而非结构体总高 2。
	if !ok || w != 8 || h != 1 || len(pix) != 8*1*4 {
		t.Fatalf("单色解码失败: ok=%v w=%d h=%d len=%d（期望 h=1,len=32）", ok, w, h, len(pix))
	}
	// 第 0 像素：AND=0(bit7 of 0x0F = 0), XOR=1(bit7 of 0xF0 = 1) → 白。
	if pix[0] != 0xff || pix[1] != 0xff || pix[2] != 0xff || pix[3] != 0xff {
		t.Fatalf("像素0 应为白（AND=0,XOR=1），实际 %v", pix[0:4])
	}
	// 第 4 像素：AND=1(bit3 of 0x0F = 1), XOR=0(bit3 of 0xF0 = 0) → 透明。
	if pix[4*4+3] != 0 {
		t.Fatalf("像素4 应为透明（AND=1,XOR=0），alpha=%d", pix[4*4+3])
	}
	for i := 0; i < w*h; i++ {
		a := pix[i*4+3]
		if a != 0 && a != 255 {
			t.Fatalf("像素 %d alpha = %d，应为 0 或 255", i, a)
		}
	}
}

// 形状尺寸非法（0 或超大）必须返回 ok=false，不能分配巨大缓冲。
func TestDecodePointerShapeRejectsBadSize(t *testing.T) {
	if _, _, _, ok := decodePointerShape(dxPointerShapeInfo{shapeType: dxShapeColor, width: 0, height: 0}, nil, 0); ok {
		t.Fatal("0x0 应拒绝")
	}
	if _, _, _, ok := decodePointerShape(dxPointerShapeInfo{shapeType: dxShapeColor, width: 9999, height: 9999}, make([]byte, 16), 16); ok {
		t.Fatal("超大尺寸应拒绝")
	}
}
