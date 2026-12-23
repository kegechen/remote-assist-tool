//go:build !windows

package main

import (
	"os"

	"golang.org/x/sys/unix"
)

// detachUpgradeStdio Unix 下用 dup2 原地将 fd 1 / fd 2 重定向到 /dev/null 再关闭临时 fd：
// 既立即释放对暂存目录中 new.log 的文件引用，又绝不产生 fd 1/2 空洞被后续文件或 socket 复用，
// 同时无需修改 Go 全局 os.Stdout / os.Stderr 变量，零 Data Race。
func detachUpgradeStdio() {
	if !stdDetached.CompareAndSwap(false, true) {
		return
	}
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return
	}
	defer devNull.Close()
	_ = unix.Dup2(int(devNull.Fd()), int(os.Stdout.Fd()))
	_ = unix.Dup2(int(devNull.Fd()), int(os.Stderr.Fd()))
}
