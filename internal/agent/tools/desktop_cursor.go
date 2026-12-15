package tools

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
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
	desktopCursorMagic = "RATC"
	// desktopCursorVersion 是**本进程发送**的版本：v1 不带形状。需要形状时升到 v2
	// （desktopCursorVersionV2），解码端按 pkt[4] 选解析路径，两者并存。
	desktopCursorVersion   = 1
	desktopCursorVersionV2 = 2
	// desktopCursorFrameSize 是 v1 的固定帧长（30 字节整帧，无形状尾）。
	desktopCursorFrameSize = 30
	// desktopCursorV2HeaderSize 是 v2 定长头，其后跟 shapeLen 字节的形状位图。
	desktopCursorV2HeaderSize = 34

	cursorFlagVisible  = 1 << 0 // 指针当前可见（不可见时前端应隐藏）
	cursorFlagHasShape = 1 << 1 // v2：表示帧尾带形状位图（ARGB32 位图）
	// cursorFlagHasColor v2：形状来源是彩色光标（GetFramePointerShape 的 COLOR/MASKED_COLOR），
	// 置位时前端按彩色位图绘制；未置位表示单色光标（像素已展开为黑/白/透明 RGBA）。
	cursorFlagHasColor = 1 << 2
	// cursorFlagKeepShape v2：本帧不携带位图字节（shapeLen=0），要求客户端复用上次缓存的形状。
	// 仅在对端通告 CapDeskCursorCache 时才发送，避免旧前端因不识别该位而闪烁退回默认箭头。
	cursorFlagKeepShape = 1 << 3

	// 形状段上限：1x1 到常见 48x48 单色光标约 1KB；彩色 64x64 也仅 16KB。给 64KiB 上限，
	// 既容得下较大彩色光标，又挡住对端谎报巨大 length 造成内存/带宽放大。超过即丢弃形状、
	// 退化为"画默认箭头"，绝不影响坐标帧本身。
	desktopCursorMaxShapeBytes = 64 << 10
)

// DesktopCursor 是一次光标采样。坐标用**该显示器本地物理像素**（原点=该屏左上角），
// 不是虚拟桌面坐标——前端 canvas 只对应所选显示器，用虚拟桌面坐标在副屏或原点非 0 时
// 会整体偏移。
type DesktopCursor struct {
	Display int
	Seq     uint16 // 单调递增；前端丢弃非单调帧，防止双 lane 乱序导致指针回跳
	X, Y    int32
	// HotX/HotY 是光标热点相对形状位图左上角的偏移（i16）。探测不到时为 0（热点即形状
	// 左上角）。v1 不传形状也不看热点，填 0；v2 起有效。
	HotX int16
	HotY int16
	// ScreenW/ScreenH 是该显示器的物理像素尺寸。前端据 x*画布宽/ScreenW 把物理坐标换算到
	// 缩放后的画布。光标帧可能先于首个画面帧到达（指针先动），那时前端还拿不到帧头里的
	// screen_width/height，所以由光标帧自带。
	ScreenW uint16
	ScreenH uint16
	Visible bool
	// Shape 是 v2 的光标形状位图。v1 恒为 nil。像素格式固定为 **RGBA**（每像素 4 字节，
	// 顺序 R,G,B,A，行优先、无行内填充），与浏览器 canvas 的 ImageData 内存布局一致，
	// 前端可直接 `new ImageData(new Uint8ClampedArray(...), w, h)` 免去逐像素转换。
	// ShapeW/ShapeH 是其尺寸；ShapeColor 表示来源是否彩色（false=单色光标，像素只有
	// 黑/白/透明三态）。前端据此用 putImageData/drawImage 叠画。
	Shape      []byte
	ShapeW     int
	ShapeH     int
	ShapeColor bool
	// KeepShape 为 true 时（v2 紧凑帧，34 字节），本帧不附带像素，通知客户端复用已缓存的形状。
	KeepShape bool
}

// CursorShapeInfo 是一次光标形状采样：RGBA 位图（行优先、无行内填充，与 canvas ImageData
// 布局一致）、热点偏移、来源是否彩色。由 DesktopOps.CursorShape 返回，推流层据此编码 v2 帧。
type CursorShapeInfo struct {
	W, H  int
	Pix   []byte // RGBA，长度必须 == W*H*4
	HotX  int16
	HotY  int16
	Color bool
}

// shapeHashOf 计算光标形状的哈希，用于"形状未变不重发"。无形状时返回 0。用 FNV-1a，
// 纳入宽高、热点偏移、彩色标记与 RGBA 像素字节：即使像素相同但热点改变也能识别重发。
func shapeHashOf(s CursorShapeInfo, has bool) uint64 {
	if !has {
		return 0
	}
	h := fnv.New64a()
	var hdr [13]byte
	binary.BigEndian.PutUint32(hdr[0:4], uint32(s.W))
	binary.BigEndian.PutUint32(hdr[4:8], uint32(s.H))
	binary.BigEndian.PutUint16(hdr[8:10], uint16(s.HotX))
	binary.BigEndian.PutUint16(hdr[10:12], uint16(s.HotY))
	if s.Color {
		hdr[12] = 1
	}
	h.Write(hdr[:])
	h.Write(s.Pix)
	return h.Sum64()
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

// EncodeDesktopCursorFrameV2 把一次带形状或复用缓存形状的光标采样编码成 v2 RATC 帧。
//
// 布局（v2，34 字节定长头 + shapeLen 字节形状位图）：
//
//	0-3    "RATC"
//	4      版本(2)
//	5      flags（bit0=可见, bit1=含形状, bit2=彩色ARGB32, bit3=复用客户端已缓存形状）
//	6      形状宽（u8，像素，0=无形状/复用）
//	7      形状高（u8）
//	8-11   display（u32）
//	12-13  seq（u16）
//	14-17  x（i32，显示器本地物理像素）
//	18-21  y（i32）
//	22-23  热点 x（i16）
//	24-25  热点 y（i16）
//	26-27  显示器物理宽（u16）
//	28-29  显示器物理高（u16）
//	30-33  shapeLen（u32，其后紧跟 shapeLen 字节 RGBA 位图，行优先、无行内填充；KeepShape 时为 0）
//
// 当 c.KeepShape 为 true 且 c.Shape == nil 时，输出 34 字节紧凑 v2 帧（仅更新坐标并要求客户端复用上次形状）。
// 否则按携带新形状编码：任一条件不满足（宽高 >255、shapeLen 超上限、长宽与 shapeLen 不自洽、像素为空）
// 都整帧退回 v1，保证坐标这一核心能力始终可用。
func EncodeDesktopCursorFrameV2(c DesktopCursor) []byte {
	if c.KeepShape && c.Shape == nil {
		out := make([]byte, desktopCursorV2HeaderSize)
		copy(out[0:4], desktopCursorMagic)
		out[4] = desktopCursorVersionV2
		flags := uint8(cursorFlagKeepShape)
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
		// out[30:34] shapeLen = 0
		return out
	}
	shapeOK := c.Shape != nil && c.ShapeW > 0 && c.ShapeH > 0 &&
		c.ShapeW <= 255 && c.ShapeH <= 255 &&
		len(c.Shape) == c.ShapeW*c.ShapeH*4 && len(c.Shape) <= desktopCursorMaxShapeBytes
	if !shapeOK {
		// 形状不可用：退回 v1，别因为形状异常把坐标也丢了。
		return EncodeDesktopCursorFrame(c)
	}
	total := desktopCursorV2HeaderSize + len(c.Shape)
	out := make([]byte, total)
	copy(out[0:4], desktopCursorMagic)
	out[4] = desktopCursorVersionV2
	flags := uint8(0)
	if c.Visible {
		flags |= cursorFlagVisible
	}
	flags |= cursorFlagHasShape
	if c.ShapeColor {
		flags |= cursorFlagHasColor
	}
	out[5] = flags
	out[6] = uint8(c.ShapeW)
	out[7] = uint8(c.ShapeH)
	binary.BigEndian.PutUint32(out[8:12], uint32(c.Display))
	binary.BigEndian.PutUint16(out[12:14], c.Seq)
	binary.BigEndian.PutUint32(out[14:18], uint32(c.X))
	binary.BigEndian.PutUint32(out[18:22], uint32(c.Y))
	binary.BigEndian.PutUint16(out[22:24], uint16(c.HotX))
	binary.BigEndian.PutUint16(out[24:26], uint16(c.HotY))
	binary.BigEndian.PutUint16(out[26:28], c.ScreenW)
	binary.BigEndian.PutUint16(out[28:30], c.ScreenH)
	binary.BigEndian.PutUint32(out[30:34], uint32(len(c.Shape)))
	copy(out[desktopCursorV2HeaderSize:], c.Shape)
	return out
}

// IsDesktopCursorFrame 报告一个包是否是 RATC 光标帧。前端/重排层只需看魔数。
func IsDesktopCursorFrame(pkt []byte) bool {
	return len(pkt) >= desktopCursorFrameSize && pkt[0] == 'R' && pkt[1] == 'A' && pkt[2] == 'T' && pkt[3] == 'C'
}

// DecodeDesktopCursorFrame 解析 RATC 帧（v1 或 v2），校验魔数、版本与长度。
func DecodeDesktopCursorFrame(pkt []byte) (DesktopCursor, error) {
	if len(pkt) < desktopCursorFrameSize {
		return DesktopCursor{}, fmt.Errorf("cursor frame too short: %d", len(pkt))
	}
	if !IsDesktopCursorFrame(pkt) {
		return DesktopCursor{}, errors.New("invalid cursor frame magic")
	}
	switch pkt[4] {
	case desktopCursorVersion:
		return decodeDesktopCursorV1(pkt)
	case desktopCursorVersionV2:
		return decodeDesktopCursorV2(pkt)
	}
	return DesktopCursor{}, fmt.Errorf("unsupported cursor frame version: %d", pkt[4])
}

func decodeDesktopCursorV1(pkt []byte) (DesktopCursor, error) {
	flags := pkt[5]
	// v1 没有形状数据。若对端（被控端不可信）在 v1 帧上置了"含形状"位，说明它讲的是别的
	// 格式约定——直接拒绝，不能拿保留字段瞎猜宽高去越界读。
	if flags&cursorFlagHasShape != 0 {
		return DesktopCursor{}, errors.New("cursor frame claims shape but v1 has no shape section")
	}
	return DesktopCursor{
		Display: int(binary.BigEndian.Uint32(pkt[8:12])),
		Seq:     binary.BigEndian.Uint16(pkt[12:14]),
		X:       int32(binary.BigEndian.Uint32(pkt[14:18])),
		Y:       int32(binary.BigEndian.Uint32(pkt[18:22])),
		HotX:    int16(binary.BigEndian.Uint16(pkt[22:24])),
		HotY:    int16(binary.BigEndian.Uint16(pkt[24:26])),
		ScreenW: binary.BigEndian.Uint16(pkt[26:28]),
		ScreenH: binary.BigEndian.Uint16(pkt[28:30]),
		Visible: flags&cursorFlagVisible != 0,
	}, nil
}

func decodeDesktopCursorV2(pkt []byte) (DesktopCursor, error) {
	if len(pkt) < desktopCursorV2HeaderSize {
		return DesktopCursor{}, fmt.Errorf("cursor v2 frame too short: %d", len(pkt))
	}
	flags := pkt[5]
	c := DesktopCursor{
		Display:    int(binary.BigEndian.Uint32(pkt[8:12])),
		Seq:        binary.BigEndian.Uint16(pkt[12:14]),
		X:          int32(binary.BigEndian.Uint32(pkt[14:18])),
		Y:          int32(binary.BigEndian.Uint32(pkt[18:22])),
		HotX:       int16(binary.BigEndian.Uint16(pkt[22:24])),
		HotY:       int16(binary.BigEndian.Uint16(pkt[24:26])),
		ScreenW:    binary.BigEndian.Uint16(pkt[26:28]),
		ScreenH:    binary.BigEndian.Uint16(pkt[28:30]),
		Visible:    flags&cursorFlagVisible != 0,
		ShapeColor: flags&cursorFlagHasColor != 0,
		KeepShape:  flags&cursorFlagKeepShape != 0,
	}
	if flags&cursorFlagHasShape == 0 {
		c.ShapeColor = false
		return c, nil // 声明了 v2 但没带形状（或 KeepShape 复用）：只有坐标，合法
	}
	shapeW := int(pkt[6])
	shapeH := int(pkt[7])
	shapeLen := int(binary.BigEndian.Uint32(pkt[30:34]))
	// 对端不可信：逐项校验，任何不自洽都丢弃形状只保留坐标，绝不越界切片。
	if shapeW <= 0 || shapeH <= 0 || shapeLen <= 0 ||
		shapeLen > desktopCursorMaxShapeBytes || shapeLen != shapeW*shapeH*4 ||
		desktopCursorV2HeaderSize+shapeLen > len(pkt) {
		c.ShapeColor = false
		return c, nil
	}
	c.ShapeW, c.ShapeH = shapeW, shapeH
	c.Shape = pkt[desktopCursorV2HeaderSize : desktopCursorV2HeaderSize+shapeLen]
	return c, nil
}
