//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"
)

const (
	gracefulExitEventPrefixLocal  = `Local\RemoteAssist-GracefulExit-`
	gracefulExitEventPrefixGlobal = `Global\RemoteAssist-GracefulExit-`
	gracefulExitDefaultTimeout    = 3 * time.Second
)

// startGracefulExitListener 在本进程注册按 PID 命名的内核事件：
// 升级收尾（commit / stop-pid / 服务停止）发出该事件后，本进程执行优雅退出
// （释放键鼠、关闭日志并以退出码 0 退出），避免直接 TerminateProcess 硬杀。
// 若同名事件已存在（ERROR_ALREADY_EXISTS），关闭句柄并拒绝监听，防止同会话进程预置
// signaled 事件触发自杀 DoS。返回停止监听的清理函数。
func startGracefulExitListener(isService bool, onExit func()) func() {
	pid := strconv.Itoa(os.Getpid())
	var (
		evt windows.Handle
		err error
	)
	if isService {
		evt, err = createNamedEvent(gracefulExitEventPrefixGlobal + pid)
		if err != nil && evt != 0 {
			_ = windows.CloseHandle(evt)
			evt = 0
		}
	}
	if evt == 0 {
		evt, err = createNamedEvent(gracefulExitEventPrefixLocal + pid)
	}
	if err != nil || evt == 0 {
		if evt != 0 {
			_ = windows.CloseHandle(evt)
		}
		return func() {}
	}
	stopEvt, serr := windows.CreateEvent(nil, 1, 0, nil)
	if serr != nil || stopEvt == 0 {
		_ = windows.CloseHandle(evt)
		return func() {}
	}

	var once sync.Once
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer windows.CloseHandle(evt)
		defer windows.CloseHandle(stopEvt)
		handles := []windows.Handle{evt, stopEvt}
		st, werr := windows.WaitForMultipleObjects(handles, false, windows.INFINITE)
		if werr == nil && st == uint32(windows.WAIT_OBJECT_0) && onExit != nil {
			onExit()
		}
	}()

	return func() {
		once.Do(func() {
			_ = windows.SetEvent(stopEvt)
			<-done
		})
	}
}

func createNamedEvent(name string) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return 0, err
	}
	return windows.CreateEvent(nil, 1, 0, p)
}

func trySignalGracefulExit(pid int) bool {
	s := strconv.Itoa(pid)
	for _, prefix := range []string{gracefulExitEventPrefixGlobal, gracefulExitEventPrefixLocal} {
		p, err := windows.UTF16PtrFromString(prefix + s)
		if err != nil {
			continue
		}
		h, err := windows.OpenEvent(windows.EVENT_MODIFY_STATE, false, p)
		if err != nil || h == 0 {
			continue
		}
		setErr := windows.SetEvent(h)
		_ = windows.CloseHandle(h)
		if setErr == nil {
			return true
		}
	}
	return false
}

// normalizeWinImagePath 规范化 Windows 进程映像路径：依次做绝对路径、EvalSymlinks（展开 8.3 短路径如
// KECHEN~1 与目录 junction/symlink）、Clean 与小写化，确保与 QueryFullProcessImageName 返回值对称比对。
func normalizeWinImagePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	return strings.ToLower(filepath.Clean(p))
}

// processImageMatchesAny 校验已打开进程的完整映像路径是否匹配任一预期路径（防 PID 复用误杀）。
func processImageMatchesAny(handle windows.Handle, expectedPaths []string) bool {
	var nonEmpty []string
	for _, p := range expectedPaths {
		if norm := normalizeWinImagePath(p); norm != "" {
			nonEmpty = append(nonEmpty, norm)
		}
	}
	if len(nonEmpty) == 0 {
		return true
	}
	buf := make([]uint16, 1024)
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(handle, 0, &buf[0], &n); err != nil {
		// 无法查询（极少数权限受限场景）时放行，保持兼容。
		return true
	}
	got := normalizeWinImagePath(windows.UTF16ToString(buf[:n]))
	for _, want := range nonEmpty {
		if got == want {
			return true
		}
	}
	return false
}

// signalGracefulExitAndWait 先校验进程映像（若提供 expectedExePaths）以防 PID 复用误杀，
// 再通过按 PID 命名的内核事件礼貌通知目标进程优雅退出并等待；若目标为旧版本（无该事件）
// 或在 gracefulTimeout 内未退，自动回退 TerminateProcess 硬杀并等其退出。
func signalGracefulExitAndWait(pid int, gracefulTimeout time.Duration, expectedExePaths ...string) error {
	if pid <= 1 {
		return nil
	}
	handle, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return nil
		}
		return err
	}
	defer windows.CloseHandle(handle)
	if status, waitErr := windows.WaitForSingleObject(handle, 0); waitErr == nil && status != uint32(windows.WAIT_TIMEOUT) {
		return nil
	}
	if !processImageMatchesAny(handle, expectedExePaths) {
		// PID 已被操作系统复用给无关进程：原进程早已退出，绝不误杀。
		return nil
	}
	if gracefulTimeout > 0 && trySignalGracefulExit(pid) {
		ms := uint32(gracefulTimeout.Milliseconds())
		if ms == 0 {
			ms = 1
		}
		if status, waitErr := windows.WaitForSingleObject(handle, ms); waitErr == nil && status == uint32(windows.WAIT_OBJECT_0) {
			return nil
		}
	}
	if err := windows.TerminateProcess(handle, 1); err != nil {
		// 可能恰在优雅退出窗口末与 TerminateProcess 并发结束，复查一次句柄状态避免误报。
		if status, waitErr := windows.WaitForSingleObject(handle, 100); waitErr == nil && status == uint32(windows.WAIT_OBJECT_0) {
			return nil
		}
		return err
	}
	status, err := windows.WaitForSingleObject(handle, 10_000)
	if err != nil {
		return err
	}
	if status == uint32(windows.WAIT_TIMEOUT) {
		return errors.New("timed out waiting for process exit")
	}
	return nil
}

// waitProcessExit 等待指定 PID 退出（用于继任进程在旧进程释放映像句柄后立即删除旧 exe）。
func waitProcessExit(pid int, timeout time.Duration) {
	if pid <= 1 {
		return
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil || h == 0 {
		return
	}
	defer windows.CloseHandle(h)
	ms := uint32(timeout.Milliseconds())
	if ms == 0 {
		ms = 1
	}
	_, _ = windows.WaitForSingleObject(h, ms)
}

func isProcessAlive(pid int) bool {
	if pid <= 1 {
		return false
	}
	h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil || h == 0 {
		return false
	}
	defer windows.CloseHandle(h)
	st, werr := windows.WaitForSingleObject(h, 0)
	return werr == nil && st == uint32(windows.WAIT_TIMEOUT)
}

func removeFileWithRetry(path string, timeout time.Duration) error {
	if path == "" {
		return nil
	}
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		if err := os.Remove(path); err == nil || errors.Is(err, os.ErrNotExist) {
			return nil
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("remove %s: %w", path, lastErr)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
