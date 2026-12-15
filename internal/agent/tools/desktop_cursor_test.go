package tools

import (
	"encoding/binary"
	"testing"
)

// TestDesktopCursorRoundTrip 锁定光标帧的字节布局：编解码必须对称，且魔数与画面帧
// RATF 不同——前端靠魔数分流，写错一位就会被当成坏画面帧直接终止整条流。
func TestDesktopCursorRoundTrip(t *testing.T) {
	in := DesktopCursor{Display: 3, Seq: 42, X: -12, Y: 700, HotX: 1, HotY: 2, ScreenW: 1920, ScreenH: 1080, Visible: true}
	pkt := EncodeDesktopCursorFrame(in)
	if string(pkt[0:4]) != "RATC" {
		t.Fatalf("魔数 = %q", pkt[0:4])
	}
	if IsDesktopCursorFrame(pkt) != true {
		t.Fatal("IsDesktopCursorFrame 未识别自己编码的帧")
	}
	if IsDesktopCursorFrame([]byte("RATF....")) {
		t.Fatal("画面帧不应被识别为光标帧")
	}
	out, err := DecodeDesktopCursorFrame(pkt)
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if out.Display != in.Display || out.Seq != in.Seq || out.X != in.X || out.Y != in.Y ||
		out.HotX != in.HotX || out.HotY != in.HotY || out.ScreenW != in.ScreenW ||
		out.ScreenH != in.ScreenH || out.Visible != in.Visible {
		t.Fatalf("往返不一致: in=%+v out=%+v", in, out)
	}
	if len(out.Shape) != 0 {
		t.Fatalf("P1 不带形状，实际 %d 字节", len(out.Shape))
	}
}

// TestDesktopCursorInvisibleFlag 不可见位必须如实反映到线上字节：前端据此隐藏指针。
func TestDesktopCursorInvisibleFlag(t *testing.T) {
	pkt := EncodeDesktopCursorFrame(DesktopCursor{Visible: false})
	if pkt[5]&cursorFlagVisible != 0 {
		t.Fatal("Visible=false 却置了可见位")
	}
	out, err := DecodeDesktopCursorFrame(pkt)
	if err != nil {
		t.Fatal(err)
	}
	if out.Visible {
		t.Fatal("解码后 Visible 应为 false")
	}
}

// TestDesktopCursorRejectsBadFrames 坏帧必须报错而不是越界：被控端不可信。
func TestDesktopCursorRejectsBadFrames(t *testing.T) {
	if _, err := DecodeDesktopCursorFrame([]byte("RATC")); err == nil {
		t.Fatal("过短帧应报错")
	}
	short := EncodeDesktopCursorFrame(DesktopCursor{})
	short[4] = 99
	if _, err := DecodeDesktopCursorFrame(short); err == nil {
		t.Fatal("版本不符应报错")
	}
	// v1 不支持形状：任何置了"含形状"位的帧都拒绝，不能拿保留字段瞎猜宽高去越界读。
	bad := EncodeDesktopCursorFrame(DesktopCursor{ScreenW: 100, ScreenH: 100})
	bad[5] |= cursorFlagHasShape
	if _, err := DecodeDesktopCursorFrame(bad); err == nil {
		t.Fatal("v1 置了含形状位应报错")
	}
	// 极端宽高同理拒绝（不能因为声明 65535x65535 就尝试读形状）。
	huge := EncodeDesktopCursorFrame(DesktopCursor{ScreenW: 65535, ScreenH: 65535})
	huge[5] |= cursorFlagHasShape
	if _, err := DecodeDesktopCursorFrame(huge); err == nil {
		t.Fatal("置了含形状位的大尺寸帧应报错")
	}
}

// TestDesktopCursorFrameIsFixedSize v1 帧长恒为 30 字节：编码器绝不追加形状尾。
func TestDesktopCursorFrameIsFixedSize(t *testing.T) {
	pkt := EncodeDesktopCursorFrame(DesktopCursor{Shape: []byte{1, 2, 3, 4}})
	if len(pkt) != desktopCursorFrameSize {
		t.Fatalf("v1 帧长应恒为 %d，实际 %d", desktopCursorFrameSize, len(pkt))
	}
	if pkt[5]&cursorFlagHasShape != 0 {
		t.Fatal("编码器不应为 v1 置含形状位")
	}
}

// 交叉校验：光标帧的 display/seq 与画面帧用同一套口径（u32/u16 大端），
// 免得前端一处按小端解析另一处按大端。
func TestDesktopCursorEndianness(t *testing.T) {
	pkt := EncodeDesktopCursorFrame(DesktopCursor{Display: 0x01020304, Seq: 0x0506})
	if got := binary.BigEndian.Uint32(pkt[8:12]); got != 0x01020304 {
		t.Fatalf("display 大端 = %x", got)
	}
	if got := binary.BigEndian.Uint16(pkt[12:14]); got != 0x0506 {
		t.Fatalf("seq 大端 = %x", got)
	}
}

// v2 带形状：编解码对称，形状像素原样往返，热点/彩色位保留。
func TestDesktopCursorV2RoundTrip(t *testing.T) {
	pix := make([]byte, 2*2*4)
	for i := range pix {
		pix[i] = byte(i * 7)
	}
	in := DesktopCursor{Display: 1, Seq: 9, X: 100, Y: 50, HotX: 3, HotY: 4,
		ScreenW: 1920, ScreenH: 1080, Visible: true,
		ShapeW: 2, ShapeH: 2, Shape: pix, ShapeColor: true}
	pkt := EncodeDesktopCursorFrameV2(in)
	if pkt[4] != desktopCursorVersionV2 {
		t.Fatalf("版本 = %d，期望 2", pkt[4])
	}
	if pkt[5]&cursorFlagHasShape == 0 {
		t.Fatal("v2 应置含形状位")
	}
	if pkt[5]&cursorFlagHasColor == 0 {
		t.Fatal("ShapeColor=true 应置彩色位")
	}
	if !IsDesktopCursorFrame(pkt) {
		t.Fatal("IsDesktopCursorFrame 未识别 v2 帧")
	}
	out, err := DecodeDesktopCursorFrame(pkt)
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if out.Display != in.Display || out.Seq != in.Seq || out.X != in.X || out.Y != in.Y ||
		out.HotX != in.HotX || out.HotY != in.HotY || out.ScreenW != in.ScreenW ||
		out.ScreenH != in.ScreenH || !out.Visible {
		t.Fatalf("坐标往返不一致: in=%+v out=%+v", in, out)
	}
	if out.ShapeW != 2 || out.ShapeH != 2 || !out.ShapeColor {
		t.Fatalf("形状元数据不一致: %+v", out)
	}
	if len(out.Shape) != len(pix) {
		t.Fatalf("形状长度 = %d，期望 %d", len(out.Shape), len(pix))
	}
	for i := range pix {
		if out.Shape[i] != pix[i] {
			t.Fatalf("形状像素 %d = %d，期望 %d", i, out.Shape[i], pix[i])
		}
	}
}

// v2 形状非法（长度与长宽不自洽）时退回 v1 帧，坐标不丢。
func TestDesktopCursorV2BadShapeFallsBack(t *testing.T) {
	// 声明 2x2 但只给 3 字节像素：不自洽，应退回 v1。
	pkt := EncodeDesktopCursorFrameV2(DesktopCursor{ShapeW: 2, ShapeH: 2, Shape: []byte{1, 2, 3}})
	if pkt[4] != desktopCursorVersion {
		t.Fatalf("非法形状应退回 v1，实际版本 %d", pkt[4])
	}
	out, err := DecodeDesktopCursorFrame(pkt)
	if err != nil {
		t.Fatalf("退回 v1 后解码失败: %v", err)
	}
	if len(out.Shape) != 0 {
		t.Fatal("v1 帧不应带形状")
	}
}

// v2 解码对不可信对端要稳：谎报 shapeLen 超上限/越界时只丢形状留坐标，绝不越界。
func TestDesktopCursorV2RejectsOversizeShape(t *testing.T) {
	// 构造一个 header 声称 shapeLen 巨大的 v2 帧（实际只有 header）。
	base := EncodeDesktopCursorFrameV2(DesktopCursor{ShapeW: 2, ShapeH: 2, Shape: make([]byte, 16)})
	if base[4] != desktopCursorVersionV2 {
		t.Fatal("前置条件：应先得到 v2 帧")
	}
	hdr := make([]byte, desktopCursorV2HeaderSize)
	copy(hdr, base[:desktopCursorV2HeaderSize])
	binary.BigEndian.PutUint32(hdr[30:34], 0xFFFFFF) // 谎报巨大 shapeLen
	out, err := DecodeDesktopCursorFrame(hdr)
	if err != nil {
		t.Fatalf("谎报长度不应直接报错（应只丢形状）: %v", err)
	}
	if len(out.Shape) != 0 {
		t.Fatal("越界/超限形状应被丢弃")
	}
	// 坐标部分照常可解（证明只是丢了形状，没影响帧本身）。
	if out.Seq != binary.BigEndian.Uint16(base[12:14]) {
		t.Fatalf("丢弃形状后坐标元数据未保留: seq=%d", out.Seq)
	}
	if out.ShapeColor {
		t.Fatal("丢弃形状后 ShapeColor 应归零")
	}
}

// v2 KEEP_SHAPE 紧凑帧：不携带像素（仅 34 字节），客户端复用上次缓存的形状。
func TestDesktopCursorV2KeepShapeRoundTrip(t *testing.T) {
	in := DesktopCursor{
		Display: 0, Seq: 77, X: 320, Y: 240, HotX: 4, HotY: 5,
		ScreenW: 1920, ScreenH: 1080, Visible: true, KeepShape: true,
	}
	pkt := EncodeDesktopCursorFrameV2(in)
	if len(pkt) != desktopCursorV2HeaderSize {
		t.Fatalf("KeepShape 帧长应为 %d 字节，实际 %d", desktopCursorV2HeaderSize, len(pkt))
	}
	out, err := DecodeDesktopCursorFrame(pkt)
	if err != nil {
		t.Fatalf("KeepShape 解码失败: %v", err)
	}
	if !out.KeepShape || len(out.Shape) != 0 || out.X != 320 || out.Y != 240 || !out.Visible {
		t.Fatalf("KeepShape 往返不一致: %+v", out)
	}
}

// shapeHashOf 必须纳入 HotX/HotY/Color，避免同像素不同热点被误判为形状未变。
func TestShapeHashIncludesHotspotAndColor(t *testing.T) {
	pix := make([]byte, 16)
	h1 := shapeHashOf(CursorShapeInfo{W: 2, H: 2, Pix: pix, HotX: 0, HotY: 0, Color: true}, true)
	h2 := shapeHashOf(CursorShapeInfo{W: 2, H: 2, Pix: pix, HotX: 1, HotY: 0, Color: true}, true)
	h3 := shapeHashOf(CursorShapeInfo{W: 2, H: 2, Pix: pix, HotX: 0, HotY: 0, Color: false}, true)
	if h1 == h2 {
		t.Fatal("HotX 变化时 shapeHashOf 不得碰撞")
	}
	if h1 == h3 {
		t.Fatal("Color 标记变化时 shapeHashOf 不得碰撞")
	}
}
