//go:build windows

package tools

import (
	"errors"
	"strings"

	"golang.org/x/sys/windows"
)

// 图形会话环境探测：让 Agent 在锁屏/无头时立刻知道「不是自己点错了」，改走 exec。
//   - interactive：当前输入桌面是 Default（正常可截屏/注入）；
//   - locked：输入桌面是 Winlogon / Screen-saver 等安全或非交互桌面（锁屏、UAC 安全桌面）；
//   - headless：打不开输入桌面且无前台窗口（服务会话 / 无登录会话 / 无显示器）。

var pGetProcessWindowSta = user32.NewProc("GetProcessWindowStation")

// deskReadObjects DESKTOP_READOBJECTS：探测输入桌面只需读权限。
const deskReadObjects = 0x0001

// winDesktopEnv 返回 "interactive" | "locked" | "headless"。
func winDesktopEnv() string {
	// 先看进程所在窗口站：服务/会话 0 不在 WinSta0，一定没有可截的交互桌面。
	inWinSta0 := false
	if ws, _, _ := pGetProcessWindowSta.Call(); ws != 0 {
		name := desktopName(ws)
		if name != "" && !strings.EqualFold(name, "WinSta0") {
			return "headless"
		}
		if strings.EqualFold(name, "WinSta0") {
			inWinSta0 = true
		}
	}
	h, _, e := pOpenInputDesktop.Call(0, 0, deskReadObjects)
	if h == 0 {
		// 在 WinSta0 交互窗口站中，非 LocalSystem 进程遇锁屏/UAC 安全桌面时 OpenInputDesktop
		// 返回 ERROR_ACCESS_DENIED 且 GetForegroundWindow() 恒为 NULL，直接判 locked。
		if inWinSta0 && errors.Is(e, windows.ERROR_ACCESS_DENIED) {
			return "locked"
		}
		// 其余错误下若有前台窗口也视为被安全桌面遮挡，否则为无头。
		if fg, _, _ := pGetForegroundWindow.Call(); fg != 0 {
			return "locked"
		}
		return "headless"
	}
	defer pCloseDesktop.Call(h)
	name := desktopName(h)
	if name == "" || strings.EqualFold(name, "Default") {
		return "interactive"
	}
	// Winlogon（锁屏/UAC）、Screen-saver（屏保）等都算 locked：用户此刻不在正常桌面。
	return "locked"
}
