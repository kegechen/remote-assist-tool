//go:build windows

package tools

import (
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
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

// winDeskRespawnCooldown 限制 SetThreadDesktop 返回 ERROR_BUSY 时的线程重建最小间隔，防止极端死循环。
const winDeskRespawnCooldown = 200 * time.Millisecond

// winDeskLane 代表一条固定在单个 OS 线程上的桌面操作队列。
type winDeskLane struct {
	once        sync.Once
	started     atomic.Bool
	workerTID   atomic.Uint32 // 当前活跃 worker 的 OS 线程 ID（供 resyncOnLane 校验防止跨线程竞态）
	reqCh       chan func()
	onEnter     func() // 可选：每次桌面切换成功后在当前 OS 线程上执行的清理钩子
	syncFn      func(*winDeskState) (switched bool, busy bool) // 可选测试钩子，nil 时走 syncInputDesktopDetailed
	st          winDeskState // 仅由当前唯一活跃 worker 串行读写
	lastRespawn time.Time    // 仅由当前唯一活跃 worker 串行读写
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

func (l *winDeskLane) syncDesktop() (switched bool, busy bool) {
	if l.syncFn != nil {
		return l.syncFn(&l.st)
	}
	return syncInputDesktopDetailed(&l.st)
}

func (l *winDeskLane) start() {
	l.once.Do(func() {
		l.reqCh = make(chan func())
		l.started.Store(true)
		go l.runWorker(nil)
	})
}

// runWorker 在独立 OS 线程上运行任务循环。
// 特别注意：此处刻意不使用 defer runtime.UnlockOSThread()；当 SetThreadDesktop 返回
// ERROR_BUSY (170)（说明当前 OS 线程因 D3D/COM/隐式窗口无法原地切换桌面）时，先清理
// 旧资源并派生新 worker 接管当前任务，当前 goroutine 直接 return 不解锁，令 Go runtime
// 销毁该“脏”OS 线程，新 worker 在全新干净 OS 线程上立即绑定目标安全桌面。
func (l *winDeskLane) runWorker(firstFn func()) {
	runtime.LockOSThread()
	tid, _, _ := pGetCurrentThreadId.Call()
	l.workerTID.Store(uint32(tid))
	// 记录初始线程桌面名，避免首次即不必要地调用 SetThreadDesktop。
	l.st = winDeskState{}
	if tid != 0 {
		if hCur, _, _ := pGetThreadDesktop.Call(tid); hCur != 0 {
			l.st.curName = desktopName(hCur)
		}
	}

	execOne := func(fn func()) (respawned bool) {
		switched, busy := l.syncDesktop()
		if busy && time.Since(l.lastRespawn) >= winDeskRespawnCooldown {
			if l.onEnter != nil {
				l.onEnter()
			}
			if l.st.hDesk != 0 {
				pCloseDesktop.Call(l.st.hDesk)
				l.st.hDesk = 0
			}
			l.st.curName = ""
			l.lastRespawn = time.Now()
			l.workerTID.Store(0)
			// 把尚未执行的 fn 交接给全新干净 OS 线程（不解锁当前线程直接返回，由 runtime 销毁）。
			go l.runWorker(fn)
			return true
		}
		if switched && l.onEnter != nil {
			l.onEnter()
		}
		fn()
		return false
	}

	if firstFn != nil {
		if execOne(firstFn) {
			return
		}
	}
	for fn := range l.reqCh {
		if execOne(fn) {
			return
		}
	}
	if l.st.hDesk != 0 {
		pCloseDesktop.Call(l.st.hDesk)
		l.st.hDesk = 0
	}
	l.workerTID.Store(0)
	runtime.UnlockOSThread()
}

// resyncOnLane 供已在当前 lane OS 线程上运行的代码（如 SendInput/SetCursorPos 失败重试）
// 原地重检一次输入桌面。若当前不在本 lane 线程上，直接安全返回 false，绝不重入 reqCh 或竞态读写 st。
func (l *winDeskLane) resyncOnLane() bool {
	if !l.started.Load() {
		return false
	}
	tid, _, _ := pGetCurrentThreadId.Call()
	if tid == 0 || uint32(tid) != l.workerTID.Load() {
		return false
	}
	switched, _ := l.syncDesktop()
	if switched && l.onEnter != nil {
		l.onEnter()
	}
	return switched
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
	switched, _ := syncInputDesktopDetailed(st)
	return switched
}

// syncInputDesktopDetailed 返回 switched（是否切到新桌面）及 busy（SetThreadDesktop 是否返回 ERROR_BUSY）。
func syncInputDesktopDetailed(st *winDeskState) (switched bool, busy bool) {
	hIn, _, _ := pOpenInputDesktop.Call(0, 0, desktopAccessAll)
	if hIn == 0 {
		// 非 SYSTEM 进程在锁屏/UAC 桌面下会返回 ACCESS_DENIED，静默保持现状。
		return false, false
	}
	name := desktopName(hIn)
	if name == "" || name == st.curName {
		pCloseDesktop.Call(hIn)
		return false, false
	}
	if r, _, e := pSetThreadDesktop.Call(hIn); r == 0 {
		pCloseDesktop.Call(hIn)
		return false, e == windows.ERROR_BUSY
	}
	if st.hDesk != 0 {
		pCloseDesktop.Call(st.hDesk)
	}
	st.hDesk = hIn
	st.curName = name
	return true, false
}
