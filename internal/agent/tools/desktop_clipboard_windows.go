//go:build windows

package tools

import (
	"errors"
	"fmt"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

// 长文本/多行/含非 ASCII 的 text 事件改走系统剪贴板粘贴：
//   - 逐字 SendInput(KEYEVENTF_UNICODE) 推进慢，中文/emoji 在与输入法同场时容易丢字或乱序；
//   - 粘贴前把原剪贴板文本读出来记着，粘贴键发出后立刻恢复，不把用户剪贴板里的东西弄丢；
//   - 剪贴板里是图片/文件等非文本格式时绝不动它，返回错误让上层退回逐字注入。
//
// 与 winText 一样必须在 winInputLane 上执行（输入桌面 + 串行化键鼠）。

var (
	pOpenClipboard        = user32.NewProc("OpenClipboard")
	pCloseClipboard       = user32.NewProc("CloseClipboard")
	pEmptyClipboard       = user32.NewProc("EmptyClipboard")
	pGetClipboardData     = user32.NewProc("GetClipboardData")
	pSetClipboardData     = user32.NewProc("SetClipboardData")
	pEnumClipboardFormats = user32.NewProc("EnumClipboardFormats")

	clipKernel32  = windows.NewLazySystemDLL("kernel32.dll")
	pGlobalAlloc  = clipKernel32.NewProc("GlobalAlloc")
	pGlobalLock   = clipKernel32.NewProc("GlobalLock")
	pGlobalUnlock = clipKernel32.NewProc("GlobalUnlock")
	pGlobalFree   = clipKernel32.NewProc("GlobalFree")
	pGlobalSize   = clipKernel32.NewProc("GlobalSize")
)

const (
	cfText        = 1
	cfOEMText     = 7
	cfUnicodeText = 13
	cfLocale      = 16
	gmemMoveable  = 0x0002
	// clipboardPasteSettle 发送 Ctrl+V 后等目标应用读走剪贴板再恢复原内容。
	// 太快恢复慢应用可能粘到旧文本；120ms 对绝大多数应用足够，代价是阻塞输入 lane。
	clipboardPasteSettle = 120 * time.Millisecond
)

// clipPtrFromUintptr 把 GlobalLock 返回的地址一次转成指针。该内存来自 GlobalAlloc（不是 Go
// 堆对象），生命周期由剪贴板/句柄保证；分两步写会被 vet 的 unsafeptr 判为可疑转换。
func clipPtrFromUintptr(p uintptr) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&p))
}

// openClipboardRetry 打开剪贴板；别的进程正占用时 OpenClipboard 会失败，短暂重试若干次。
func openClipboardRetry() error {
	var last error
	for i := 0; i < 20; i++ {
		r, _, e := pOpenClipboard.Call(0)
		if r != 0 {
			return nil
		}
		last = e
		time.Sleep(10 * time.Millisecond)
	}
	return fmt.Errorf("OpenClipboard: %v", last)
}

// readClipboardTextOpen 读取已打开剪贴板里的 CF_UNICODETEXT（调用方负责 CloseClipboard）。
func readClipboardTextOpen() (string, bool) {
	h, _, _ := pGetClipboardData.Call(cfUnicodeText)
	if h == 0 {
		return "", false
	}
	p, _, _ := pGlobalLock.Call(h)
	if p == 0 {
		return "", false
	}
	defer pGlobalUnlock.Call(h)
	sz, _, _ := pGlobalSize.Call(h)
	if sz < 2 {
		return "", false
	}
	n := int(sz / 2)
	buf := unsafe.Slice((*uint16)(clipPtrFromUintptr(p)), n)
	for i, v := range buf {
		if v == 0 {
			buf = buf[:i]
			break
		}
	}
	return syscall.UTF16ToString(buf), true
}

// setClipboardTextOpen 在已打开的剪贴板上清空并写入 s（CF_UNICODETEXT）。
func setClipboardTextOpen(s string) error {
	u := utf16.Encode([]rune(s))
	size := (len(u) + 1) * 2
	h, _, e := pGlobalAlloc.Call(gmemMoveable, uintptr(size))
	if h == 0 {
		return fmt.Errorf("GlobalAlloc: %v", e)
	}
	p, _, _ := pGlobalLock.Call(h)
	if p == 0 {
		pGlobalFree.Call(h)
		return errors.New("GlobalLock: failed")
	}
	dst := unsafe.Slice((*uint16)(clipPtrFromUintptr(p)), len(u)+1)
	copy(dst, u)
	dst[len(u)] = 0
	pGlobalUnlock.Call(h)
	pEmptyClipboard.Call()
	if r, _, e := pSetClipboardData.Call(cfUnicodeText, h); r == 0 {
		pGlobalFree.Call(h)
		return fmt.Errorf("SetClipboardData: %v", e)
	}
	// SetClipboardData 成功后内存所有权归系统，不得再 GlobalFree。
	return nil
}

// winPasteText 写入剪贴板 → 发 Ctrl+V → 恢复原剪贴板文本。
// 返回 nil 表示粘贴键已成功发出；返回错误时剪贴板保持原样，调用方退回逐字注入。
func winPasteText(s string) error {
	if err := openClipboardRetry(); err != nil {
		return err
	}
	textOnly := true
	hadText := false
	for f, _, _ := pEnumClipboardFormats.Call(0); f != 0; {
		switch uint32(f) {
		case cfUnicodeText, cfText, cfOEMText:
			hadText = true
		case cfLocale:
		default:
			// 图片 / 文件列表 / 自定义格式：覆盖会毁掉用户剪贴板，直接放弃粘贴。
			textOnly = false
		}
		f, _, _ = pEnumClipboardFormats.Call(f)
	}
	if !textOnly {
		pCloseClipboard.Call()
		return errors.New("clipboard holds non-text content")
	}
	prev := ""
	if hadText {
		var ok bool
		if prev, ok = readClipboardTextOpen(); !ok {
			// 系统声称有文本却读不出来：不确定原内容就没法保证恢复，放弃粘贴（上层退回逐字）。
			pCloseClipboard.Call()
			return errors.New("cannot read existing clipboard text")
		}
	}
	err := setClipboardTextOpen(s)
	pCloseClipboard.Call()
	if err != nil {
		return err
	}
	var sendErr error
	for _, step := range []struct {
		key string
		up  bool
	}{{"control", false}, {"v", false}, {"v", true}, {"control", true}} {
		if err := winKey(step.key, step.up); err != nil {
			if step.up {
				// 抬起失败也要尽量把 Control 松开，避免修饰键卡住；错误带出去让上层回退逐字
				// 注入前至少键位状态干净。
				_ = winKey("control", true)
			}
			sendErr = err
			break
		}
	}
	restore := func() {
		if oerr := openClipboardRetry(); oerr != nil {
			return
		}
		if hadText {
			_ = setClipboardTextOpen(prev)
		} else {
			pEmptyClipboard.Call()
		}
		pCloseClipboard.Call()
	}
	if sendErr != nil {
		// 粘贴没发出去（或发了一半）：立刻恢复原剪贴板，再上报错误让上层逐字注入。
		restore()
		return sendErr
	}
	time.Sleep(clipboardPasteSettle)
	restore()
	return nil
}
