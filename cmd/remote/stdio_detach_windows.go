//go:build windows

package main

import (
	"os"

	"golang.org/x/sys/windows"
)

// detachUpgradeStdio Windows 下将本进程的 stdout/stderr 经由 PEB 标准句柄及并发安全的
// atomicFileWriter 切到 os.DevNull 并关闭原 new.log 句柄，释放对 .remote-assist-upgrade-<id>/new.log
// 的占用以便完整删除暂存目录。全程不无锁覆写全局 os.Stdout / os.Stderr 变量，避免 Data Race。
func detachUpgradeStdio() {
	if !stdDetached.CompareAndSwap(false, true) {
		return
	}
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return
	}
	// 先更新原子 writer 与 PEB 标准句柄，确保后续输出和子进程继承均指向 NUL。
	stdOutWriter.setOverride(devNull)
	stdErrWriter.setOverride(devNull)
	_ = windows.SetStdHandle(windows.STD_OUTPUT_HANDLE, windows.Handle(devNull.Fd()))
	_ = windows.SetStdHandle(windows.STD_ERROR_HANDLE, windows.Handle(devNull.Fd()))
	// 再关闭旧句柄释放 upgradeDir/new.log；仅在句柄非控制台（文件重定向）时关闭。
	if os.Stdout != nil && os.Stdout != devNull {
		_ = os.Stdout.Close()
	}
	if os.Stderr != nil && os.Stderr != devNull && os.Stderr != os.Stdout {
		_ = os.Stderr.Close()
	}
}
