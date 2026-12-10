//go:build windows

package main

import (
	"os"
	"os/signal"
	"syscall"
)

// notifyExitSignals 接管 Windows 上的四类终止。
//
// Go 运行时在 ctrlHandler 里已经做了映射（runtime/os_windows.go）：
//   - CTRL_C_EVENT / CTRL_BREAK_EVENT → SIGINT（os.Interrupt）
//   - CTRL_CLOSE_EVENT（点控制台窗口的 ×、注销）/ CTRL_LOGOFF / CTRL_SHUTDOWN → SIGTERM
//
// 所以两个都接就覆盖了关窗口，不必自己挂 SetConsoleCtrlHandler；运行时在 SIGTERM
// 之后再阻塞，正好留给这里抬键的时间（系统给的约 5 秒窗口）。
func notifyExitSignals(ch chan<- os.Signal) {
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
}

// redeliverDefaultSignal Windows 没有"重新投递信号"：token 中断的默认处置就是退出，
// 这里等价地以 130（Ctrl+C 惯例退出码）结束。
func redeliverDefaultSignal(os.Signal) {
	os.Exit(130)
}
