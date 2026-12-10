package tools

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// 桌面光标帧（魔数 RATC）：与画面帧 RATF 共用同一条 chunked HTTP 流与 [4B 长度][body]
// 外框，但魔数不同。前端在解析画面帧之前先判魔数，RATC 走独立分支。
//
// 为什么不把光标塞进画面帧头：画面帧头 36 字节已经排满，放不下坐标、热点的形状；而且
// 纯光标移动时画面本身没有变化，本来就不会产生画面帧。
//
// 兼容性硬约束：旧前端 deskParseBinaryFrame 遇到不认识的魔数会**直接终止整条流**（黑屏）。
// 所以后端只在 help 通告了 CapDeskCursor 时才发 RATC（见 Session.DeskCursor）。
const (
	desktopCursorMagic   = "RATC"
	desktopCursorVersion = 1
	// desktopCursorFrameSize 是 v1 的固定帧长（30 字节整帧，无形状尾）。
	desktopCursorFrameSize = 30

	cursorFlagVisible  = 1 << 0 // 指针当前可见（不可见时前端应隐藏）
	cursorFlagHasShape = 1 << 1 // 预留：v1 不允许置位（带形状留给 v2），解码端见到即拒
)

// DesktopCursor 是一次光标采样。坐标用**该显示器本地物理像素**（原点=该屏左上角），
// 不是虚拟桌面坐标——前端 canvas 只对应所选显示器，用虚拟桌面坐标在副屏或原点非 0 时
// 会整体偏移。
type DesktopCursor struct {
	Display int
	Seq     uint16 // 单调递增；前端丢弃非单调帧，防止双 lane 乱序导致指针回跳
	X, Y    int32
	HotX    int16 // 热点（P2 用；P1 填 0）
	HotY    int16
	// ScreenW/ScreenH 是该显示器的物理像素尺寸。前端据 x*画布宽/ScreenW 把物理坐标换算到
	// 缩放后的画布。光标帧可能先于首个画面帧到达（指针先动），那时前端还拿不到帧头里的
	// screen_width/height，所以由光标帧自带。
	ScreenW uint16
	ScreenH uint16
	Visible bool
	// Shape 预留给 v2 的 ARGB 光标形状；v1 不传输，恒为 nil（编码器忽略它，解码器拒绝
	// 任何置了"含形状"位的 v1 帧）。
	Shape []byte
}

// EncodeDesktopCursorFrame 把一次光标采样编码成 RATC 帧。
//
// 布局（v1，固定 30 字节）：
//
//	0-3   "RATC"
//	4     版本(1)
//	5     flags（bit0=可见）
//	6-7   保留
//	8-11  display（u32）
//	12-13 seq（u16）
//	14-17 x（i32）
//	18-21 y（i32）
//	22-23 热点 x（i16，P2 用）
//	24-25 热点 y（i16，P2 用）
//	26-27 显示器物理宽（u16）
//	28-29 显示器物理高（u16）
//
// v1 不带形状数据。形态（shape）留给 v2：真要做时升版本号并重新排布帧头，
// 不复用 v1 的保留字节——否则就是「同一版本号两套格式」，解码端必然错配。
func EncodeDesktopCursorFrame(c DesktopCursor) []byte {
	out := make([]byte, desktopCursorFrameSize)
	copy(out[0:4], desktopCursorMagic)
	out[4] = desktopCursorVersion
	flags := uint8(0)
	if c.Visible {
		flags |= cursorFlagVisible
	}
	out[5] = flags
	binary.BigEndian.PutUint32(out[8:12], uint32(c.Display))
	binary.BigEndian.PutUint16(out[12:14], c.Seq)
	binary.BigEndian.PutUint32(out[14:18], uint32(c.X))
	binary.BigEndian.PutUint32(out[18:22], uint32(c.Y))
	binary.BigEndian.PutUint16(out[22:24], uint16(c.HotX))
	binary.BigEndian.PutUint16(out[24:26], uint16(c.HotY))
	binary.BigEndian.PutUint16(out[26:28], c.ScreenW)
	binary.BigEndian.PutUint16(out[28:30], c.ScreenH)
	return out
}

// IsDesktopCursorFrame 报告一个包是否是 RATC 光标帧。前端/重排层只需看魔数。
func IsDesktopCursorFrame(pkt []byte) bool {
	return len(pkt) >= desktopCursorFrameSize && pkt[0] == 'R' && pkt[1] == 'A' && pkt[2] == 'T' && pkt[3] == 'C'
}

// DecodeDesktopCursorFrame 解析 RATC 帧，校验魔数、版本与长度。
func DecodeDesktopCursorFrame(pkt []byte) (DesktopCursor, error) {
	if len(pkt) < desktopCursorFrameSize {
		return DesktopCursor{}, fmt.Errorf("cursor frame too short: %d", len(pkt))
	}
	if !IsDesktopCursorFrame(pkt) {
		return DesktopCursor{}, errors.New("invalid cursor frame magic")
	}
	if pkt[4] != desktopCursorVersion {
		return DesktopCursor{}, fmt.Errorf("unsupported cursor frame version: %d", pkt[4])
	}
	flags := pkt[5]
	c := DesktopCursor{
		Display: int(binary.BigEndian.Uint32(pkt[8:12])),
		Seq:     binary.BigEndian.Uint16(pkt[12:14]),
		X:       int32(binary.BigEndian.Uint32(pkt[14:18])),
		Y:       int32(binary.BigEndian.Uint32(pkt[18:22])),
		HotX:    int16(binary.BigEndian.Uint16(pkt[22:24])),
		HotY:    int16(binary.BigEndian.Uint16(pkt[24:26])),
		ScreenW: binary.BigEndian.Uint16(pkt[26:28]),
		ScreenH: binary.BigEndian.Uint16(pkt[28:30]),
		Visible: flags&cursorFlagVisible != 0,
	}
	// v1 没有形状数据。若对端（被控端不可信）在 v1 帧上置了"含形状"位，说明它讲的是别的
	// 格式约定——直接拒绝，不能拿保留字段瞎猜宽高去越界读。
	if flags&cursorFlagHasShape != 0 {
		return DesktopCursor{}, errors.New("cursor frame claims shape but v1 has no shape section")
	}
	return c, nil
}
