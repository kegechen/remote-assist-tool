//go:build !windows

package main

import (
	"os"
	"os/signal"
	"syscall"
)

// notifyExitSignals 接管终端中断、systemd stop 与关掉终端窗口这三条。
// 不接 SIGHUP 的话，关掉终端窗口时进程会被直接终止，抬键来不及跑。
func notifyExitSignals(ch chan<- os.Signal) {
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
}

// redeliverDefaultSignal 用默认处置（终止并用信号编号作为退出状态）结束自己。
func redeliverDefaultSignal(sig os.Signal) {
	s, ok := sig.(syscall.Signal)
	if !ok {
		os.Exit(130) // 兜底：按 Ctrl+C 的惯例退出码
	}
	_ = syscall.Kill(os.Getpid(), s)
}
