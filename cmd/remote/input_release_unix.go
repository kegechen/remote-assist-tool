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
//
// 先 Reset 再自投：signal.Stop 只撤销本 channel，若此刻还有别的 channel 在监听同一个
// 信号（PTY 拉起 shell 期间 withDefaultSignals 会临时 Notify SIGINT/SIGQUIT/SIGHUP），
// 该信号整体仍属"被处理"，自投过去只会投进那个缓冲 1、无人读取的 channel，进程不会退出。
// Reset 撤销该信号的全部监听、恢复默认处置，自投才必然会杀掉自己。
func redeliverDefaultSignal(sig os.Signal) {
	s, ok := sig.(syscall.Signal)
	if !ok {
		os.Exit(130) // 兜底：按 Ctrl+C 的惯例退出码
	}
	signal.Reset(sig)
	_ = syscall.Kill(os.Getpid(), s)
}
