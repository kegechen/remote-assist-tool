//go:build windows

package tools

import (
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows 安全桌面（Winlogon / UAC / 屏保）跟随机制：
//
// Windows 的桌面归属是 OS 线程级属性（SetThreadDesktop），而 Go 的 goroutine 会在
// 多个 OS 线程间自由调度。因此将「抓屏」与「键鼠注入」分别固定在两条独立的
// runtime.LockOSThread() 专用工作线程上：
//   - 抓屏线程（winCapLane）：每次抓屏/枚举显示器前检查当前活跃输入桌面，若切换了
//     桌面（如 Default <-> Winlogon），自动释放失效的 GDI/DXGI 上下文并切到新桌面。
//   - 输入线程（winInputLane）：每次键鼠注入前同样跟随输入桌面，且不与抓屏的
//     AcquireNextFrame 等待互相阻塞。
//
// 权限说明：
//   - 以 LocalSystem（Windows 服务在活跃会话拉起）运行时，OpenInputDesktop +
//     SetThreadDesktop 可无缝切入 Winlogon 锁屏桌面与 UAC 安全桌面；
//   - 以普通用户或管理员提权运行时，切入 Winlogon 会返回 ACCESS_DENIED，此处静默
//     保留原桌面，不影响既有行为。

var (
	pOpenInputDesktop            = user32.NewProc("OpenInputDesktop")
	pSetThreadDesktop            = user32.NewProc("SetThreadDesktop")
	pCloseDesktop                = user32.NewProc("CloseDesktop")
	pGetThreadDesktop            = user32.NewProc("GetThreadDesktop")
	pGetUserObjectInformationW   = user32.NewProc("GetUserObjectInformationW")
	kernel32Desk                 = windows.NewLazySystemDLL("kernel32.dll")
	pGetCurrentThreadId          = kernel32Desk.NewProc("GetCurrentThreadId")
)

const (
	uoiName = 2 // UOI_NAME

	// 抓屏与键鼠注入所需的桌面访问权限掩码。
	desktopAccessAll = 0x0001 | // DESKTOP_READOBJECTS
		0x0002 | // DESKTOP_CREATEWINDOW
		0x0004 | // DESKTOP_CREATEMENU
		0x0008 | // DESKTOP_HOOKCONTROL
		0x0010 | // DESKTOP_JOURNALRECORD
		0x0020 | // DESKTOP_JOURNALPLAYBACK
		0x0040 | // DESKTOP_ENUMERATE
		0x0080 | // DESKTOP_WRITEOBJECTS
		0x0100   // DESKTOP_SWITCHDESKTOP
)

// winDeskLane 代表一条固定在单个 OS 线程上的桌面操作队列。
type winDeskLane struct {
	once    sync.Once
	started atomic.Bool
	reqCh   chan func()
	onEnter func() // 可选：每次桌面切换成功后在当前 OS 线程上执行的清理钩子
}

type winDeskState struct {
	curName string
	hDesk   uintptr // 本线程当前持有的、由 OpenInputDesktop 打开的句柄（切换后关闭旧句柄）
}

var (
	winCapLane = &winDeskLane{
		onEnter: func() {
			invalidateMonitorCache()
			capMu.Lock()
			capSt.release()
			capMu.Unlock()
			dxgiReleaseAll()
		},
	}
	winInputLane = &winDeskLane{}
)

func (l *winDeskLane) start() {
	l.once.Do(func() {
		l.reqCh = make(chan func())
		l.started.Store(true)
		go func() {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			var st winDeskState
			// 记录初始线程桌面名，避免首次即不必要地调用 SetThreadDesktop。
			if tid, _, _ := pGetCurrentThreadId.Call(); tid != 0 {
				if hCur, _, _ := pGetThreadDesktop.Call(tid); hCur != 0 {
					st.curName = desktopName(hCur)
				}
			}
			for fn := range l.reqCh {
				if syncInputDesktop(&st) && l.onEnter != nil {
					l.onEnter()
				}
				fn()
			}
		}()
	})
}

// do 在该 lane 绑定的 OS 线程上同步执行 fn，执行前自动同步到当前输入桌面。
func (l *winDeskLane) do(fn func()) {
	l.start()
	done := make(chan struct{})
	l.reqCh <- func() {
		defer close(done)
		fn()
	}
	<-done
}

// doIfStarted 仅在该 lane 已启动时投递到其 OS 线程执行，否则在当前协程直接执行，
// 避免空闲回收等场景无谓拉起常驻 OS 线程。
func (l *winDeskLane) doIfStarted(fn func()) {
	if l.started.Load() {
		l.do(fn)
		return
	}
	fn()
}

// desktopName 查询 HDESK 的对象名（如 "Default"、"Winlogon"、"Screen-saver"）。
func desktopName(hDesk uintptr) string {
	if hDesk == 0 {
		return ""
	}
	var buf [128]uint16
	var needed uint32
	r, _, _ := pGetUserObjectInformationW.Call(
		hDesk,
		uoiName,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)*2),
		uintptr(unsafe.Pointer(&needed)),
	)
	if r == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf[:])
}

// syncInputDesktop 检查当前活跃输入桌面是否变化；若变化则尝试将当前 OS 线程切过去。
// 返回 true 表示本次成功切换到了新桌面（调用方应重建依赖旧桌面的 GDI/DXGI 资源）。
func syncInputDesktop(st *winDeskState) bool {
	hIn, _, _ := pOpenInputDesktop.Call(0, 0, desktopAccessAll)
	if hIn == 0 {
		// 非 SYSTEM 进程在锁屏/UAC 桌面下会返回 ACCESS_DENIED，静默保持现状。
		return false
	}
	name := desktopName(hIn)
	if name == "" || name == st.curName {
		pCloseDesktop.Call(hIn)
		return false
	}
	if r, _, _ := pSetThreadDesktop.Call(hIn); r == 0 {
		pCloseDesktop.Call(hIn)
		return false
	}
	if st.hDesk != 0 {
		pCloseDesktop.Call(st.hDesk)
	}
	st.hDesk = hIn
	st.curName = name
	return true
}
