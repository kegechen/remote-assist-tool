//go:build linux

package tools

import (
	"errors"
	"fmt"
	"image"
	"os"
	"syscall"
	"time"
	"unsafe"
)

// uinputSettleDelay 首次创建虚拟输入设备后的短暂稳定等待，避免 udev/libinput 尚未就绪导致首击丢失。
var uinputSettleDelay = 80 * time.Millisecond

// Linux /dev/uinput 键鼠注入（纯 Go ioctl，无 cgo）：
// 内核层虚拟输入设备，可在 Wayland 会话及锁屏/登录界面工作（当前用户需有 /dev/uinput 写权限）。

const (
	evSyn = 0x00
	evKey = 0x01
	evRel = 0x02
	evAbs = 0x03

	synReport = 0
	relWheel  = 0x08
	absX      = 0x00
	absY      = 0x01

	btnLeft   = 0x110
	btnRight  = 0x111
	btnMiddle = 0x112

	uiDevCreate = 0x5501
	uiDevDestroy = 0x5502
	uiSetEvBit  = 0x40045564
	uiSetKeyBit = 0x40045565
	uiSetRelBit = 0x40045566
	uiSetAbsBit = 0x40045567
	uiDevSetup  = 0x405c5503
	uiAbsSetup  = 0x401c5504
)

type uinputInputID struct {
	bustype, vendor, product, version uint16
}

type uinputSetup struct {
	id         uinputInputID
	name       [80]byte
	ffEffects  uint32
}

type uinputAbsInfo struct {
	value, minimum, maximum, fuzz, flat, resolution int32
}

type uinputAbsSetup struct {
	code    uint16
	_       uint16
	absinfo uinputAbsInfo
}

type uinputEvent struct {
	time   syscall.Timeval
	evType uint16
	code   uint16
	value  int32
}

type linuxUinput struct {
	f *os.File
}

func (u *linuxUinput) ioctl(req, val uintptr) error {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, u.f.Fd(), req, val)
	if errno != 0 {
		return errno
	}
	return nil
}

func (u *linuxUinput) ensureOpen() error {
	if u.f != nil {
		return nil
	}
	f, err := os.OpenFile("/dev/uinput", os.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("打开 /dev/uinput 失败（Wayland 输入需要写权限，请将用户加入 input 组或配置 udev 规则）: %w", err)
	}
	u.f = f
	ok := false
	defer func() {
		if !ok {
			u.close()
		}
	}()

	for _, ev := range []uintptr{evKey, evRel, evAbs} {
		if err := u.ioctl(uiSetEvBit, ev); err != nil {
			return fmt.Errorf("uinput UI_SET_EVBIT: %w", err)
		}
	}
	for _, btn := range []uintptr{btnLeft, btnRight, btnMiddle} {
		if err := u.ioctl(uiSetKeyBit, btn); err != nil {
			return fmt.Errorf("uinput UI_SET_KEYBIT(btn): %w", err)
		}
	}
	for kc := uintptr(1); kc <= 127; kc++ {
		_ = u.ioctl(uiSetKeyBit, kc)
	}
	_ = u.ioctl(uiSetRelBit, relWheel)
	for _, axis := range []uint16{absX, absY} {
		if err := u.ioctl(uiSetAbsBit, uintptr(axis)); err != nil {
			return fmt.Errorf("uinput UI_SET_ABSBIT: %w", err)
		}
		setup := uinputAbsSetup{
			code: axis,
			absinfo: uinputAbsInfo{
				minimum: 0,
				maximum: uinputAbsMax,
			},
		}
		if err := u.ioctl(uiAbsSetup, uintptr(unsafe.Pointer(&setup))); err != nil {
			return fmt.Errorf("uinput UI_ABS_SETUP: %w", err)
		}
	}
	var dev uinputSetup
	dev.id = uinputInputID{bustype: 0x06 /*BUS_VIRTUAL*/, vendor: 0x1234, product: 0x5678, version: 1}
	copy(dev.name[:], "remote-assist-virtual-input")
	if err := u.ioctl(uiDevSetup, uintptr(unsafe.Pointer(&dev))); err != nil {
		return fmt.Errorf("uinput UI_DEV_SETUP: %w", err)
	}
	if err := u.ioctl(uiDevCreate, 0); err != nil {
		return fmt.Errorf("uinput UI_DEV_CREATE: %w", err)
	}
	if uinputSettleDelay > 0 {
		time.Sleep(uinputSettleDelay)
	}
	ok = true
	return nil
}

func (u *linuxUinput) close() {
	if u.f != nil {
		_ = u.ioctl(uiDevDestroy, 0)
		_ = u.f.Close()
		u.f = nil
	}
}

func (u *linuxUinput) emit(evType, code uint16, value int32) error {
	ev := uinputEvent{evType: evType, code: code, value: value}
	b := unsafe.Slice((*byte)(unsafe.Pointer(&ev)), unsafe.Sizeof(ev))
	_, err := u.f.Write(b)
	return err
}

func (u *linuxUinput) syn() error {
	return u.emit(evSyn, synReport, 0)
}

func (u *linuxUinput) mouse(kind string, x, y int, virtBounds image.Rectangle, button string, delta int) error {
	if err := u.ensureOpen(); err != nil {
		return err
	}
	// 先校验 kind 与 wheel delta，避免非法事件或 delta==0 在内核队列残留未提交的 ABS_X/ABS_Y。
	switch kind {
	case "move", "down", "up":
	case "wheel":
		if uinputWheelSteps(delta) == 0 {
			return nil
		}
	default:
		return fmt.Errorf("unknown mouse kind %q", kind)
	}
	ax := uinputAbsCoord(x, virtBounds.Min.X, virtBounds.Dx())
	ay := uinputAbsCoord(y, virtBounds.Min.Y, virtBounds.Dy())
	if err := u.emit(evAbs, absX, ax); err != nil {
		return err
	}
	if err := u.emit(evAbs, absY, ay); err != nil {
		return err
	}
	switch kind {
	case "move":
		return u.syn()
	case "down", "up":
		var btn uint16 = btnLeft
		switch button {
		case "right":
			btn = btnRight
		case "middle":
			btn = btnMiddle
		}
		val := int32(1)
		if kind == "up" {
			val = 0
		}
		if err := u.emit(evKey, btn, val); err != nil {
			return err
		}
		return u.syn()
	case "wheel":
		v := uinputWheelSteps(delta)
		if err := u.emit(evRel, relWheel, v); err != nil {
			return err
		}
		return u.syn()
	}
	return nil
}

func (u *linuxUinput) key(name string, up bool) error {
	if err := u.ensureOpen(); err != nil {
		return err
	}
	kc, ok := evdevKeycodeForKey(name)
	if !ok {
		return fmt.Errorf("unknown uinput key %q", name)
	}
	val := int32(1)
	if up {
		val = 0
	}
	if err := u.emit(evKey, kc, val); err != nil {
		return err
	}
	return u.syn()
}

var uinputShiftedASCII = map[rune]rune{
	'!': '1', '@': '2', '#': '3', '$': '4', '%': '5', '^': '6', '&': '7', '*': '8', '(': '9', ')': '0',
	'_': '-', '+': '=', '{': '[', '}': ']', '|': '\\', ':': ';', '"': '\'', '<': ',', '>': '.', '?': '/', '~': '`',
}

func (u *linuxUinput) typeASCIIRune(r rune) error {
	if err := u.ensureOpen(); err != nil {
		return err
	}
	if r == '\r' || r == '\n' {
		return u.tapKey(28 /*KEY_ENTER*/, false)
	}
	if r == '\t' {
		return u.tapKey(15 /*KEY_TAB*/, false)
	}
	needShift := r >= 'A' && r <= 'Z'
	lookup := string(r)
	if base, ok := uinputShiftedASCII[r]; ok {
		needShift = true
		lookup = string(base)
	}
	kc, ok := evdevKeycodeForKey(lookup)
	if !ok {
		return fmt.Errorf("unmapped ascii rune %q", r)
	}
	return u.tapKey(kc, needShift)
}

func (u *linuxUinput) tapKey(kc uint16, withShift bool) error {
	shiftDown := false
	keyDown := false
	defer func() {
		if keyDown {
			_ = u.emit(evKey, kc, 0)
			_ = u.syn()
		}
		if shiftDown {
			_ = u.emit(evKey, 42 /*KEY_LEFTSHIFT*/, 0)
			_ = u.syn()
		}
	}()
	if withShift {
		if err := u.emit(evKey, 42 /*KEY_LEFTSHIFT*/, 1); err != nil {
			return err
		}
		shiftDown = true
		if err := u.syn(); err != nil {
			return err
		}
	}
	if err := u.emit(evKey, kc, 1); err != nil {
		return err
	}
	keyDown = true
	if err := u.syn(); err != nil {
		return err
	}
	if err := u.emit(evKey, kc, 0); err != nil {
		return err
	}
	keyDown = false
	if err := u.syn(); err != nil {
		return err
	}
	if withShift {
		if err := u.emit(evKey, 42, 0); err != nil {
			return err
		}
		shiftDown = false
		if err := u.syn(); err != nil {
			return err
		}
	}
	return nil
}

func (u *linuxUinput) pasteCtrlV() error {
	if err := u.ensureOpen(); err != nil {
		return err
	}
	ctrlDown := false
	vDown := false
	defer func() {
		if vDown {
			_ = u.emit(evKey, 47 /*KEY_V*/, 0)
			_ = u.syn()
		}
		if ctrlDown {
			_ = u.emit(evKey, 29 /*KEY_LEFTCTRL*/, 0)
			_ = u.syn()
		}
	}()
	if err := u.emit(evKey, 29 /*KEY_LEFTCTRL*/, 1); err != nil {
		return err
	}
	ctrlDown = true
	if err := u.syn(); err != nil {
		return err
	}
	if err := u.emit(evKey, 47 /*KEY_V*/, 1); err != nil {
		return err
	}
	vDown = true
	if err := u.syn(); err != nil {
		return err
	}
	if err := u.emit(evKey, 47, 0); err != nil {
		return err
	}
	vDown = false
	if err := u.syn(); err != nil {
		return err
	}
	if err := u.emit(evKey, 29, 0); err != nil {
		return err
	}
	ctrlDown = false
	return u.syn()
}

func (u *linuxUinput) text(s string) error {
	for _, r := range s {
		if r > 127 {
			return errors.New("uinput non-ascii")
		}
		if err := u.typeASCIIRune(r); err != nil {
			return err
		}
	}
	return nil
}
