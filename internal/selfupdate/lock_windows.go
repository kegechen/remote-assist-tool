//go:build windows

package selfupdate

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// targetLock 跨进程互斥锁，护住「备份旧 exe → 放候选 → 回滚」及「启动清理旧备份」临界区：
// 服务 share（Session 0 / SYSTEM）与普通用户手工 share 可能指向同一个可执行文件，
// 改用 Windows 内核命名互斥体（CreateMutexW / OpenMutexW），不落盘、不在 exe 目录残留
// .selfupdate.lock；进程崩溃或强杀时内核以 WAIT_ABANDONED 自动释放，永不死锁。
//
// 跨账户互斥：创建 Global\ 互斥体时显式授予 Authenticated Users SYNCHRONIZE|MUTEX_MODIFY_STATE
// （不授 WRITE_DAC/DELETE），普通用户遇 ERROR_ACCESS_DENIED 时先 OpenMutex 共享已有 Global\ 锁，
// 仅在 Global\ 不可创建且不存在时才回退 Local\。
//
// Windows Mutex 归属 OS 线程（同一 OS 线程可重入且 ReleaseMutex 必须在持锁线程调用），
// 因此为每次加锁启动独立 LockOSThread 的轻量 holder goroutine，既保证同进程多 goroutine
// 严格互斥，也保证 Close() 在任意 goroutine 调用都能由原持锁线程安全 ReleaseMutex。
type targetLock struct {
	once     sync.Once
	unlockCh chan struct{}
	doneCh   chan struct{}
}

const mutexSharedAccess = windows.SYNCHRONIZE | windows.MUTEX_MODIFY_STATE

func targetLockKey(target string) string {
	norm := target
	if abs, err := filepath.Abs(target); err == nil {
		norm = abs
	}
	norm = strings.ToLower(filepath.Clean(norm))
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:12])
}

func sharedMutexSecurityAttrs() *windows.SecurityAttributes {
	// SY=LocalSystem(完全控制), BA=Administrators(完全控制),
	// AU=Authenticated Users(仅 SYNCHRONIZE|MUTEX_MODIFY_STATE = 0x00100001)。
	sd, err := windows.SecurityDescriptorFromString("D:(A;;GA;;;SY)(A;;GA;;;BA)(A;;0x00100001;;;AU)")
	if err != nil || sd == nil {
		return nil
	}
	return &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}
}

func createOrOpenNamedMutex(name string, sa *windows.SecurityAttributes) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}
	h, err := windows.CreateMutex(sa, false, p)
	if h != 0 {
		// ERROR_ALREADY_EXISTS 时 CreateMutex 仍返回有效句柄，属于正常共享同名互斥体。
		return h, nil
	}
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		// 对象可能已被高权服务创建，普通用户按最小同步权限 OpenMutex 共享同一把锁。
		if oh, oerr := windows.OpenMutex(mutexSharedAccess, false, p); oerr == nil && oh != 0 {
			return oh, nil
		}
	}
	return 0, err
}

// lockTarget 阻塞直到拿到跨进程排它互斥体（另一次替换进行中时排队等待）。
func lockTarget(target string) (io.Closer, error) {
	key := targetLockKey(target)
	acquired := make(chan error, 1)
	unlockCh := make(chan struct{})
	doneCh := make(chan struct{})

	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(doneCh)

		sa := sharedMutexSecurityAttrs()
		h, err := createOrOpenNamedMutex(`Global\RemoteAssist-SelfUpdate-`+key, sa)
		if err != nil && errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			// 无 SeCreateGlobalPrivilege 且 Global\ 下尚未由服务创建该锁时，回退 Local\。
			h, err = createOrOpenNamedMutex(`Local\RemoteAssist-SelfUpdate-`+key, nil)
		}
		if err != nil {
			acquired <- fmt.Errorf("创建替换互斥锁失败: %w", err)
			return
		}
		defer windows.CloseHandle(h)

		st, err := windows.WaitForSingleObject(h, windows.INFINITE)
		if err != nil {
			acquired <- fmt.Errorf("等待替换互斥锁失败: %w", err)
			return
		}
		if st != uint32(windows.WAIT_OBJECT_0) && st != uint32(windows.WAIT_ABANDONED) {
			acquired <- fmt.Errorf("等待替换互斥锁返回异常状态: 0x%x", st)
			return
		}
		acquired <- nil
		<-unlockCh
		_ = windows.ReleaseMutex(h)
	}()

	if err := <-acquired; err != nil {
		<-doneCh
		return nil, err
	}
	return &targetLock{unlockCh: unlockCh, doneCh: doneCh}, nil
}

func (l *targetLock) Close() error {
	l.once.Do(func() {
		close(l.unlockCh)
		<-l.doneCh
	})
	return nil
}
