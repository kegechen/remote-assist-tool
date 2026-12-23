//go:build !windows

package main

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

// startGracefulExitListener Unix 端由 SIGTERM 信号处理承担优雅退出，此处为空实现。
func startGracefulExitListener(_ bool, _ func()) func() {
	return func() {}
}

// waitProcessExit 等待指定 PID 退出（供继任进程清理旧备份使用）。
func waitProcessExit(pid int, timeout time.Duration) {
	if pid <= 1 {
		return
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func isProcessAlive(pid int) bool {
	if pid <= 1 {
		return false
	}
	return !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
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
