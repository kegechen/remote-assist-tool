//go:build windows

package tools

import (
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows 窗口枚举与聚焦。
//
// 枚举用 EnumWindows + GetWindowTextW + IsWindowVisible + GetWindowRect，跳过无标题、
// 不可见的窗口，并用 GetWindowLongW(GWL_EXSTYLE) 排除 WS_EX_TOOLWINDOW（浮动工具栏、
// 输入法候选框等无意义条目）。聚焦用 SetForegroundWindow；Windows 的「前台锁定」策略常
// 会让它只闪烁任务栏而不真正切前台，因此先 ShowWindow(SW_RESTORE) 还原最小化窗口，
// 必要时借 AttachThreadInput 把调用线程临时挂到当前前台线程上再切。

var (
	pEnumWindows          = user32.NewProc("EnumWindows")
	pGetWindowTextW       = user32.NewProc("GetWindowTextW")
	pGetWindowTextLengthW = user32.NewProc("GetWindowTextLengthW")
	pIsWindowVisible      = user32.NewProc("IsWindowVisible")
	pIsIconic             = user32.NewProc("IsIconic")
	pGetWindowRect        = user32.NewProc("GetWindowRect")
	pGetForegroundWindow  = user32.NewProc("GetForegroundWindow")
	pGetWindowLongW       = user32.NewProc("GetWindowLongW")
	// 用 ShowWindowAsync 而非 ShowWindow：后者对跨进程窗口走同步 SendMessage，目标进程卡死
	// 时会永久阻塞全局唯一的 winInputLane 线程，导致全部键鼠输入与窗口操作死锁。
	pShowWindowAsync      = user32.NewProc("ShowWindowAsync")
	pSetForegroundWindow  = user32.NewProc("SetForegroundWindow")
	pAttachThreadInput    = user32.NewProc("AttachThreadInput")
	pGetWindowThreadPID   = user32.NewProc("GetWindowThreadProcessId")
	pIsWindow             = user32.NewProc("IsWindow")
	pIsHungAppWindow      = user32.NewProc("IsHungAppWindow")

	dwmapi                 = windows.NewLazySystemDLL("dwmapi.dll")
	pDwmGetWindowAttribute = dwmapi.NewProc("DwmGetWindowAttribute")
)

const (
	gwlExstyle          = uint32(0xFFFFFFEC) // -20 as unsigned 32-bit (GWL_EXSTYLE)
	wsExToolwindow      = 0x00000080
	dwmwaCloaked        = 14 // DWMWA_CLOAKED：Win8+ 标记挂起 UWP/虚拟桌面不可见幽灵窗口
	swRestore           = 9
	winMaxTitleCharsLen = 512
)

// isWindowCloaked 检查窗口是否被 DWM 隐藏（如 Win10/11 后台挂起 UWP 应用：设置/商店/TextInputHost）。
// Win7 等旧系统无此属性或调用失败时返回 false，不影响正常枚举。
func isWindowCloaked(hwnd uintptr) bool {
	if pDwmGetWindowAttribute.Find() != nil {
		return false
	}
	var cloaked uint32
	hr, _, _ := pDwmGetWindowAttribute.Call(hwnd, uintptr(dwmwaCloaked), uintptr(unsafe.Pointer(&cloaked)), unsafe.Sizeof(cloaked))
	return hr == 0 && cloaked != 0
}

// windowCollector 与 monitorCollector 同理：syscall.NewCallback 永不释放，枚举回调只能
// 创建一次。EnumWindows 不能重入，用 windowEnumMu 串行化并发枚举。
var (
	windowEnumMu     = make(chan struct{}, 1)
	windowCollector  []WindowInfo
	windowForeground uintptr
	windowEnumCB     = syscall.NewCallback(func(hwnd, _ uintptr) uintptr {
		// 不可见 / 无标题 / 工具窗口一律跳过，避免把 IME 候选、浮动工具栏等噪声塞给调用方。
		if r, _, _ := pIsWindowVisible.Call(hwnd); r == 0 {
			return 1
		}
		if ex, _, _ := pGetWindowLongW.Call(hwnd, uintptr(gwlExstyle)); uint32(ex)&wsExToolwindow != 0 {
			return 1
		}
		if isWindowCloaked(hwnd) {
			return 1
		}
		title := windowTitle(hwnd)
		if title == "" {
			return 1
		}
		var rect windows.Rect
		if r, _, _ := pGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&rect))); r == 0 {
			return 1
		}
		info := WindowInfo{
			ID:    encodeWindowID(uint64(hwnd)),
			Title: title,
			X:     int(rect.Left),
			Y:     int(rect.Top),
			W:     int(rect.Right - rect.Left),
			H:     int(rect.Bottom - rect.Top),
		}
		if r, _, _ := pIsIconic.Call(hwnd); r != 0 {
			info.Minimized = true
		}
		if hwnd == windowForeground {
			info.Focused = true
		}
		windowCollector = append(windowCollector, info)
		return 1
	})
)

// windowTitle 读取窗口标题（UTF-16）。空标题返回空串。
func windowTitle(hwnd uintptr) string {
	n, _, _ := pGetWindowTextLengthW.Call(hwnd)
	if n == 0 {
		return ""
	}
	// GetWindowTextLengthW 返回字符数（不含结尾 0）；多留一个 0 作为兜底，并夹到上限。
	chars := int(n) + 1
	if chars > winMaxTitleCharsLen {
		chars = winMaxTitleCharsLen
	}
	buf := make([]uint16, chars)
	if r, _, _ := pGetWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf))); r == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf)
}

// winListWindows 枚举可见顶层窗口。坐标是物理像素（进程已在 ensureDPIAware 下运行）。
func winListWindows() ([]WindowInfo, error) {
	windowEnumMu <- struct{}{}
	defer func() { <-windowEnumMu }()
	defer func() {
		clear(windowCollector)
		windowCollector = windowCollector[:0]
	}()
	windowCollector = windowCollector[:0]
	fg, _, _ := pGetForegroundWindow.Call()
	windowForeground = fg
	if r, _, e := pEnumWindows.Call(windowEnumCB, 0); r == 0 {
		return nil, fmt.Errorf("EnumWindows failed: %v", e)
	}
	out := make([]WindowInfo, len(windowCollector))
	copy(out, windowCollector)
	return out, nil
}

// winFocusWindow 把指定窗口切到前台。id 是 ListWindows 返回的十进制 HWND。
//
// 前台锁定（Foreground Lock）：SetForegroundWindow 对非前台进程常只闪烁任务栏而不真正
// 切换。常见缓解手段是 ShowWindow(SW_RESTORE) 还原最小化窗口，再把当前线程临时挂到
// 目标窗口所属线程上（AttachThreadInput）后重试。这里两者都做，失败时返回明确错误。
func winFocusWindow(id string) error {
	h, err := decodeWindowID(id)
	if err != nil {
		return fmt.Errorf("invalid window id: %w", err)
	}
	// HWND 是句柄宽度（64 位构建 64 位、32 位构建 32 位）。超过句柄宽度的值会被截断成
	// 另一个句柄，直接拒绝。uintptr 在 32 位构建下最大 2^32-1，用 ^uintptr(0) 取上限。
	if h == 0 || h > uint64(^uintptr(0)) {
		return fmt.Errorf("invalid window id %q: out of range", id)
	}
	hwnd := uintptr(h)
	if r, _, _ := pIsWindow.Call(hwnd); r == 0 {
		return fmt.Errorf("window no longer exists: %s", id)
	}
	// 只有最小化的窗口才需要还原：SW_RESTORE 会把最大化/普通窗口都还原到原始尺寸，
	// 对最大化的窗口（浏览器、编辑器等日常窗口）无条件调用会把它们缩回浮动窗口，
	// 等于每次聚焦都改坏用户的窗口布局。普通/最大化窗口直接 SetForegroundWindow 即可。
	if r, _, _ := pIsIconic.Call(hwnd); r != 0 {
		pShowWindowAsync.Call(hwnd, uintptr(swRestore))
	}
	if r, _, _ := pSetForegroundWindow.Call(hwnd); r != 0 {
		return nil
	}
	// 前台锁定：把本线程挂到当前前台窗口线程，切完再摘掉。
	if attached := attachToForeground(); attached != 0 {
		defer detachFromForeground(attached)
		if r, _, _ := pSetForegroundWindow.Call(hwnd); r != 0 {
			return nil
		}
	}
	return fmt.Errorf("SetForegroundWindow refused (foreground lock or elevated window): %s", id)
}

// attachToForeground 把调用线程挂到当前前台窗口的输入队列上，返回被挂的线程 id（0 表示失败）。
// AttachThreadInput 只影响输入队列关系，不改变窗口 Z 序；失败（权限/已挂接）不致命。
func attachToForeground() uintptr {
	fg, _, _ := pGetForegroundWindow.Call()
	if fg == 0 {
		return 0
	}
	// 前台窗口已无响应时严禁 AttachThreadInput，否则会合并输入队列拖死全局唯一的 winInputLane。
	if hung, _, _ := pIsHungAppWindow.Call(fg); hung != 0 {
		return 0
	}
	// GetWindowThreadProcessId 返回线程 id（第一个返回值）。
	var pid uint32
	tid, _, _ := pGetWindowThreadPID.Call(fg, uintptr(unsafe.Pointer(&pid)))
	if tid == 0 {
		return 0
	}
	cur, _, _ := pGetCurrentThreadId.Call()
	if cur == 0 || cur == tid {
		return 0
	}
	if r, _, _ := pAttachThreadInput.Call(cur, tid, 1); r == 0 {
		return 0
	}
	return tid
}

// detachFromForeground 摘掉 attachToForeground 建立的挂接。
func detachFromForeground(tid uintptr) {
	cur, _, _ := pGetCurrentThreadId.Call()
	if cur == 0 || tid == 0 {
		return
	}
	pAttachThreadInput.Call(cur, tid, 0)
}
