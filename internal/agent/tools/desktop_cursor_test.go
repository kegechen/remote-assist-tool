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
