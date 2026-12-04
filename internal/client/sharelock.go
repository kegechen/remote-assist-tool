package client

import (
	"errors"
	"fmt"
	"io"
	"os"
)

const (
	shareLockFileName = ".remote_assist_share.lock"
	// shareServiceLockFileName 是服务模式下 share 的单实例锁文件名。服务 share 与用户手工
	// 启动的 share 并发运行是设计内的用法（服务常驻 + 临时排障），共用一把锁会让后来者
	// 直接退出；两者又各自只有一份，所以各用一把锁。
	shareServiceLockFileName = ".remote_assist_share_service.lock"
)

var ErrShareAlreadyRunning = errors.New("已有 share 正在运行，请先退出该进程或使用 --new-instance")

type shareInstanceLock struct {
	file *os.File
}

// ShareInstanceLockResult 是热升级异步接管默认实例锁的结果。Gate 是交接门锁句柄：
// 接管者在等到主锁之前一直持有它，调用方可以在「old 已退出但接管者还没拿到主锁」的
// 空隙里用它挡掉第三个 share。
type ShareInstanceLockResult struct {
	Lock io.Closer
	Gate io.Closer
	Err  error
}

// shareLockName 按 daemon 选择锁文件名：服务模式的 share 与默认实例互不排斥。
func shareLockName(daemon bool) string {
	if daemon {
		return shareServiceLockFileName
	}
	return shareLockFileName
}

func shareLockFullPath(daemon bool) (string, error) {
	return shareInstanceLockPath(shareLockName(daemon))
}

// AcquireShareInstanceLock 获取默认 share 的用户级单实例锁。调用方必须在退出时 Close；
// 进程异常结束时操作系统也会自动释放文件锁。
func AcquireShareInstanceLock() (io.Closer, error) {
	return AcquireShareInstanceLockFor(false)
}

// AcquireShareInstanceLockFor 同 AcquireShareInstanceLock，daemon 为 true 时使用服务专用
// 锁文件。普通 share 与服务 share 各持一把锁，互不影响。
func AcquireShareInstanceLockFor(daemon bool) (io.Closer, error) {
	path, err := shareLockFullPath(daemon)
	if err != nil {
		return nil, err
	}
	lock, err := acquireShareInstanceLock(path)
	if err != nil {
		if errors.Is(err, ErrShareAlreadyRunning) {
			return nil, fmt.Errorf("%w（锁文件: %s）", err, path)
		}
		return nil, fmt.Errorf("建立 share 单实例锁失败(%s): %w", path, err)
	}
	return lock, nil
}

// BeginShareInstanceLockHandover 供热升级接管进程使用。它先同步持有交接门锁，再异步
// 等待 old 释放主锁；普通启动必须先经过门锁，因此接管者排队和取得主锁之间没有窗口。
func BeginShareInstanceLockHandover() (<-chan ShareInstanceLockResult, error) {
	return beginShareInstanceLockHandover(false)
}

// BeginServiceInstanceLockHandover 同 BeginShareInstanceLockHandover，但针对服务专用锁。
func BeginServiceInstanceLockHandover() (<-chan ShareInstanceLockResult, error) {
	return beginShareInstanceLockHandover(true)
}

func beginShareInstanceLockHandover(daemon bool) (<-chan ShareInstanceLockResult, error) {
	path, err := shareLockFullPath(daemon)
	if err != nil {
		return nil, err
	}
	result, err := beginShareInstanceLockHandoverAt(path)
	if err != nil {
		return nil, fmt.Errorf("开始接管 share 单实例锁失败(%s): %w", path, err)
	}
	return result, nil
}

func acquireShareInstanceLock(path string) (*shareInstanceLock, error) {
	gate, err := lockShareFile(path + ".handover")
	if err != nil {
		return nil, err
	}
	defer gate.Close()
	return lockShareFile(path)
}

func beginShareInstanceLockHandoverAt(path string) (<-chan ShareInstanceLockResult, error) {
	gate, err := lockShareFile(path + ".handover")
	if err != nil {
		return nil, err
	}
	result := make(chan ShareInstanceLockResult, 1)
	go func() {
		lock, lockErr := waitShareFile(path)
		// 拿到主锁失败时门锁要立刻释放，否则普通启动会被永久挡住；成功时把门锁交给
		// 调用方，由它在拿到主锁后放行。
		if lockErr != nil {
			_ = gate.Close()
			result <- ShareInstanceLockResult{Err: lockErr}
			return
		}
		result <- ShareInstanceLockResult{Lock: lock, Gate: gate}
	}()
	return result, nil
}
