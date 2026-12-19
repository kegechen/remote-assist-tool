//go:build windows

package tools

import "strings"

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
	if ws, _, _ := pGetProcessWindowSta.Call(); ws != 0 {
		if name := desktopName(ws); name != "" && !strings.EqualFold(name, "WinSta0") {
			return "headless"
		}
	}
	h, _, _ := pOpenInputDesktop.Call(0, 0, deskReadObjects)
	if h == 0 {
		// 打不开输入桌面：有前台窗口说明是安全桌面挡住了（锁屏/UAC），否则就是无头。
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
