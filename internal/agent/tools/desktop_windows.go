//go:build windows

package tools

import (
	"errors"
	"fmt"
	"image"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32 = windows.NewLazySystemDLL("user32.dll")
	gdi32  = windows.NewLazySystemDLL("gdi32.dll")

	pSetProcessDpiAwarenessContext = user32.NewProc("SetProcessDpiAwarenessContext")
	pSetProcessDPIAware            = user32.NewProc("SetProcessDPIAware")
	pEnumDisplayMonitors           = user32.NewProc("EnumDisplayMonitors")
	pGetMonitorInfoW               = user32.NewProc("GetMonitorInfoW")
	pGetDC                         = user32.NewProc("GetDC")
	pReleaseDC                     = user32.NewProc("ReleaseDC")
	pSetCursorPos                  = user32.NewProc("SetCursorPos")
	pSendInput                     = user32.NewProc("SendInput")
	pMapVirtualKeyW                = user32.NewProc("MapVirtualKeyW")
	pVkKeyScanW                    = user32.NewProc("VkKeyScanW")
	pLockWorkStation               = user32.NewProc("LockWorkStation")

	pCreateCompatibleDC = gdi32.NewProc("CreateCompatibleDC")
	pSelectObject       = gdi32.NewProc("SelectObject")
	pBitBlt             = gdi32.NewProc("BitBlt")
	pDeleteObject       = gdi32.NewProc("DeleteObject")
	pDeleteDC           = gdi32.NewProc("DeleteDC")
)

const (
	srccopy        = 0x00CC0020
	captureblt     = 0x40000000
	dibRGBColors   = 0
	monitorPrimary = 1

	inputMouseType    = 0
	inputKeyboardType = 1

	mouseeventfLeftDown   = 0x0002
	mouseeventfLeftUp     = 0x0004
	mouseeventfRightDown  = 0x0008
	mouseeventfRightUp    = 0x0010
	mouseeventfMiddleDown = 0x0020
	mouseeventfMiddleUp   = 0x0040
	mouseeventfWheel      = 0x0800

	keyeventfExtended = 0x0001
	keyeventfKeyUp    = 0x0002
	keyeventfUnicode  = 0x0004
)

var dpiOnce sync.Once

// ensureDPIAware 让进程按物理像素工作，否则高 DPI 缩放下截图与坐标会被系统虚拟化。
func ensureDPIAware() {
	dpiOnce.Do(func() {
		// DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 = -4
		if pSetProcessDpiAwarenessContext.Find() == nil {
			minus4 := ^uintptr(3)
			if r, _, _ := pSetProcessDpiAwarenessContext.Call(minus4); r != 0 {
				return
			}
		}
		pSetProcessDPIAware.Call()
	})
}

type monitorInfo struct {
	cbSize    uint32
	rcMonitor windows.Rect
	rcWork    windows.Rect
	dwFlags   uint32
}

type monitorEntry struct {
	r       image.Rectangle
	primary bool
}

// 枚举回调只能创建一次：syscall.NewCallback 创建的回调永不释放，进程内上限约 2000 个，
// 超出会 fatal error: too many callback functions 直接让进程退出。每帧抓屏/每次输入都要
// 枚举显示器，若每次都新建回调，几分钟就会触顶（被控端会莫名崩溃）。
// 回调把结果追加到 monitorCollector，由 monitorMu 串行化各次枚举。
var (
	monitorMu        sync.Mutex
	monitorCollector []monitorEntry
	monitorEnumCB    = syscall.NewCallback(func(hMon, _, _, _ uintptr) uintptr {
		mi := monitorInfo{cbSize: uint32(unsafe.Sizeof(monitorInfo{}))}
		if r, _, _ := pGetMonitorInfoW.Call(hMon, uintptr(unsafe.Pointer(&mi))); r != 0 {
			monitorCollector = append(monitorCollector, monitorEntry{
				r:       image.Rect(int(mi.rcMonitor.Left), int(mi.rcMonitor.Top), int(mi.rcMonitor.Right), int(mi.rcMonitor.Bottom)),
				primary: mi.dwFlags&monitorPrimary != 0,
			})
		}
		return 1
	})
)

var (
	monCacheMu sync.RWMutex
	monCache   []image.Rectangle
	monCacheAt time.Time
)

const monitorCacheTTL = 500 * time.Millisecond

func invalidateMonitorCache() {
	monCacheMu.Lock()
	monCache = nil
	monCacheAt = time.Time{}
	monCacheMu.Unlock()
}

func cachedMonitors() ([]image.Rectangle, bool) {
	monCacheMu.RLock()
	defer monCacheMu.RUnlock()
	if len(monCache) > 0 && time.Since(monCacheAt) < monitorCacheTTL {
		return monCache, true
	}
	return nil, false
}

// listMonitors 返回显示器矩形，主显示器排第 0，其余按左上角坐标排序。
func listMonitors() ([]image.Rectangle, error) {
	if cached, ok := cachedMonitors(); ok {
		return cached, nil
	}
	ensureDPIAware()
	monitorMu.Lock()
	monitorCollector = monitorCollector[:0]
	r, _, e := pEnumDisplayMonitors.Call(0, 0, monitorEnumCB, 0)
	mons := append([]monitorEntry(nil), monitorCollector...)
	monitorMu.Unlock()
	if r == 0 {
		return nil, fmt.Errorf("EnumDisplayMonitors: %v", e)
	}
	if len(mons) == 0 {
		return nil, errors.New("no display found")
	}
	sort.SliceStable(mons, func(i, j int) bool {
		if mons[i].primary != mons[j].primary {
			return mons[i].primary
		}
		if mons[i].r.Min.X != mons[j].r.Min.X {
			return mons[i].r.Min.X < mons[j].r.Min.X
		}
		return mons[i].r.Min.Y < mons[j].r.Min.Y
	})
	out := make([]image.Rectangle, len(mons))
	for i, m := range mons {
		out[i] = m.r
	}
	monCacheMu.Lock()
	monCache = out
	monCacheAt = time.Now()
	monCacheMu.Unlock()
	return out, nil
}

func monitorRect(display int) (image.Rectangle, error) {
	ms, err := listMonitors()
	if err != nil {
		return image.Rectangle{}, err
	}
	if display < 0 || display >= len(ms) {
		return image.Rectangle{}, fmt.Errorf("display %d out of range (have %d)", display, len(ms))
	}
	return ms[display], nil
}

type bitmapInfoHeader struct {
	biSize          uint32
	biWidth         int32
	biHeight        int32
	biPlanes        uint16
	biBitCount      uint16
	biCompression   uint32
	biSizeImage     uint32
	biXPelsPerMeter int32
	biYPelsPerMeter int32
	biClrUsed       uint32
	biClrImportant  uint32
}

// capState 缓存抓屏用的内存 DC 与 DIB section，尺寸不变时每帧复用，
// 避免每帧 Create/Delete 位图，并让 BitBlt 直接写进可读的像素内存，省掉 GetDIBits 拷贝。
type capState struct {
	hdcMem uintptr
	hBmp   uintptr
	old    uintptr
	bits   unsafe.Pointer
	w, h   int
}

var (
	capMu sync.Mutex
	capSt capState
)

var pCreateDIBSection = gdi32.NewProc("CreateDIBSection")

func (c *capState) release() {
	if c.hdcMem != 0 {
		pSelectObject.Call(c.hdcMem, c.old)
		pDeleteObject.Call(c.hBmp)
		pDeleteDC.Call(c.hdcMem)
	}
	*c = capState{}
}

func (c *capState) ensure(hdcScreen uintptr, w, h int) error {
	if c.hdcMem != 0 && c.w == w && c.h == h {
		return nil
	}
	c.release()
	hdcMem, _, e := pCreateCompatibleDC.Call(hdcScreen)
	if hdcMem == 0 {
		return fmt.Errorf("CreateCompatibleDC: %v", e)
	}
	bih := bitmapInfoHeader{biSize: uint32(unsafe.Sizeof(bitmapInfoHeader{})), biWidth: int32(w),
		biHeight: -int32(h), biPlanes: 1, biBitCount: 32}
	var bits uintptr
	hBmp, _, e := pCreateDIBSection.Call(hdcScreen, uintptr(unsafe.Pointer(&bih)), dibRGBColors,
		uintptr(unsafe.Pointer(&bits)), 0, 0)
	if hBmp == 0 || bits == 0 {
		pDeleteDC.Call(hdcMem)
		return fmt.Errorf("CreateDIBSection: %v", e)
	}
	old, _, _ := pSelectObject.Call(hdcMem, hBmp)
	*c = capState{hdcMem: hdcMem, hBmp: hBmp, old: old, bits: *(*unsafe.Pointer)(unsafe.Pointer(&bits)), w: w, h: h}
	return nil
}

func winCapture(display int) (*image.RGBA, image.Rectangle, error) {
	rect, err := monitorRect(display)
	if err != nil {
		return nil, rect, err
	}
	w, h := rect.Dx(), rect.Dy()
	hdcScreen, _, e := pGetDC.Call(0)
	if hdcScreen == 0 {
		return nil, rect, fmt.Errorf("GetDC: %v", e)
	}
	defer pReleaseDC.Call(0, hdcScreen)
	capMu.Lock()
	defer capMu.Unlock()
	if err := capSt.ensure(hdcScreen, w, h); err != nil {
		return nil, rect, err
	}
	if r, _, e := pBitBlt.Call(capSt.hdcMem, 0, 0, uintptr(w), uintptr(h), hdcScreen,
		uintptr(rect.Min.X), uintptr(rect.Min.Y), srccopy|captureblt); r == 0 {
		capSt.release() // 会话切换后 DC 可能失效，下次重建
		return nil, rect, fmt.Errorf("BitBlt: %v（可能处于锁屏/断开的远程会话）", e)
	}
	// DIB section 里是 BGRA 且 alpha 不可靠：拷贝出来（脱离缓存位图，调用方可随意持有）
	// 并换成 RGBA、强制不透明；按行块并行。
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	src := unsafe.Slice((*byte)(capSt.bits), w*h*4)
	parallelRows(h, 64, func(lo, hi int) {
		s := src[lo*w*4 : hi*w*4]
		d := img.Pix[lo*w*4 : hi*w*4]
		for i := 0; i+3 < len(s); i += 4 {
			d[i], d[i+1], d[i+2], d[i+3] = s[i+2], s[i+1], s[i], 255
		}
	})
	return img, rect, nil
}

// ---- SendInput ----
// 64 位下 INPUT = type(4) + 对齐填充(4) + union(32)；32 位无填充。两种输入共用同一尺寸。
type mouseInput struct {
	dx, dy      int32
	mouseData   uint32
	dwFlags     uint32
	time        uint32
	dwExtraInfo uintptr
}

type keybdInput struct {
	wVk         uint16
	wScan       uint16
	dwFlags     uint32
	time        uint32
	dwExtraInfo uintptr
	_           [8]byte // 补齐到 mouseInput 的大小
}

type inputMouse struct {
	typ uint32
	_   [unsafe.Sizeof(uintptr(0)) - 4]byte
	mi  mouseInput
}

type inputKey struct {
	typ uint32
	_   [unsafe.Sizeof(uintptr(0)) - 4]byte
	ki  keybdInput
}

func sendMouse(flags uint32, data int32) error {
	in := inputMouse{typ: inputMouseType, mi: mouseInput{dwFlags: flags, mouseData: uint32(data)}}
	return sendRaw(unsafe.Pointer(&in), unsafe.Sizeof(in))
}

func sendKeyRaw(vk, scan uint16, flags uint32) error {
	in := inputKey{typ: inputKeyboardType, ki: keybdInput{wVk: vk, wScan: scan, dwFlags: flags}}
	return sendRaw(unsafe.Pointer(&in), unsafe.Sizeof(in))
}

func sendRaw(p unsafe.Pointer, size uintptr) error {
	r, _, e := pSendInput.Call(1, uintptr(p), size)
	if r != 1 {
		// UAC/锁屏桌面刚弹出的瞬间输入线程可能还停留在旧桌面：若能切到新输入桌面，原地重试一次。
		if winInputLane.resyncOnLane() {
			r, _, e = pSendInput.Call(1, uintptr(p), size)
			if r == 1 {
				return nil
			}
		}
		return fmt.Errorf("SendInput: %v（目标窗口可能是管理员权限/UAC 安全桌面）", e)
	}
	return nil
}

func winMouse(kind string, x, y int, button string, delta int) error {
	switch kind {
	case "move":
		if r, _, e := pSetCursorPos.Call(uintptr(x), uintptr(y)); r == 0 {
			if winInputLane.resyncOnLane() {
				if r2, _, _ := pSetCursorPos.Call(uintptr(x), uintptr(y)); r2 != 0 {
					return nil
				}
			}
			return fmt.Errorf("SetCursorPos 失败: %v（当前前台窗口可能是管理员权限/UAC 安全桌面或已锁屏，需以管理员身份运行 share）", e)
		}
		return nil
	case "down", "up":
		var f uint32
		switch {
		case button == "right" && kind == "down":
			f = mouseeventfRightDown
		case button == "right":
			f = mouseeventfRightUp
		case button == "middle" && kind == "down":
			f = mouseeventfMiddleDown
		case button == "middle":
			f = mouseeventfMiddleUp
		case kind == "down":
			f = mouseeventfLeftDown
		default:
			f = mouseeventfLeftUp
		}
		return sendMouse(f, 0)
	case "wheel":
		// 浏览器 deltaY>0 表示向下，Windows 向下滚是负值；每 120 为一格。
		return sendMouse(mouseeventfWheel, int32(-delta))
	}
	return fmt.Errorf("unknown mouse kind %q", kind)
}

// namedKeys 浏览器 KeyboardEvent.key（小写）→ Windows 虚拟键码。
var namedKeys = map[string]uint16{
	"backspace": 0x08, "tab": 0x09, "enter": 0x0D, "shift": 0x10, "control": 0x11, "alt": 0x12,
	"pause": 0x13, "capslock": 0x14, "escape": 0x1B, "esc": 0x1B, " ": 0x20, "space": 0x20,
	"pageup": 0x21, "pagedown": 0x22, "end": 0x23, "home": 0x24,
	"arrowleft": 0x25, "arrowup": 0x26, "arrowright": 0x27, "arrowdown": 0x28,
	"printscreen": 0x2C, "insert": 0x2D, "delete": 0x2E,
	"meta": 0x5B, "os": 0x5B, "contextmenu": 0x5D,
	// 左右侧修饰键：软键盘/录制可能区分左右，SendInput 用独立 VK 才能落到正确一侧。
	"scrolllock": 0x91,
	"shiftleft":  0xA0, "shiftright": 0xA1, "controlleft": 0xA2, "controlright": 0xA3,
	"altleft": 0xA4, "altright": 0xA5,
	"metaleft": 0x5B, "metaright": 0x5C, "winleft": 0x5B, "winright": 0x5C,
	"super": 0x5B, "superleft": 0x5B, "superright": 0x5C,
}

var extendedVK = map[uint16]bool{
	0x21: true, 0x22: true, 0x23: true, 0x24: true, 0x25: true, 0x26: true, 0x27: true, 0x28: true,
	0x2C: true, 0x2D: true, 0x2E: true, 0x5B: true, 0x5C: true, 0x5D: true,
	0xA3: true, 0xA5: true, // 右 Ctrl / 右 Alt 是扩展键
}

func resolveVK(key string) (uint16, bool) {
	lk := strings.ToLower(key)
	if vk, ok := namedKeys[lk]; ok {
		return vk, true
	}
	// F1..F24
	if len(lk) >= 2 && lk[0] == 'f' {
		n := 0
		for _, c := range lk[1:] {
			if c < '0' || c > '9' {
				n = -1
				break
			}
			n = n*10 + int(c-'0')
		}
		if n >= 1 && n <= 24 {
			return uint16(0x6F + n), true
		}
	}
	// 单个字符：用 VkKeyScanW 取其虚拟键码（忽略 Shift 状态位，由调用方单独发 Shift）
	rs := []rune(key)
	if len(rs) == 1 && rs[0] < 0x10000 {
		r, _, _ := pVkKeyScanW.Call(uintptr(rs[0]))
		if int16(r) != -1 {
			return uint16(r & 0xFF), true
		}
	}
	return 0, false
}

func winKey(key string, up bool) error {
	vk, ok := resolveVK(key)
	if !ok {
		return fmt.Errorf("unknown key %q", key)
	}
	scan, _, _ := pMapVirtualKeyW.Call(uintptr(vk), 0)
	var f uint32
	if extendedVK[vk] {
		f |= keyeventfExtended
	}
	if up {
		f |= keyeventfKeyUp
	}
	return sendKeyRaw(vk, uint16(scan), f)
}

func winText(s string) error {
	for _, u := range utf16.Encode([]rune(s)) {
		if err := sendKeyRaw(0, u, keyeventfUnicode); err != nil {
			return err
		}
		if err := sendKeyRaw(0, u, keyeventfUnicode|keyeventfKeyUp); err != nil {
			return err
		}
	}
	return nil
}

func platformDesktopOps() *DesktopOps {
	ensureDPIAware()
	return &DesktopOps{
		Displays: func() (int, error) {
			var (
				ms  []image.Rectangle
				err error
			)
			winCapLane.do(func() {
				ms, err = listMonitors()
			})
			return len(ms), err
		},
		Capture: func(display int) (*image.RGBA, image.Rectangle, error) {
			var (
				img  *image.RGBA
				rect image.Rectangle
				err  error
			)
			winCapLane.do(func() {
				img, rect, err = winCaptureAuto(display)
			})
			return img, rect, err
		},
		Cursor: func(display int) (int32, int32, bool, int, int, bool) {
			return dxgiCursorSample(display)
		},
		CursorShape: func(display int) (CursorShapeInfo, bool) {
			return dxgiCursorShape(display)
		},
		CursorShapeHash: func(display int) (uint64, int16, int16, bool) {
			return dxgiCursorShapeHash(display)
		},
		CaptureHint: func(display int) (*image.RGBA, image.Rectangle, *image.RGBA, image.Rectangle, error) {
			var (
				img, prev   *image.RGBA
				rect, dirty image.Rectangle
				err         error
			)
			winCapLane.do(func() {
				img, rect, prev, dirty, err = winCaptureAutoHint(display)
			})
			return img, rect, prev, dirty, err
		},
		Bounds: func(display int) (image.Rectangle, error) {
			// 快速路径：命中 500ms 显示器布局缓存直接返回，绝不被抓屏线程 winCapLane 阻塞；
			// 缓存未命中时在 winInputLane 上枚举，避免鼠标拖动等待 DXGI AcquireNextFrame。
			if ms, ok := cachedMonitors(); ok {
				if display < 0 || display >= len(ms) {
					return image.Rectangle{}, fmt.Errorf("display %d out of range (have %d)", display, len(ms))
				}
				return ms[display], nil
			}
			var (
				rect image.Rectangle
				err  error
			)
			winInputLane.do(func() {
				rect, err = monitorRect(display)
			})
			return rect, err
		},
		Mouse: func(kind string, x, y int, button string, delta int) error {
			var err error
			winInputLane.do(func() {
				err = winMouse(kind, x, y, button, delta)
			})
			return err
		},
		Key: func(key string, up bool) error {
			var err error
			winInputLane.do(func() {
				err = winKey(key, up)
			})
			return err
		},
		Text: func(s string) error {
			var err error
			winInputLane.do(func() {
				// 长文本/多行/非 ASCII 走剪贴板粘贴（粘完恢复原内容）；粘贴不可用（剪贴板被
				// 非文本占用、打开失败、粘贴键失败）时退回逐字 SendInput，保证总能输入。
				if shouldPasteText(s) {
					if perr := winPasteText(s); perr == nil {
						return
					} else if errors.Is(perr, errPasteModifierStuck) {
						err = perr
						return
					}
				}
				err = winText(s)
			})
			return err
		},
		SAS: func() error {
			var err error
			// 与键鼠注入共用一个 lane：避免 SAS 与正在进行的按键序列交错。
			winInputLane.do(func() {
				err = winSendSAS()
			})
			return err
		},
		Lock: func() error {
			var err error
			// 放入 winInputLane，确保在活跃交互桌面 OS 线程上调用 LockWorkStation。
			winInputLane.do(func() {
				r, _, e := pLockWorkStation.Call()
				if r == 0 {
					err = fmt.Errorf("LockWorkStation 失败: %w", e)
				}
			})
			return err
		},
		ListWindows: func() ([]WindowInfo, error) {
			var (
				wins []WindowInfo
				err  error
			)
			// 与键鼠注入共用 winInputLane：EnumWindows/GetWindowRect 读的是交互桌面状态，
			// 应在固定到输入桌面的 OS 线程上跑，避免安全桌面切换期间读到不一致快照。
			winInputLane.do(func() {
				wins, err = winListWindows()
			})
			return wins, err
		},
		FocusWindow: func(id string) error {
			var err error
			winInputLane.do(func() {
				err = winFocusWindow(id)
			})
			return err
		},
		Env: func() string {
			var env string
			// 与窗口枚举一致：读的是交互桌面状态，放在 winInputLane 上取。
			winInputLane.do(func() {
				env = winDesktopEnv()
			})
			return env
		},
	}
}

// platformClearInputState Windows 的键位状态由系统统一维护（SendInput 直接投递），
// 进程内没有需要单独清理的镜像状态；按下项已由 ReleaseAllInputs 显式抬起。
func platformClearInputState() {}

// platformReleaseIdle 空闲时释放缓存的内存 DC 与 DIB section（约 8MB/1080p），下一帧按需重建。
func platformReleaseIdle() {
	winCapLane.doIfStarted(func() {
		capMu.Lock()
		capSt.release()
		capMu.Unlock()
		dxgiReleaseAll()
	})
}
