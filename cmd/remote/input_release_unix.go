//go:build !windows

package main

import (
	"os"
	"os/signal"
	"syscall"
	"time"
)

// notifyExitSignals 接管终端中断、systemd stop 与关掉终端窗口这三条。
// 跳过已被父进程/nohup 显式忽略（SIG_IGN）的信号，避免把 nohup 后台进程改成拦截 SIGHUP
// 后误抬当前会话按键并耗尽退出监听 goroutine。
func notifyExitSignals(ch chan<- os.Signal) {
	var sigs []os.Signal
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP} {
		if !signal.Ignored(sig) {
			sigs = append(sigs, sig)
		}
	}
	if len(sigs) > 0 {
		signal.Notify(ch, sigs...)
	}
}

// redeliverDefaultSignal 用默认处置（终止并用信号编号作为退出状态）结束自己。
//
// 先 Reset 再自投：signal.Stop 只撤销本 channel，若此刻还有别的 channel 在监听同一个
// 信号（PTY 拉起 shell 期间 withDefaultSignals 会临时 Notify SIGINT/SIGQUIT/SIGHUP），
// 该信号整体仍属"被处理"，自投过去只会投进那个缓冲 1、无人读取的 channel，进程不会退出。
// Reset 撤销该信号的全部监听、恢复默认处置，自投才必然会杀掉自己。
// 若极端竞态下在 Reset 与 Kill 之间又被并发 Notify 吞掉信号，200ms 后以 128+sig 兜底退出。
func redeliverDefaultSignal(sig os.Signal) {
	s, ok := sig.(syscall.Signal)
	if !ok {
		os.Exit(130) // 兜底：按 Ctrl+C 的惯例退出码
	}
	signal.Reset(sig)
	_ = syscall.Kill(os.Getpid(), s)
	time.Sleep(200 * time.Millisecond)
	os.Exit(128 + int(s))
}
