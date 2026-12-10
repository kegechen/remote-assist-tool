//go:build !windows && !linux && !darwin

package tools

// platformDesktopOps 既非 Windows 也非 Linux 的平台暂无实现。
func platformDesktopOps() *DesktopOps { return nil }

// platformReleaseIdle 无缓存资源可释放。
func platformReleaseIdle() {}

// desktopCaptureClass 该平台不支持桌面抓屏，上报 0（未知）。
func desktopCaptureClass() uint8 { return 0 }

// platformClearInputState 该平台没有进程级的输入状态。
func platformClearInputState() {}
