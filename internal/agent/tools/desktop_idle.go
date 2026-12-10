package tools

import (
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
)

// 远程桌面后端的惰性初始化与空闲回收：
//   - 后端（platformDesktopOps，Windows 下会改进程 DPI 感知）只在启用且首次被调用时构造；
//   - 每次调用后用一个一次性 time.AfterFunc 计时，空闲 desktopIdleTimeout 后释放缓存资源
//     （Windows 内存 DC+DIB、Linux X 连接）；空闲期间没有任何常驻 goroutine（定时器触发才临时起一个）。

// desktopIdleTimeout 空闲多久后释放抓屏/注入的缓存资源；测试可改。
var desktopIdleTimeout = 30 * time.Second

var (
	sharedOpsOnce sync.Once
	sharedOps     *DesktopOps

	idleMu    sync.Mutex
	idleTimer *time.Timer

	inputWakeMu sync.Mutex
	inputWakeCh = make(chan struct{})
)

// desktopInputSignal 返回一个在下次桌面键鼠输入注入后会被关闭的广播通道。
// 调用方必须在抓屏之前获取该通道，避免抓屏期间到达的输入丢失唤醒。
func desktopInputSignal() <-chan struct{} {
	inputWakeMu.Lock()
	ch := inputWakeCh
	inputWakeMu.Unlock()
	return ch
}

// notifyDesktopInput 唤醒所有正在长轮询/低频等待画面变化的抓屏循环。
func notifyDesktopInput() {
	inputWakeMu.Lock()
	close(inputWakeCh)
	inputWakeCh = make(chan struct{})
	inputWakeMu.Unlock()
}

// desktopOpsOverride 非 nil 时替代平台后端。只给测试用：会话收尾与进程退出都会经
// lazyDesktopOps 注入"抬起"事件，测试必须能把它们拦到假后端上，不能真往当前桌面发。
var desktopOpsOverride atomic.Pointer[DesktopOps]

// lazyDesktopOps 返回进程内共享的平台后端，首次调用时才构造。
func lazyDesktopOps() *DesktopOps {
	if o := desktopOpsOverride.Load(); o != nil {
		return o
	}
	sharedOpsOnce.Do(func() { sharedOps = platformDesktopOps() })
	return sharedOps
}

// touchDesktopIdle 记录一次使用并（重新）安排空闲回收。
func touchDesktopIdle() {
	idleMu.Lock()
	defer idleMu.Unlock()
	if idleTimer == nil {
		idleTimer = time.AfterFunc(desktopIdleTimeout, releaseDesktopIdle)
		return
	}
	idleTimer.Reset(desktopIdleTimeout)
}

func releaseDesktopIdle() {
	// 抓屏缓存会常年持有整帧图像（4K 单屏约 33MB），空闲回收时必须一并释放。
	releaseAllFrameCaches()
	platformReleaseIdle()
	// 抓屏/编码期间堆会涨到几十 MB，空闲后主动把空闲页还给系统，让常驻内存回落到使用前水平。
	debug.FreeOSMemory()
}
