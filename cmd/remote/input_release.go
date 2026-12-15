package main

import (
	"log"
	"os"
	"os/signal"
	"time"

	"github.com/remote-assist/tool/internal/agent/tools"
)

// releaseInputsOnExit 是进程退出路径上的最后一道兜底：用户直接关掉 share（Ctrl+C、
// 关控制台窗口、systemd stop）时，会话收尾的 defer 未必跑得到。
//
// 为什么 defer 不可靠：
//   - share.Run 是无限循环，正常的函数返回永远到不了；
//   - Windows SCM 停服务走 TerminateProcess（service_windows.go），defer 与信号都无效；
//   - taskkill /F、断电同样无解。
//
// 能拦住的是 Ctrl+C / SIGTERM / 关控制台窗口：把它们变成"先抬键，再照原样退出"。
// 拦不住的（强杀）只能靠下次会话开始前清空残留状态，见 internal/agent/tools/desktop_input_state.go。
func releaseInputsOnExit() {
	// 退出路径（含 Windows CTRL_CLOSE_EVENT 约 5 秒宽限）使用短超时，避免注入卡死时把退出流程拖死。
	if n := tools.ReleaseAllInputsWithTimeout(1500 * time.Millisecond); n > 0 {
		log.Printf("退出前抬起了 %d 个仍按住的键/鼠标键", n)
	}
}

// installExitInputRelease 接管退出信号：先抬键，再按原信号的默认语义结束进程。
//
// 注意这里改了退出行为：此前 share 被杀时是直接终止，现在会先走完本函数再退出。
// 抬键是同步的几百微秒量级，不改变可观察的退出时机；Unix 上仍以信号编号退出，
// systemd 的判断（是否重启）不受影响。
func installExitInputRelease() {
	ch := make(chan os.Signal, 1)
	notifyExitSignals(ch)
	go func() {
		sig := <-ch
		// 可能被重复触发（Ctrl+C 连按）：先停掉接管，避免第二个信号把这里再跑一遍。
		signal.Stop(ch)
		releaseInputsOnExit()
		redeliverDefaultSignal(sig)
	}()
}
