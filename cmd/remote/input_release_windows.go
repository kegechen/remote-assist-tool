//go:build windows

package main

import (
	"os"
	"os/signal"
	"syscall"
)

// notifyExitSignals 接管 Windows 上的四类终止。
//
// Go 运行时在 ctrlHandler 里已经做了映射（runtime/os_windows.go:1014-1037）：
//   - CTRL_C_EVENT / CTRL_BREAK_EVENT → SIGINT（os.Interrupt）
//   - CTRL_CLOSE_EVENT（点控制台窗口的 ×、注销）/ CTRL_LOGOFF / CTRL_SHUTDOWN → SIGTERM
//
// 所以两个都接就覆盖了关窗口，不必自己挂 SetConsoleCtrlHandler。关窗口这条路径上，
// 运行时在 sigsend(SIGTERM) 之后调用 block() 无限阻塞（注释原文"Windows terminates
// the process after this handler returns. Block indefinitely to give signal handlers
// a chance to clean up"），控制台处理函数因此不返回，系统给的约 5 秒窗口全部留给
// 这里的抬键 goroutine。超出窗口仍没跑完的，由系统强杀——抬键是尽力而为。
func notifyExitSignals(ch chan<- os.Signal) {
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
}

// redeliverDefaultSignal Windows 没有"重新投递信号"：token 中断的默认处置就是退出，
// 这里等价地以 130（Ctrl+C 惯例退出码）结束。
func redeliverDefaultSignal(os.Signal) {
	os.Exit(130)
}
