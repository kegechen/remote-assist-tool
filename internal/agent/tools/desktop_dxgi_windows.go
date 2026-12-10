//go:build windows

package tools

import (
	"errors"
	"fmt"
	"image"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// DXGI Desktop Duplication 抓屏后端（纯 Go，无 cgo，手写最小 COM vtable 调用）。
//
// 流程：CreateDXGIFactory1 → 枚举 adapter/output（按显示器矩形匹配）→ 在该 output 所属 adapter 上
// D3D11CreateDevice → IDXGIOutput1::DuplicateOutput → 每帧 AcquireNextFrame → CopyResource 到 CPU 可读
// staging texture → Map 读 BGRA → 转 RGBA（复用 parallelRows）→ Unmap/ReleaseFrame。
//
// 与 GDI 的关系：DXGI 为首选；任何失败（不支持、E_ACCESSDENIED、锁屏/RDP/会话 0、设备丢失）都返回 ok=false，
// 由调用方回退 GDI，且失败后 dxgiRetryInterval 内不再尝试 DXGI。屏幕无变化（AcquireNextFrame 超时或仅光标移动）
// 时直接返回上一帧缓存。全部 COM 对象在空闲回收（dxgiReleaseAll）时 Release。
//
// 不使用 syscall.NewCallback（本文件没有任何回调）。所有传给 COM 的指针目标都放在包级 dxScratch 里，
// 因为 uintptr 参数不会被 GC/栈拷贝跟踪，必须保证目标地址稳定；dxgiMu 串行化对其的使用。

var (
	d3d11dll = windows.NewLazySystemDLL("d3d11.dll")
	dxgidll  = windows.NewLazySystemDLL("dxgi.dll")

	pD3D11CreateDevice  = d3d11dll.NewProc("D3D11CreateDevice")
	pCreateDXGIFactory1 = dxgidll.NewProc("CreateDXGIFactory1")
)

const (
	hrWaitTimeout  = 0x887A0027 // DXGI_ERROR_WAIT_TIMEOUT
	hrAccessLost   = 0x887A0026 // DXGI_ERROR_ACCESS_LOST
	hrNotFound     = 0x887A0002 // DXGI_ERROR_NOT_FOUND（枚举结束）
	hrMoreData     = 0x887A002A // DXGI_ERROR_MORE_DATA（元数据缓冲区不足）
	dxgiFormatBGRA = 87         // DXGI_FORMAT_B8G8R8A8_UNORM

	dxAcquireTimeoutMs = 20 // 无变化时最多等这么久再返回缓存帧
)

// 可调参数（测试可改）。
var (
	dxgiRetryInterval = 30 * time.Second
	// dxgiMode: "" 默认、"gdi" 强制 GDI、"dxgi" 强制尝试 DXGI；环境变量 REMOTE_DESKTOP_CAPTURE。
	dxgiMode = os.Getenv("REMOTE_DESKTOP_CAPTURE")
	// 测试钩子：REMOTE_DESKTOP_DXGI_FORCE_FAIL=1 时初始化必然失败，用于验证回退。
	dxgiForceFail = os.Getenv("REMOTE_DESKTOP_DXGI_FORCE_FAIL") == "1"
	// 默认是否启用 DXGI（环境变量未指定时）。
	dxgiDefaultOn = true
)

var (
	iidDXGIFactory1 = windows.GUID{Data1: 0x770aae78, Data2: 0xf26f, Data3: 0x4dba, Data4: [8]byte{0xa8, 0x29, 0x25, 0x3c, 0x83, 0xd1, 0xb3, 0x87}}
	iidDXGIOutput1  = windows.GUID{Data1: 0x00cddea8, Data2: 0x939b, Data3: 0x4b83, Data4: [8]byte{0xa3, 0x40, 0xa6, 0x85, 0x22, 0x66, 0x66, 0xcc}}
	iidTexture2D    = windows.GUID{Data1: 0x6f15aaf2, Data2: 0xd208, Data3: 0x4e89, Data4: [8]byte{0x9a, 0xb4, 0x48, 0x95, 0x35, 0xd3, 0x4f, 0x9c}}
)

// comObj 是指向 COM 接口指针（其首字为 vtable 指针）的薄封装。
type comObj struct{ p unsafe.Pointer }

func (o comObj) nil() bool { return o.p == nil }

// call 调用 vtable[idx]，返回 HRESULT（或原始返回值）。
func (o comObj) call(idx int, args ...uintptr) uintptr {
	vt := *(*unsafe.Pointer)(o.p)
	fn := *(*uintptr)(unsafe.Add(vt, idx*int(unsafe.Sizeof(uintptr(0)))))
	all := make([]uintptr, 0, len(args)+1)
	all = append(all, uintptr(o.p))
	all = append(all, args...)
	r, _, _ := syscall.SyscallN(fn, all...)
	return r
}

// dxLive 统计尚未 Release 的 COM 对象数，用于泄漏测试。
var dxLive atomic.Int64

func (o comObj) release() {
	if o.p != nil {
		o.call(2)
		dxLive.Add(-1)
	}
}

func dxTrack(p unsafe.Pointer) comObj {
	if p != nil {
		dxLive.Add(1)
	}
	return comObj{p}
}

func failed(hr uintptr) bool { return int32(hr) < 0 }

type texDesc struct {
	width, height, mipLevels, arraySize, format uint32
	sampleCount, sampleQuality                  uint32
	usage, bindFlags, cpuAccess, miscFlags      uint32
}

type outputDesc struct {
	deviceName [32]uint16
	coords     windows.Rect
	attached   int32
	rotation   uint32
	monitor    uintptr
}

type frameInfo struct {
	lastPresent, lastMouse int64
	accumulated            uint32
	rectsCoalesced         int32
	protectedMasked        int32
	ptrX, ptrY             int32
	ptrVisible             int32
	metaSize, shapeSize    uint32
}

type mappedRes struct {
	pData      unsafe.Pointer
	rowPitch   uint32
	depthPitch uint32
}

// dxgiMoveRect 对应 DXGI_OUTDUPL_MOVE_RECT（POINT SourcePoint + RECT DestinationRect，24 字节）。
type dxgiMoveRect struct {
	SrcX, SrcY int32
	Dst        windows.Rect
}

// dxScratch：COM 调用的出参/入参存放处（包级变量地址稳定），由 dxgiMu 保护。
var dxScratch struct {
	out1, out2   unsafe.Pointer
	featLevel    uint32
	metaRequired uint32
	od           outputDesc
	td           texDesc
	fi           frameInfo
	mapped       mappedRes
}

type dxgiDisplay struct {
	device, ctx, dup, staging comObj
	rect                      image.Rectangle
	last                      *image.RGBA
	dirtyBuf                  []windows.Rect
	moveBuf                   []dxgiMoveRect
	retryAt                   time.Time
	lastErr                   error
	// 最近一次 AcquireNextFrame 交付的光标采样（显示器本地物理像素）。
	// 纯光标移动（lastPresent==0）也会更新，所以"光标动了但画面没动"也能上报。
	// rect 是显示器物理矩形，其宽高随采样一起带给前端做坐标换算（见 DesktopCursor.ScreenW/H）。
	cursorX, cursorY int32
	cursorVisible    bool
	cursorKnown      bool
}

var (
	dxgiMu       sync.Mutex
	dxgiDisplays = map[int]*dxgiDisplay{}
	dxgiStats    struct {
		dxgiFrames, cachedFrames, gdiFrames atomic.Int64
		// 取到新帧时各段累计纳秒：等待新帧(Acquire)、拷贝+Map、BGRA→RGBA 转换
		acquireNs, copyNs, convNs atomic.Int64
	}
)

func dxgiEnabled() bool {
	switch dxgiMode {
	case "gdi":
		return false
	case "dxgi":
		return true
	}
	return dxgiDefaultOn
}

// winCaptureAuto 是 DesktopOps.Capture 的实现：优先 DXGI，失败回退 GDI。
func winCaptureAuto(display int) (*image.RGBA, image.Rectangle, error) {
	img, rect, _, _, err := winCaptureAutoHint(display)
	return img, rect, err
}

// winCaptureAutoHint 是 DesktopOps.CaptureHint 的实现：DXGI 路径返回脏区提示，GDI 回退路径 prev=nil。
// desktopCaptureClass 返回当前实际使用的抓屏后端，供帧头 Reserved 上报：
// 1=DXGI 桌面复制，2=GDI BitBlt。优先看最近真正产出过帧的后端，未出帧时按配置推断。
func desktopCaptureClass() uint8 {
	if dxgiStats.dxgiFrames.Load() > 0 {
		return 1
	}
	if dxgiStats.gdiFrames.Load() > 0 {
		return 2
	}
	if dxgiEnabled() {
		return 1
	}
	return 2
}

func winCaptureAutoHint(display int) (*image.RGBA, image.Rectangle, *image.RGBA, image.Rectangle, error) {
	if !dxgiEnabled() {
		img, r, err := winCapture(display)
		return img, r, nil, image.Rectangle{}, err
	}
	rect, err := monitorRect(display)
	if err != nil {
		return nil, rect, nil, image.Rectangle{}, err
	}
	if img, prev, dirty, ok := dxgiCaptureHint(display, rect); ok {
		return img, rect, prev, dirty, nil
	}
	dxgiStats.gdiFrames.Add(1)
	img, r, err := winCapture(display)
	if err == nil {
		dxgiSeed(display, rect, img)
	}
	return img, r, nil, image.Rectangle{}, err
}

// dxgiSeed 在 duplication 已建立但还没有桌面帧（屏幕静止）时，用 GDI 帧作为缓存，
// 这样后续 AcquireNextFrame 超时能返回正确画面。
func dxgiSeed(display int, rect image.Rectangle, img *image.RGBA) {
	dxgiMu.Lock()
	defer dxgiMu.Unlock()
	if d := dxgiDisplays[display]; d != nil && !d.dup.nil() && d.last == nil && d.rect == rect {
		d.last = img
	}
}

func dxgiCapture(display int, rect image.Rectangle) (*image.RGBA, bool) {
	img, _, _, ok := dxgiCaptureHint(display, rect)
	return img, ok
}

func dxgiCaptureHint(display int, rect image.Rectangle) (*image.RGBA, *image.RGBA, image.Rectangle, bool) {
	dxgiMu.Lock()
	defer dxgiMu.Unlock()
	d := dxgiDisplays[display]
	if d == nil {
		d = &dxgiDisplay{}
		dxgiDisplays[display] = d
	}
	if !d.dup.nil() && d.rect != rect { // 分辨率/布局变化
		d.close()
		d.last = nil
	}
	if d.dup.nil() {
		if time.Now().Before(d.retryAt) {
			return nil, nil, image.Rectangle{}, false
		}
		if err := d.init(rect); err != nil {
			d.fail(err)
			return nil, nil, image.Rectangle{}, false
		}
	}
	img, prev, dirty, err := d.grabHint()
	if errors.Is(err, errDXTimeoutNoCache) {
		return nil, nil, image.Rectangle{}, false // 首帧即超时：本次用 GDI，不算失败
	}
	if errors.Is(err, errDXAccessLost) { // 分辨率切换/UAC/锁屏：立即重建一次
		d.close()
		d.last = nil
		if e := d.init(rect); e == nil {
			img, prev, dirty, err = d.grabHint()
		} else {
			err = e
		}
	}
	if err != nil {
		if errors.Is(err, errDXTimeoutNoCache) {
			return nil, nil, image.Rectangle{}, false
		}
		d.fail(err)
		return nil, nil, image.Rectangle{}, false
	}
	return img, prev, dirty, true
}

// fail 释放资源并安排 dxgiRetryInterval 之后才重试。
func (d *dxgiDisplay) fail(err error) {
	d.close()
	d.last = nil
	d.lastErr = err
	d.retryAt = time.Now().Add(dxgiRetryInterval)
	if desktopTraceOn {
		fmt.Fprintf(os.Stderr, "[desktop-dxgi] 回退 GDI（%v 后重试）: %v\n", dxgiRetryInterval, err)
	}
}

func (d *dxgiDisplay) close() {
	d.staging.release()
	d.dup.release()
	d.ctx.release()
	d.device.release()
	d.staging, d.dup, d.ctx, d.device = comObj{}, comObj{}, comObj{}, comObj{}
	d.dirtyBuf, d.moveBuf = nil, nil
}

// dxgiReleaseAll 释放所有显示器的 COM 对象与缓存帧（空闲回收调用）。
func dxgiReleaseAll() {
	dxgiMu.Lock()
	defer dxgiMu.Unlock()
	for k, d := range dxgiDisplays {
		d.close()
		delete(dxgiDisplays, k)
	}
}

var (
	errDXAccessLost     = errors.New("DXGI_ERROR_ACCESS_LOST")
	errDXTimeoutNoCache = errors.New("首帧等待超时")
)

func hrErr(name string, hr uintptr) error {
	return fmt.Errorf("%s: HRESULT 0x%08X", name, uint32(hr))
}

// init 为 rect 对应的 output 创建 device、duplication 和 staging texture。
func (d *dxgiDisplay) init(rect image.Rectangle) (err error) {
	if dxgiForceFail {
		return errors.New("测试钩子强制 DXGI 失败")
	}
	ensureDPIAware()
	if err := pCreateDXGIFactory1.Find(); err != nil {
		return err
	}
	if err := pD3D11CreateDevice.Find(); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			d.close()
		}
	}()
	sc := &dxScratch
	sc.out1 = nil
	if hr, _, _ := pCreateDXGIFactory1.Call(uintptr(unsafe.Pointer(&iidDXGIFactory1)), uintptr(unsafe.Pointer(&sc.out1))); failed(hr) {
		return hrErr("CreateDXGIFactory1", hr)
	}
	factory := dxTrack(sc.out1)
	defer factory.release()

	var adapter, output comObj
	found := false
	for ai := 0; !found; ai++ {
		sc.out1 = nil
		if hr := factory.call(12, uintptr(ai), uintptr(unsafe.Pointer(&sc.out1))); failed(hr) { // EnumAdapters1
			break
		}
		ad := dxTrack(sc.out1)
		for oi := 0; ; oi++ {
			sc.out1 = nil
			if hr := ad.call(7, uintptr(oi), uintptr(unsafe.Pointer(&sc.out1))); failed(hr) { // EnumOutputs
				break
			}
			out := dxTrack(sc.out1)
			if hr := out.call(7, uintptr(unsafe.Pointer(&sc.od))); !failed(hr) && dxOutputMatches(&sc.od, rect) { // GetDesc
				adapter, output, found = ad, out, true
				break
			}
			out.release()
		}
		if !found {
			ad.release()
		}
	}
	if !found {
		return fmt.Errorf("未找到与显示器 %v 匹配的 DXGI output", rect)
	}
	defer adapter.release()
	defer output.release()
	if sc.od.rotation > 1 {
		return fmt.Errorf("显示器旋转 (%d)，DXGI 路径暂不处理", sc.od.rotation)
	}

	// 设备必须建在 output 所属 adapter 上（Optimus/双显卡下 output 通常挂在核显）。
	const createBGRA = 0x20
	sc.out1, sc.out2 = nil, nil
	hr, _, _ := pD3D11CreateDevice.Call(uintptr(adapter.p), 0 /*UNKNOWN*/, 0, createBGRA, 0, 0, 7,
		uintptr(unsafe.Pointer(&sc.out1)), uintptr(unsafe.Pointer(&sc.featLevel)), uintptr(unsafe.Pointer(&sc.out2)))
	if failed(hr) {
		return hrErr("D3D11CreateDevice", hr)
	}
	d.device, d.ctx = dxTrack(sc.out1), dxTrack(sc.out2)

	sc.out1 = nil
	if hr := output.call(0, uintptr(unsafe.Pointer(&iidDXGIOutput1)), uintptr(unsafe.Pointer(&sc.out1))); failed(hr) {
		return hrErr("QueryInterface(IDXGIOutput1)", hr)
	}
	out1 := dxTrack(sc.out1)
	defer out1.release()
	sc.out1 = nil
	if hr := out1.call(22, uintptr(d.device.p), uintptr(unsafe.Pointer(&sc.out1))); failed(hr) { // DuplicateOutput
		return hrErr("DuplicateOutput", hr)
	}
	d.dup = dxTrack(sc.out1)

	// staging texture：CPU 可读，与桌面同尺寸、BGRA。
	sc.td = texDesc{width: uint32(rect.Dx()), height: uint32(rect.Dy()), mipLevels: 1, arraySize: 1,
		format: dxgiFormatBGRA, sampleCount: 1, usage: 3 /*STAGING*/, cpuAccess: 0x20000 /*READ*/}
	sc.out1 = nil
	if hr := d.device.call(5, uintptr(unsafe.Pointer(&sc.td)), 0, uintptr(unsafe.Pointer(&sc.out1))); failed(hr) { // CreateTexture2D
		return hrErr("CreateTexture2D(staging)", hr)
	}
	d.staging = dxTrack(sc.out1)
	d.rect = rect
	d.last = nil
	d.lastErr = nil
	return nil
}

func dxOutputMatches(od *outputDesc, r image.Rectangle) bool {
	c := od.coords
	return od.attached != 0 && int(c.Left) == r.Min.X && int(c.Top) == r.Min.Y &&
		int(c.Right) == r.Max.X && int(c.Bottom) == r.Max.Y
}

// mergeDXGIMetaRects 将 DXGI 返回的 dirty rects 与 move rects（含源区域与目标区域）
// 合并为一个裁剪到 [0,w)x[0,h) 内的脏包围盒。
func mergeDXGIMetaRects(w, h int, dirty []windows.Rect, move []dxgiMoveRect) image.Rectangle {
	bounds := image.Rect(0, 0, w, h)
	var out image.Rectangle
	for _, r := range dirty {
		ir := image.Rect(int(r.Left), int(r.Top), int(r.Right), int(r.Bottom)).Intersect(bounds)
		if !ir.Empty() {
			out = out.Union(ir)
		}
	}
	for _, m := range move {
		dst := image.Rect(int(m.Dst.Left), int(m.Dst.Top), int(m.Dst.Right), int(m.Dst.Bottom))
		mw, mh := dst.Dx(), dst.Dy()
		if mw > 0 && mh > 0 {
			src := image.Rect(int(m.SrcX), int(m.SrcY), int(m.SrcX)+mw, int(m.SrcY)+mh).Intersect(bounds)
			if !src.Empty() {
				out = out.Union(src)
			}
		}
		dst = dst.Intersect(bounds)
		if !dst.Empty() {
			out = out.Union(dst)
		}
	}
	return out
}

// readMetaDirty 在 ReleaseFrame 之前查询本帧的 dirty/move 元数据。
// ok=false 表示元数据不可用，调用方应退回全帧哈希（prev=nil）。
func (d *dxgiDisplay) readMetaDirty(w, h int, metaSize uint32) (image.Rectangle, bool) {
	if metaSize == 0 {
		return image.Rectangle{}, false
	}
	sc := &dxScratch
	rectSize := uint32(unsafe.Sizeof(windows.Rect{}))
	moveSize := uint32(unsafe.Sizeof(dxgiMoveRect{}))

	// 1. GetFrameDirtyRects (vtable[9])
	dirtyNeed := int((metaSize + rectSize - 1) / rectSize)
	if dirtyNeed < 16 {
		dirtyNeed = 16
	}
	if cap(d.dirtyBuf) < dirtyNeed {
		d.dirtyBuf = make([]windows.Rect, dirtyNeed)
	}
	dirtySlice := d.dirtyBuf[:cap(d.dirtyBuf)]
	sc.metaRequired = 0
	hr := d.dup.call(9, uintptr(uint32(len(dirtySlice))*rectSize), uintptr(unsafe.Pointer(&dirtySlice[0])), uintptr(unsafe.Pointer(&sc.metaRequired)))
	runtime.KeepAlive(dirtySlice)
	if uint32(hr) == hrMoreData && sc.metaRequired > 0 {
		n := int((sc.metaRequired + rectSize - 1) / rectSize)
		d.dirtyBuf = make([]windows.Rect, n)
		dirtySlice = d.dirtyBuf
		sc.metaRequired = 0
		hr = d.dup.call(9, uintptr(uint32(len(dirtySlice))*rectSize), uintptr(unsafe.Pointer(&dirtySlice[0])), uintptr(unsafe.Pointer(&sc.metaRequired)))
		runtime.KeepAlive(dirtySlice)
	}
	if failed(hr) {
		return image.Rectangle{}, false
	}
	dirtyCount := int(sc.metaRequired / rectSize)
	if dirtyCount > len(dirtySlice) {
		dirtyCount = len(dirtySlice)
	}
	dirtyRects := dirtySlice[:dirtyCount]

	// 2. GetFrameMoveRects (vtable[10])
	moveNeed := int((metaSize + moveSize - 1) / moveSize)
	if moveNeed < 8 {
		moveNeed = 8
	}
	if cap(d.moveBuf) < moveNeed {
		d.moveBuf = make([]dxgiMoveRect, moveNeed)
	}
	moveSlice := d.moveBuf[:cap(d.moveBuf)]
	sc.metaRequired = 0
	hr = d.dup.call(10, uintptr(uint32(len(moveSlice))*moveSize), uintptr(unsafe.Pointer(&moveSlice[0])), uintptr(unsafe.Pointer(&sc.metaRequired)))
	runtime.KeepAlive(moveSlice)
	if uint32(hr) == hrMoreData && sc.metaRequired > 0 {
		n := int((sc.metaRequired + moveSize - 1) / moveSize)
		d.moveBuf = make([]dxgiMoveRect, n)
		moveSlice = d.moveBuf
		sc.metaRequired = 0
		hr = d.dup.call(10, uintptr(uint32(len(moveSlice))*moveSize), uintptr(unsafe.Pointer(&moveSlice[0])), uintptr(unsafe.Pointer(&sc.metaRequired)))
		runtime.KeepAlive(moveSlice)
	}
	if failed(hr) {
		return image.Rectangle{}, false
	}
	moveCount := int(sc.metaRequired / moveSize)
	if moveCount > len(moveSlice) {
		moveCount = len(moveSlice)
	}
	moveRects := moveSlice[:moveCount]

	merged := mergeDXGIMetaRects(w, h, dirtyRects, moveRects)
	if merged.Empty() {
		// lastPresent != 0 却无有效脏区（例如驱动仅报保护掩码或裁剪后为空）：保守退回全帧哈希，避免漏更新。
		return image.Rectangle{}, false
	}
	return merged, true
}

// grab 取一帧（兼容旧调用方）。
func (d *dxgiDisplay) grab() (*image.RGBA, error) {
	img, _, _, err := d.grabHint()
	return img, err
}

// grabHint 取一帧。屏幕无变化返回缓存帧（可能与上次是同一个 *image.RGBA，调用方只读），
// 并在具备有效脏区元数据时返回 prev 与 dirty 供上层增量哈希。
func (d *dxgiDisplay) grabHint() (*image.RGBA, *image.RGBA, image.Rectangle, error) {
	// 首帧前 DXGI 可能先交付仅光标更新（lastPresent==0）的空纹理，需要继续等真正的桌面帧。
	deadline := time.Now().Add(dxFirstFrameBudget)
	for {
		img, prev, dirty, err, again := d.grabOnce(deadline)
		if !again {
			return img, prev, dirty, err
		}
	}
}

const dxFirstFrameBudget = 200 * time.Millisecond

// noteCursor 记录一次 DXGI 光标采样。ptrX/ptrY 是相对该 output（显示器）左上角的物理像素；
// ptrVisible=0 表示系统正在隐藏光标（例如鼠标在隐藏区或捕获态）。
func (d *dxgiDisplay) noteCursor(x, y, visible int32) {
	// 负坐标（多显示器时指针在左/上方的屏外）按 0 夹取，前端再做一次夹取——这里不做有损
	// 截断，只挡掉明显越界的值，避免被控端传一个荒谬坐标把前端画到画布外。
	if x < 0 {
		x = 0
	}
	if y < 0 {
		y = 0
	}
	d.cursorX, d.cursorY = x, y
	d.cursorVisible = visible != 0
	d.cursorKnown = true
}

// dxgiCursorSample 返回该显示器最近一次光标采样，连同该显示器的物理尺寸（w,h）。
// ok=false 表示还没拿到过任何采样（新连接首帧前），推流据此不发光标帧，避免前端把不存在
// 的指针画在 (0,0)。w,h 供前端把物理坐标换算到缩放后的画布——光标帧可能先于首个画面帧
// 到达，那时前端还拿不到帧头里的 screen_width/height。
func dxgiCursorSample(display int) (x, y int32, visible bool, w, h int, ok bool) {
	dxgiMu.Lock()
	defer dxgiMu.Unlock()
	d := dxgiDisplays[display]
	if d == nil || !d.cursorKnown {
		return 0, 0, false, 0, 0, false
	}
	return d.cursorX, d.cursorY, d.cursorVisible, d.rect.Dx(), d.rect.Dy(), true
}

// grabOnce 取一次；again=true 表示拿到的是无画面的光标更新且还没有缓存，应重试。
func (d *dxgiDisplay) grabOnce(deadline time.Time) (img, prev *image.RGBA, dirty image.Rectangle, err error, again bool) {
	sc := &dxScratch
	sc.out1 = nil
	t0 := time.Now()
	hr := d.dup.call(8, dxAcquireTimeoutMs, uintptr(unsafe.Pointer(&sc.fi)), uintptr(unsafe.Pointer(&sc.out1))) // AcquireNextFrame
	switch {
	case uint32(hr) == hrWaitTimeout:
		if d.last != nil {
			dxgiStats.cachedFrames.Add(1)
			return d.last, d.last, image.Rectangle{}, nil, false
		}
		return nil, nil, image.Rectangle{}, errDXTimeoutNoCache, false
	case uint32(hr) == hrAccessLost:
		return nil, nil, image.Rectangle{}, errDXAccessLost, false
	case failed(hr):
		return nil, nil, image.Rectangle{}, hrErr("AcquireNextFrame", hr), false
	}
	if sc.fi.lastPresent == 0 {
		// 只有光标更新（画面本身没变）：先把这次光标采样记下来，供桌面推流发独立光标帧。
		// 这是"指针跟随"能工作的关键——纯移动鼠标时画面不动，不会有画面帧来承载光标。
		d.noteCursor(sc.fi.ptrX, sc.fi.ptrY, sc.fi.ptrVisible)
		dxTrack(sc.out1).release()
		d.dup.call(14)
		if d.last != nil {
			dxgiStats.cachedFrames.Add(1)
			return d.last, d.last, image.Rectangle{}, nil, false
		}
		if time.Now().After(deadline) {
			return nil, nil, image.Rectangle{}, errDXTimeoutNoCache, false
		}
		return nil, nil, image.Rectangle{}, nil, true
	}
	// 画面帧同样带着光标采样（ptrX/ptrY 相对该 output）。与画面内容一起更新，
	// 前端就不会出现"画面已变、指针还停在旧位置"。
	d.noteCursor(sc.fi.ptrX, sc.fi.ptrY, sc.fi.ptrVisible)
	res := dxTrack(sc.out1)
	frameHeld := true
	defer func() {
		if frameHeld {
			d.dup.call(14) // ReleaseFrame
		}
	}()
	defer res.release()

	sc.out1 = nil
	if hr := res.call(0, uintptr(unsafe.Pointer(&iidTexture2D)), uintptr(unsafe.Pointer(&sc.out1))); failed(hr) {
		return nil, nil, image.Rectangle{}, hrErr("QueryInterface(ID3D11Texture2D)", hr), false
	}
	tex := dxTrack(sc.out1)
	defer tex.release()
	tex.call(10, uintptr(unsafe.Pointer(&sc.td))) // GetDesc
	w, h := d.rect.Dx(), d.rect.Dy()
	if int(sc.td.width) != w || int(sc.td.height) != h || sc.td.format != dxgiFormatBGRA {
		return nil, nil, image.Rectangle{}, fmt.Errorf("桌面纹理 %dx%d 格式 %d 与期望 %dx%d BGRA 不符（HDR/分辨率切换？）",
			sc.td.width, sc.td.height, sc.td.format, w, h), false
	}
	// 在 ReleaseFrame 前读取脏区/移动区元数据，否则帧释放后元数据失效。
	var metaDirty image.Rectangle
	var metaOK bool
	if d.last != nil && d.last.Bounds() == image.Rect(0, 0, w, h) {
		metaDirty, metaOK = d.readMetaDirty(w, h, sc.fi.metaSize)
	}
	t1 := time.Now()
	d.ctx.call(47, uintptr(d.staging.p), uintptr(tex.p)) // CopyResource
	d.dup.call(14)                                       // ReleaseFrame（拷贝已入队）
	frameHeld = false

	if hr := d.ctx.call(14, uintptr(d.staging.p), 0, 1 /*MAP_READ*/, 0, uintptr(unsafe.Pointer(&sc.mapped))); failed(hr) {
		return nil, nil, image.Rectangle{}, hrErr("Map(staging)", hr), false
	}
	defer d.ctx.call(15, uintptr(d.staging.p), 0) // Unmap
	pitch := int(sc.mapped.rowPitch)
	if pitch < w*4 {
		return nil, nil, image.Rectangle{}, fmt.Errorf("RowPitch %d 小于 %d", pitch, w*4), false
	}
	src := unsafe.Slice((*byte)(sc.mapped.pData), pitch*(h-1)+w*4)
	t2 := time.Now()
	img = image.NewRGBA(image.Rect(0, 0, w, h))
	parallelRows(h, 64, func(lo, hi int) {
		for y := lo; y < hi; y++ {
			// 按 32 位字整体换 R/B：BGRA(小端字 0xAARRGGBB) → RGBA(字 0xAABBGGRR)，alpha 置 255。
			s := unsafe.Slice((*uint32)(unsafe.Pointer(&src[y*pitch])), w)
			dd := unsafe.Slice((*uint32)(unsafe.Pointer(&img.Pix[y*w*4])), w)
			for i, v := range s {
				dd[i] = v&0x0000FF00 | (v&0xFF)<<16 | (v>>16)&0xFF | 0xFF000000
			}
		}
	})
	runtime.KeepAlive(src)
	t3 := time.Now()
	dxgiStats.acquireNs.Add(int64(t1.Sub(t0)))
	dxgiStats.copyNs.Add(int64(t2.Sub(t1)))
	dxgiStats.convNs.Add(int64(t3.Sub(t2)))
	prevLast := d.last
	d.last = img
	dxgiStats.dxgiFrames.Add(1)
	if metaOK && prevLast != nil {
		return img, prevLast, metaDirty, nil, false
	}
	return img, nil, image.Rectangle{}, nil, false
}
