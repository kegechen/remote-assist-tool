package tools

import (
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"strings"
)

// Wayland SHM 像素格式常量（wayland.xml wl_shm_format）。
const (
	wlShmFormatARGB8888 uint32 = 0
	wlShmFormatXRGB8888 uint32 = 1
	wlShmFormatXBGR8888 uint32 = 0x34324258 // 'X','B','2','4'
	wlShmFormatABGR8888 uint32 = 0x34324241 // 'A','B','2','4'

	uinputAbsMax int32 = 32767
)

// wlAppendUint32 向 Wayland wire payload 追加小端 uint32。
func wlAppendUint32(b []byte, v uint32) []byte {
	return binary.LittleEndian.AppendUint32(b, v)
}

// wlAppendInt32 向 Wayland wire payload 追加小端 int32。
func wlAppendInt32(b []byte, v int32) []byte {
	return binary.LittleEndian.AppendUint32(b, uint32(v))
}

// wlAppendString 向 Wayland wire payload 追加 NUL 结尾且 4 字节对齐的字符串。
func wlAppendString(b []byte, s string) []byte {
	n := uint32(len(s) + 1)
	b = binary.LittleEndian.AppendUint32(b, n)
	b = append(b, s...)
	b = append(b, 0)
	for len(b)%4 != 0 {
		b = append(b, 0)
	}
	return b
}

// wlEncodeMsg 按 Wayland wire 协议打包消息：[objectID:4][opcode:2][size:2][payload...]。
func wlEncodeMsg(objID uint32, opcode uint16, payload []byte) []byte {
	size := 8 + len(payload)
	if pad := size % 4; pad != 0 {
		size += 4 - pad
	}
	out := make([]byte, size)
	binary.LittleEndian.PutUint32(out[0:4], objID)
	binary.LittleEndian.PutUint16(out[4:6], opcode)
	binary.LittleEndian.PutUint16(out[6:8], uint16(size))
	copy(out[8:], payload)
	return out
}

// wlDecodeHeader 解析 8 字节 Wayland wire 消息头。
func wlDecodeHeader(b []byte) (objID uint32, opcode, size uint16, err error) {
	if len(b) < 8 {
		return 0, 0, 0, errors.New("wayland message header truncated")
	}
	objID = binary.LittleEndian.Uint32(b[0:4])
	opcode = binary.LittleEndian.Uint16(b[4:6])
	size = binary.LittleEndian.Uint16(b[6:8])
	if size < 8 || size%4 != 0 {
		return 0, 0, 0, fmt.Errorf("invalid wayland message size: %d", size)
	}
	return objID, opcode, size, nil
}

func wlReadUint32(b []byte) (uint32, []byte, bool) {
	if len(b) < 4 {
		return 0, nil, false
	}
	return binary.LittleEndian.Uint32(b[:4]), b[4:], true
}

func wlReadInt32(b []byte) (int32, []byte, bool) {
	v, rest, ok := wlReadUint32(b)
	return int32(v), rest, ok
}

func wlReadString(b []byte) (string, []byte, bool) {
	n, rest, ok := wlReadUint32(b)
	if !ok || n == 0 {
		return "", rest, ok
	}
	padded := int((n + 3) &^ 3)
	if len(rest) < padded {
		return "", nil, false
	}
	s := string(rest[:n-1]) // 去掉结尾 NUL
	return s, rest[padded:], true
}

// wlShmConvertToRGBA 将 Wayland SHM 缓冲转为 image.RGBA（支持 XRGB/ARGB/XBGR/ABGR 与 Y 翻转）。
func wlShmConvertToRGBA(dst *image.RGBA, src []byte, stride int, format uint32, yInvert bool) error {
	w, h := dst.Bounds().Dx(), dst.Bounds().Dy()
	if w <= 0 || h <= 0 || stride < w*4 || len(src) < stride*(h-1)+w*4 {
		return fmt.Errorf("wayland shm buffer too small: len=%d stride=%d (%dx%d)", len(src), stride, w, h)
	}
	var rIdx, gIdx, bIdx int
	switch format {
	case wlShmFormatXRGB8888, wlShmFormatARGB8888:
		rIdx, gIdx, bIdx = 2, 1, 0 // 小端内存顺序 B, G, R, A/X
	case wlShmFormatXBGR8888, wlShmFormatABGR8888:
		rIdx, gIdx, bIdx = 0, 1, 2 // 小端内存顺序 R, G, B, A/X
	default:
		return fmt.Errorf("unsupported wayland shm pixel format: 0x%08x", format)
	}
	parallelRows(h, 64, func(lo, hi int) {
		for y := lo; y < hi; y++ {
			sy := y
			if yInvert {
				sy = h - 1 - y
			}
			sRow := src[sy*stride : sy*stride+w*4]
			dRow := dst.Pix[y*dst.Stride : y*dst.Stride+w*4]
			for x := 0; x < w; x++ {
				si, di := x*4, x*4
				dRow[di+0] = sRow[si+rIdx]
				dRow[di+1] = sRow[si+gIdx]
				dRow[di+2] = sRow[si+bIdx]
				dRow[di+3] = 255
			}
		}
	})
	return nil
}

// uinputAbsCoord 将虚拟桌面坐标映射到 [0, uinputAbsMax] 的绝对轴值。
func uinputAbsCoord(pos, minPos, size int) int32 {
	if size <= 1 {
		return 0
	}
	rel := pos - minPos
	if rel <= 0 {
		return 0
	}
	if rel >= size-1 {
		return uinputAbsMax
	}
	return int32(int64(rel) * int64(uinputAbsMax) / int64(size-1))
}

// chooseLinuxBackendKind 按环境变量、会话类型与实际 socket 可用性决定 Linux 桌面后端。
func chooseLinuxBackendKind(override, sessionType, displayEnv string, waylandSocketReady bool) string {
	switch strings.ToLower(strings.TrimSpace(override)) {
	case "wayland", "wlr":
		return "wayland"
	case "x11":
		return "x11"
	}
	if waylandSocketReady {
		if strings.EqualFold(sessionType, "wayland") || displayEnv == "" {
			return "wayland"
		}
	}
	return "x11"
}

// pickWaylandSocketName 从 WAYLAND_DISPLAY 或 XDG_RUNTIME_DIR 目录项中挑选最合适的 Wayland socket。
func pickWaylandSocketName(envDisplay string, entries []string) string {
	if s := strings.TrimSpace(envDisplay); s != "" {
		return s
	}
	// 1. 优先标准 wayland-0，其次任意 wayland-*（排除 .lock）
	var fallbackWL, treeland string
	for _, name := range entries {
		if strings.HasSuffix(name, ".lock") {
			continue
		}
		if name == "wayland-0" {
			return name
		}
		if strings.HasPrefix(name, "wayland-") && fallbackWL == "" {
			fallbackWL = name
		}
		if name == "treeland.socket" {
			treeland = name
		}
	}
	if fallbackWL != "" {
		return fallbackWL
	}
	if treeland != "" {
		return treeland
	}
	return "wayland-0"
}

// evdevKeyTable 映射浏览器 KeyboardEvent.key 到 Linux input-event-codes.h 标准 KEY_* 码值。
var evdevKeyTable = map[string]uint16{
	"Escape": 1, "1": 2, "2": 3, "3": 4, "4": 5, "5": 6, "6": 7, "7": 8, "8": 9, "9": 10, "0": 11,
	"-": 12, "=": 13, "Backspace": 14, "Tab": 15,
	"q": 16, "w": 17, "e": 18, "r": 19, "t": 20, "y": 21, "u": 22, "i": 23, "o": 24, "p": 25,
	"[": 26, "]": 27, "Enter": 28, "Control": 29, "ControlLeft": 29,
	"a": 30, "s": 31, "d": 32, "f": 33, "g": 34, "h": 35, "j": 36, "k": 37, "l": 38,
	";": 39, "'": 40, "`": 41, "Shift": 42, "ShiftLeft": 42, "\\": 43,
	"z": 44, "x": 45, "c": 46, "v": 47, "b": 48, "n": 49, "m": 50,
	",": 51, ".": 52, "/": 53, "ShiftRight": 54, "Alt": 56, "AltLeft": 56, " ": 57, "Space": 57,
	"CapsLock": 58,
	"F1":       59, "F2": 60, "F3": 61, "F4": 62, "F5": 63, "F6": 64, "F7": 65, "F8": 66, "F9": 67, "F10": 68,
	"NumLock": 69, "ScrollLock": 70, "PrintScreen": 99, "Pause": 119, "F11": 87, "F12": 88,
	"ControlRight": 97, "AltRight": 100,
	"Home": 102, "ArrowUp": 103, "PageUp": 104, "ArrowLeft": 105, "ArrowRight": 106,
	"End": 107, "ArrowDown": 108, "PageDown": 109, "Insert": 110, "Delete": 111,
	"Meta": 125, "MetaLeft": 125, "MetaRight": 126, "ContextMenu": 127,
	"Esc": 1, "Spacebar": 57, "Ctrl": 29, "CtrlRight": 97, "Option": 56, "OptionRight": 100,
	"Command": 125, "CommandRight": 126, "OS": 125, "Super": 125, "SuperLeft": 125, "SuperRight": 126,
	"WinLeft": 125, "WinRight": 126,
}

var evdevKeyTableLower = func() map[string]uint16 {
	m := make(map[string]uint16, len(evdevKeyTable))
	for k, v := range evdevKeyTable {
		m[strings.ToLower(k)] = v
	}
	return m
}()

func evdevKeycodeForKey(name string) (uint16, bool) {
	if kc, ok := evdevKeyTable[name]; ok {
		return kc, true
	}
	if kc, ok := evdevKeyTableLower[strings.ToLower(name)]; ok {
		return kc, true
	}
	return 0, false
}

// uinputWheelSteps 将前端滚轮 delta（每 120 为一格，正值向下、负值向上）换算为
// Linux evdev REL_WHEEL 步幅（负值向下、正值向上）。delta == 0 返回 0 表示不发送，
// 非零时四舍五入至至少 1 格且上限 10 格，还原真实滚轮速度并防止异常巨值。
func uinputWheelSteps(delta int) int32 {
	if delta == 0 {
		return 0
	}
	abs := delta
	if abs < 0 {
		abs = -abs
	}
	steps := (abs + 60) / 120
	if steps < 1 {
		steps = 1
	}
	if steps > 10 {
		steps = 10
	}
	if delta > 0 {
		return -int32(steps)
	}
	return int32(steps)
}

// wlBuildUnicodeKeymap 构造单键 XKB keymap（NUL 结尾），将 keycode 9 (evdev 1) 映射到任意 Unicode 码点。
// 供 zwp_virtual_keyboard_v1 在 Wayland 合成器下原生输入中文、全角符号或任意 Unicode 字符。
func wlBuildUnicodeKeymap(r rune) []byte {
	s := fmt.Sprintf("xkb_keymap {\n"+
		"xkb_keycodes \"(unnamed)\" { minimum = 8; maximum = 255; <K1> = 9; };\n"+
		"xkb_types \"(unnamed)\" { virtual_modifiers NumLock; type \"ONE_LEVEL\" { modifiers = none; }; };\n"+
		"xkb_compatibility \"(unnamed)\" { interpret Any+AnyOf(all) { action = SetMods(modifiers=modMapMods,clearLocks); }; };\n"+
		"xkb_symbols \"(unnamed)\" { key <K1> { [ U%04X ] }; };\n"+
		"};\n\x00", r)
	return []byte(s)
}
