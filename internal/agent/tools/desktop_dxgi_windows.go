//go:build windows

package tools

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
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

	// GetFramePointerShape 返回的形状类型
	dxShapeMonochrome = 1
	dxShapeColor      = 2
	// DXGI_OUTDUPL_POINTER_SHAPE_TYPE_MASKED_COLOR 在 SDK 头文件里是 0x4，与 MONOCHROME(1)/
	// COLOR(2) 并不连号；写成 3 会让真实掩码彩色光标落入 default 被丢弃、退化为默认箭头。
	dxShapeMaskedColor = 4

	// DXGI_ADAPTER_FLAG_SOFTWARE：软件渲染适配器（如 Microsoft Basic Render Driver / WARP）。
	dxgiAdapterFlagSoftware = 2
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

// adapterDesc1 对应 DXGI_ADAPTER_DESC1（严格匹配 32/64 位对齐：x64 312B / Flags@304，x86 296B / Flags@292）。
// LUID 必须拆成 uint32 + int32（与 C struct LUID 4 字节对齐一致），不可合并为 uint64。
type adapterDesc1 struct {
	description           [128]uint16
	vendorID              uint32
	deviceID              uint32
	subSysID              uint32
	revision              uint32
	dedicatedVideoMemory  uintptr
	dedicatedSystemMemory uintptr
	sharedSystemMemory    uintptr
	adapterLuidLow        uint32
	adapterLuidHigh       int32
	flags                 uint32
}

// dxScratch：COM 调用的出参/入参存放处（包级变量地址稳定），由 dxgiMu 保护。
var dxScratch struct {
	out1, out2    unsafe.Pointer
	featLevel     uint32
	metaRequired  uint32
	shapeRequired uint32
	ad1           adapterDesc1
	od            outputDesc
	td            texDesc
	fi            frameInfo
	mapped        mappedRes
	shapeInfo     dxPointerShapeInfo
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
	// 光标形状：最近一次的 ARGB32 位图与哈希。形状只在拖动窗口/切换控件等场景变化，
	// 用哈希判重，未变就不重新编码/发送。shapeHotX/HotY 是热点相对位图左上角的偏移。
	shapePix       []byte
	shapeW, shapeH int
	shapeHotX      int16
	shapeHotY      int16
	shapeColor     bool
	shapeHash      uint64
	shapeOutHash   uint64 // 解码后 RGBA 位图的 shapeHashOf 缓存，供 60Hz 零拷贝判重
	shapeRaw       []byte // GetFramePointerShape 原始缓冲区，复用以减少分配
}

// dxPointerShapeInfo 是 GetFramePointerShape 返回的 DXGI_OUTDUPL_POINTER_SHAPE_INFO 布局（24 字节）。
//
//	Type: 1=MONOCHROME, 2=COLOR, 4=MASKED_COLOR。Width/Height/Pitch 为 u32，其余为热点偏移。
type dxPointerShapeInfo struct {
	shapeType uint32
	width     uint32
	height    uint32
	pitch     uint32
	hotX      int32
	hotY      int32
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
	if img, gotRect, prev, dirty, ok := dxgiCaptureHint(display, rect); ok {
		return img, gotRect, prev, dirty, nil
	}
	dxgiStats.gdiFrames.Add(1)
	img, r, err := winCapture(display)
	if err == nil {
		dxgiSeed(display, r, img)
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
	img, _, _, _, ok := dxgiCaptureHint(display, rect)
	return img, ok
}

func dxgiCaptureHint(display int, rect image.Rectangle) (*image.RGBA, image.Rectangle, *image.RGBA, image.Rectangle, bool) {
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
			return nil, rect, nil, image.Rectangle{}, false
		}
		if err := d.init(rect); err != nil {
			d.fail(err)
			return nil, rect, nil, image.Rectangle{}, false
		}
	}
	img, prev, dirty, err := d.grabHint()
	if errors.Is(err, errDXTimeoutNoCache) {
		return nil, rect, nil, image.Rectangle{}, false // 首帧即超时：本次用 GDI，不算失败
	}
	if errors.Is(err, errDXAccessLost) { // 分辨率切换/UAC/锁屏：先清过期显示器缓存再用最新矩形重建
		d.close()
		d.last = nil
		invalidateMonitorCache()
		if freshRect, rerr := monitorRect(display); rerr == nil {
			rect = freshRect
		}
		if e := d.init(rect); e == nil {
			img, prev, dirty, err = d.grabHint()
		} else {
			err = e
		}
	}
	if err != nil {
		if errors.Is(err, errDXTimeoutNoCache) {
			return nil, rect, nil, image.Rectangle{}, false
		}
		d.fail(err)
		return nil, rect, nil, image.Rectangle{}, false
	}
	return img, rect, prev, dirty, true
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
	// 光标/形状状态也必须复位：分辨率或布局变化触发的 close→重建之间，若沿用旧 rect
	// 的尺寸和旧坐标发帧，前端会按错误比例叠画光标。
	d.rect = image.Rectangle{}
	d.cursorKnown = false
	d.shapePix = nil
	d.shapeHash = 0
	d.shapeOutHash = 0
	d.shapeW, d.shapeH = 0, 0
	d.shapeHotX, d.shapeHotY = 0, 0
	d.shapeColor = false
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
	var swAdapter, swOutput comObj
	var matchedOD, swOD outputDesc
	found := false
	for ai := 0; !found; ai++ {
		sc.out1 = nil
		if hr := factory.call(12, uintptr(ai), uintptr(unsafe.Pointer(&sc.out1))); failed(hr) { // EnumAdapters1
			break
		}
		ad := dxTrack(sc.out1)
		isSoftware := false
		if hr := ad.call(10, uintptr(unsafe.Pointer(&sc.ad1))); !failed(hr) { // IDXGIAdapter1::GetDesc1
			isSoftware = (sc.ad1.flags & dxgiAdapterFlagSoftware) != 0
		}
		keptAd := false
		for oi := 0; ; oi++ {
			sc.out1 = nil
			if hr := ad.call(7, uintptr(oi), uintptr(unsafe.Pointer(&sc.out1))); failed(hr) { // EnumOutputs
				break
			}
			out := dxTrack(sc.out1)
			if hr := out.call(7, uintptr(unsafe.Pointer(&sc.od))); !failed(hr) && dxOutputMatches(&sc.od, rect) { // GetDesc
				if !isSoftware {
					adapter, output, matchedOD, found, keptAd = ad, out, sc.od, true, true
					break
				}
				// 优先匹配硬件 GPU 适配器，仅在全部硬件无命中时兜底使用软件适配器（兼容部分虚拟显示驱动）。
				if swAdapter.nil() {
					swAdapter, swOutput, swOD, keptAd = ad, out, sc.od, true
					break
				}
			}
			out.release()
		}
		if !keptAd {
			ad.release()
		}
	}
	if !found && !swAdapter.nil() {
		adapter, output, matchedOD, found = swAdapter, swOutput, swOD, true
		swAdapter, swOutput = comObj{}, comObj{}
	} else {
		swOutput.release()
		swAdapter.release()
	}
	if !found {
		return fmt.Errorf("未找到与显示器 %v 匹配的 DXGI output", rect)
	}
	defer adapter.release()
	defer output.release()
	if matchedOD.rotation > 1 {
		return fmt.Errorf("显示器旋转 (%d)，DXGI 路径暂不处理", matchedOD.rotation)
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

// noteCursor 记录一次 DXGI 光标采样。ptrX/ptrY 是 DXGI_OUTDUPL_POINTER_POSITION.Position，
// 按微软 DXGI 文档它表示光标位图**左上角**相对该 output 左上角的物理像素（已减过 HotSpot，
// 因此热点靠近左/上边界时合法地为负值）。这里保留原始左上角坐标，在 dxgiCursorSample 返回时
// 再加上 shapeHotX/shapeHotY 还原为热点坐标并做边界夹取，避免与前端热点扣减产生双重偏移。
// ptrVisible=0 表示系统正在隐藏光标（例如鼠标在隐藏区或捕获态）。
func (d *dxgiDisplay) noteCursor(x, y, visible int32) {
	d.cursorX, d.cursorY = x, y
	d.cursorVisible = visible != 0
	d.cursorKnown = true
}

// noteFramePointer 仅在 DXGI_OUTDUPL_FRAME_INFO.LastMouseUpdateTime != 0 时更新光标位置。
// 按微软 DXGI 规范，LastMouseUpdateTime == 0 表示本帧无鼠标更新、PointerPosition 无效（常被清零
// 为 (0,0,false)），必须忽略，否则画面一刷新就会把静止鼠标错清为隐藏/跳到 (0,0)。
func (d *dxgiDisplay) noteFramePointer(lastMouse int64, x, y, visible int32) {
	if lastMouse == 0 {
		return
	}
	d.noteCursor(x, y, visible)
}

// dxgiCursorSample 返回该显示器最近一次光标热点坐标，连同该显示器的物理尺寸（w,h）。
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
	// DXGI PointerPosition 是位图左上角；若有当前形状则加上 HotSpot 还原为真实热点坐标，
	// 与 RATC 协议及前端 (ox = px - hotX*sx) 保持一致。
	hx, hy := d.cursorX, d.cursorY
	if d.shapePix != nil {
		hx += int32(d.shapeHotX)
		hy += int32(d.shapeHotY)
	}
	if hx < 0 {
		hx = 0
	}
	if hy < 0 {
		hy = 0
	}
	return hx, hy, d.cursorVisible, d.rect.Dx(), d.rect.Dy(), true
}

// dxgiCursorShapeHash 零拷贝返回该显示器当前光标形状的哈希（与 shapeHashOf 完全一致）
// 及热点偏移，供 60Hz 推流在形状未变或仅需发送 KEEP_SHAPE 帧时跳过 RGBA 位图深拷贝。
func dxgiCursorShapeHash(display int) (hash uint64, hotX, hotY int16, hasShape bool) {
	dxgiMu.Lock()
	defer dxgiMu.Unlock()
	d := dxgiDisplays[display]
	if d == nil || d.shapePix == nil {
		return 0, 0, 0, false
	}
	return d.shapeOutHash, d.shapeHotX, d.shapeHotY, true
}

// dxgiCursorShape 返回该显示器当前光标形状（RGBA + 热点）。ok=false 表示尚无形状采样
// （从未读到、形状过大被拒、或还没 AcquireNextFrame 过）。形状与坐标独立：形状不可用
// 时推流退回 v1 帧，坐标照常可用。
func dxgiCursorShape(display int) (CursorShapeInfo, bool) {
	dxgiMu.Lock()
	defer dxgiMu.Unlock()
	d := dxgiDisplays[display]
	if d == nil || d.shapePix == nil {
		return CursorShapeInfo{}, false
	}
	out := CursorShapeInfo{
		W: d.shapeW, H: d.shapeH, HotX: d.shapeHotX, HotY: d.shapeHotY, Color: d.shapeColor,
		// 复制一份，避免调用方在读形状时被下一次采样改写（采样在 dxgiMu 下，但编码在锁外）。
		Pix: append([]byte(nil), d.shapePix...),
	}
	return out, true
}

// noteShape 读取并缓存当前光标形状（GetFramePointerShape，vtable[11]）。只能在
// AcquireNextFrame 与 ReleaseFrame 之间调用（形状数据随帧有效）。用哈希判重：形状没变
// 就复用上次缓存，不重新编码，减轻上行与 CPU。
//
// 返回的像素统一转成 RGBA（行优先、无行内填充），与浏览器 ImageData 布局一致。
// 形状过大（>desktopCursorMaxShapeBytes）或类型未知时清空缓存（推流退回无形状），
// 绝不因为形状异常影响坐标上报。
func (d *dxgiDisplay) noteShape(shapeSize uint32) {
	if shapeSize == 0 {
		// 0 表示形状未变化：保留上一份缓存，等解码端继续复用。
		return
	}
	if shapeSize > desktopCursorMaxShapeBytes {
		// 形状过大（如 256×256 彩色 > 64KiB）：清空缓存让前端退回默认箭头，
		// 不能保留旧形状——否则光标切到超大形状后会一直显示上一个形状。
		d.shapeHash = 0
		d.shapeOutHash = 0
		d.shapePix = nil
		d.shapeW, d.shapeH = 0, 0
		d.shapeHotX, d.shapeHotY = 0, 0
		d.shapeColor = false
		return
	}
	// 形状缓冲复用：容量够就复用。make([]byte, shapeSize) 保证 len==cap==shapeSize，
	// 下面的 slice 与 &buf[0] 都在缓冲内，不会越界。
	if uint32(cap(d.shapeRaw)) < shapeSize {
		d.shapeRaw = make([]byte, shapeSize)
	}
	buf := d.shapeRaw[:shapeSize]
	// 传给 COM 的出参指针必须放在受 dxgiMu 保护的包级 dxScratch 中（见文件头说明）：
	// 普通函数 d.dup.call 内部有 slice 分配，局部栈/堆变量转 uintptr 传入可能因栈移动或 GC 悬垂。
	sc := &dxScratch
	sc.shapeRequired = 0
	sc.shapeInfo = dxPointerShapeInfo{}
	// 签名见 dxgi1_2.h：GetFramePointerShape(UINT ShapeBufferSize, void *pShapeBuffer,
	// UINT *pShapeBufferSizeRequired, DXGI_OUTDUPL_POINTER_SHAPE_INFO *pShapeInfo)。
	// **注意有 4 个参数**：第 3 个是「所需大小」出参指针，第 4 个才是 info。漏掉/错位会让
	// 系统把 info 当 UINT* 写、把缺失的第 4 参当野指针解引用，直接访问违例（曾实测崩溃）。
	hr := d.dup.call(11,
		uintptr(shapeSize),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&sc.shapeRequired)),
		uintptr(unsafe.Pointer(&sc.shapeInfo)))
	runtime.KeepAlive(buf)
	if failed(hr) {
		// GetFramePointerShape 失败（如驱动缓冲大小变化/瞬态错）：清空旧形状缓存退回默认箭头，
		// 与超限策略保持一致，避免光标切到新形状后一直显示过期的旧形状。
		d.shapeHash = 0
		d.shapeOutHash = 0
		d.shapePix = nil
		d.shapeW, d.shapeH = 0, 0
		d.shapeHotX, d.shapeHotY = 0, 0
		d.shapeColor = false
		return
	}
	info := sc.shapeInfo
	// 用 (类型,宽,高,内容) 做哈希判重：热点也可能变（一般随形状一起变），一并纳入。
	h := fnv.New64a()
	var hdr [12]byte
	binary.BigEndian.PutUint32(hdr[0:4], info.shapeType)
	binary.BigEndian.PutUint32(hdr[4:8], info.width)
	binary.BigEndian.PutUint32(hdr[8:12], info.height)
	h.Write(hdr[:])
	if info.hotX != 0 || info.hotY != 0 {
		var hb [8]byte
		binary.BigEndian.PutUint32(hb[0:4], uint32(info.hotX))
		binary.BigEndian.PutUint32(hb[4:8], uint32(info.hotY))
		h.Write(hb[:])
	}
	h.Write(buf[:validShapeBytes(info, shapeSize)])
	sum := h.Sum64()
	if sum == d.shapeHash && d.shapePix != nil {
		return // 形状没变，复用缓存
	}

	pix, w, ht, ok := decodePointerShape(info, buf, shapeSize)
	if !ok {
		d.shapeHash = sum
		d.shapeOutHash = 0
		d.shapePix = nil
		d.shapeW, d.shapeH = 0, 0
		d.shapeHotX, d.shapeHotY = 0, 0
		d.shapeColor = false
		return
	}
	d.shapeHash = sum
	d.shapePix = pix
	d.shapeW, d.shapeH = w, ht
	d.shapeHotX = int16(info.hotX)
	d.shapeHotY = int16(info.hotY)
	d.shapeColor = info.shapeType == dxShapeColor || info.shapeType == dxShapeMaskedColor
	d.shapeOutHash = shapeHashOf(CursorShapeInfo{
		W: d.shapeW, H: d.shapeH, HotX: d.shapeHotX, HotY: d.shapeHotY, Color: d.shapeColor, Pix: d.shapePix,
	}, true)
}

// validShapeBytes 返回形状缓冲区里实际有效的字节数，用于哈希。
//   - MONOCHROME：两张 1bpp 位图（AND + XOR）各Height/2 行，Pitch 是单张每行字节数；
//     总有效 = Pitch × Height（= Pitch × 2 × 单张行数）。两张都纳入哈希，任一变化都能识别。
//   - COLOR/MASKED_COLOR：Width×Height 的 32bpp，每行 Pitch（≥ Width×4）字节。
//
// 任何越界都夹到 shapeSize，避免读到缓冲之外的脏数据污染哈希。
func validShapeBytes(info dxPointerShapeInfo, shapeSize uint32) uint32 {
	ht := uint64(info.height)
	w := uint64(info.width)
	if w == 0 || ht == 0 {
		return 0
	}
	var perRow uint64
	switch info.shapeType {
	case dxShapeMonochrome:
		perRow = uint64(info.pitch)
		minRow := ((w + 31) / 32) * 4
		if perRow < minRow {
			perRow = minRow
		}
	case dxShapeColor, dxShapeMaskedColor:
		perRow = uint64(info.pitch)
		if perRow < w*4 {
			perRow = w * 4
		}
	default:
		return 0
	}
	if need := perRow * ht; need <= uint64(shapeSize) {
		return uint32(need)
	}
	return shapeSize
}

// decodePointerShape 把 GetFramePointerShape 的原始数据转成 RGBA（行优先、无行内填充）。
// 支持彩色（每像素 BGRA）与单色（1bpp XOR 掩码 + 1bpp AND 掩码）两类。宽度/高度非法或
// 数据不足时返回 ok=false。MASKED_COLOR 的 alpha 由掩码位决定，与 COLOR 共用 BGRA 解析。
func decodePointerShape(info dxPointerShapeInfo, buf []byte, shapeSize uint32) (pix []byte, w, h int, ok bool) {
	w, h = int(info.width), int(info.height)
	// RATC v2 帧头宽/高用 u8（<=255），展开后 RGBA 字节上限为 desktopCursorMaxShapeBytes（64 KiB）。
	// 单色光标 info.height 是 2×实际高，所以原始 height 上限放宽到 510，下面按实际输出宽高与字节数再严检。
	if w <= 0 || h <= 0 || w > 255 || h > 510 {
		return nil, 0, 0, false
	}
	switch info.shapeType {
	case dxShapeMonochrome:
		// MS 文档（DXGI_OUTDUPL_POINTER_SHAPE_INFO）：单色光标缓冲区是两张 1bpp 位图，
		// **AND（掩码）在前、XOR（颜色）在后**，各高 h/2 行；结构体的 Height 是总高（= 2×
		// 单张高度），Pitch 是单张每行字节数（按 32 位对齐）。早先按「XOR 在前、Height 即
		// 实际高」解析是错的（会上下半错位、读到缓冲外）。
		rowH := h / 2
		if rowH <= 0 || rowH > 255 || w*rowH*4 > desktopCursorMaxShapeBytes {
			return nil, 0, 0, false
		}
		perRow := int(info.pitch)
		minRow := ((w + 31) / 32) * 4
		if perRow < minRow {
			perRow = minRow // 防御：Pitch 异常偏小时按最小对齐算，避免负偏移
		}
		andBase := 0
		xorBase := perRow * rowH
		out := make([]byte, w*rowH*4)
		for y := 0; y < rowH; y++ {
			andRow := andBase + y*perRow
			xorRow := xorBase + y*perRow
			for x := 0; x < w; x++ {
				byteIdx := x / 8
				bit := uint(7 - (x % 8))
				var xorBit, andBit byte
				if andRow+byteIdx < len(buf) {
					andBit = (buf[andRow+byteIdx] >> bit) & 1
				}
				if xorRow+byteIdx < len(buf) {
					xorBit = (buf[xorRow+byteIdx] >> bit) & 1
				}
				o := (y*w + x) * 4
				// 硬件合成是 (屏幕 AND 掩码) XOR 颜色，但拿不到底层画面无法真做合成；
				// 渲染成可辨认的黑白光标（与系统默认箭头观感一致）：
				//   AND=1,XOR=0 → 透明（指针外轮廓）
				//   AND=0,XOR=1 → 白
				//   AND=0,XOR=0 → 黑（箭头主体）
				//   AND=1,XOR=1 → 黑（本应反色，无底色时按黑处理，保证可见）
				switch {
				case andBit == 1 && xorBit == 0:
					out[o+0], out[o+1], out[o+2], out[o+3] = 0, 0, 0, 0 // 透明
				case andBit == 0 && xorBit == 1:
					out[o+0], out[o+1], out[o+2], out[o+3] = 0xff, 0xff, 0xff, 0xff // 白
				default:
					out[o+0], out[o+1], out[o+2], out[o+3] = 0, 0, 0, 0xff // 黑
				}
			}
		}
		return out, w, rowH, true
	case dxShapeColor, dxShapeMaskedColor:
		if h > 255 || w*h*4 > desktopCursorMaxShapeBytes {
			return nil, 0, 0, false
		}
		out := make([]byte, w*h*4)
		pitch := int(info.pitch)
		if pitch < w*4 {
			return nil, 0, 0, false
		}
		for y := 0; y < h; y++ {
			row := y * pitch
			if row+w*4 > len(buf) {
				break
			}
			for x := 0; x < w; x++ {
				b := buf[row+x*4+0]
				g := buf[row+x*4+1]
				r := buf[row+x*4+2]
				a := buf[row+x*4+3]
				o := (y*w + x) * 4
				if info.shapeType == dxShapeColor {
					// COLOR (0x2)：标准 32bpp ARGB 位图，必须保留原始 alpha 通道
					// （透明背景 a=0，阴影/抗锯齿半透明），强置 0xff 会画出实心黑方块。
					out[o+0], out[o+1], out[o+2], out[o+3] = r, g, b, a
					continue
				}
				// MASKED_COLOR (0x4)：按微软 DXGI 文档，alpha 位是掩码（仅 0 或 0xFF）：
				//   - a == 0：用 RGB 直接替换屏幕像素（不透明原色）；
				//   - a != 0 (0xFF)：与屏幕像素做 XOR。其中 RGB=(0,0,0) 表示 screen XOR 0 = 屏幕不变（透明背景），
				//     非零 RGB 拿不到底色无法真 XOR，按反色近似为不透明像素以保证可见。
				if a == 0 {
					out[o+0], out[o+1], out[o+2], out[o+3] = r, g, b, 0xff
				} else if r == 0 && g == 0 && b == 0 {
					out[o+0], out[o+1], out[o+2], out[o+3] = 0, 0, 0, 0
				} else {
					out[o+0], out[o+1], out[o+2], out[o+3] = 0xff-r, 0xff-g, 0xff-b, 0xff
				}
			}
		}
		return out, w, h, true
	}
	return nil, 0, 0, false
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
		// noteShape 首行有 shapeSize==0 短路，放在 lastMouse 判断前可兼容仅报 shapeSize 的驱动；
		// 坐标/可见性严格在 lastMouse != 0 时才更新（DXGI 规范：lastMouse==0 时 PointerPosition 无效）。
		d.noteShape(sc.fi.shapeSize) // 必须在 ReleaseFrame 之前读
		d.noteFramePointer(sc.fi.lastMouse, sc.fi.ptrX, sc.fi.ptrY, sc.fi.ptrVisible)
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
	// 画面帧可能同时带着光标采样：先更新形状，坐标仅在 lastMouse != 0 时更新，
	// 否则鼠标静止、画面刷新时会把既有光标状态覆盖成无效的 (0,0,false) 导致光标瞬间消失。
	d.noteShape(sc.fi.shapeSize) // 必须在 ReleaseFrame 之前读
	d.noteFramePointer(sc.fi.lastMouse, sc.fi.ptrX, sc.fi.ptrY, sc.fi.ptrVisible)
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
