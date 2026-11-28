//go:build windows

package relay

// Windows 的进程常驻内存：GetProcessMemoryInfo 的 WorkingSetSize。
// 走 psapi.dll：K32GetProcessMemoryInfo 在 kernel32 上的导出是 Vista 之后才有的，
// psapi 的同名导出在所有支持的版本上都可用。只读本进程的计数器，不枚举进程表。

import (
	"syscall"
	"unsafe"
)

var (
	modpsapi                    = syscall.NewLazyDLL("psapi.dll")
	procGetProcessMemoryInfo    = modpsapi.NewProc("GetProcessMemoryInfo")
	procGetCurrentProcessForRSS = syscall.NewLazyDLL("kernel32.dll").NewProc("GetCurrentProcess")
)

// processMemoryCounters 对应 PROCESS_MEMORY_COUNTERS（cb 之后 9 个字段，全部是 DWORD / SIZE_T）。
// 用进程内存里的结构体接收，字段宽度按目标架构由 uintptr 决定，32 / 64 位都对。
type processMemoryCounters struct {
	Cb                         uint32
	PageFaultCount             uint32
	PeakWorkingSetSize         uintptr
	WorkingSetSize             uintptr
	QuotaPeakPagedPoolUsage    uintptr
	QuotaPagedPoolUsage        uintptr
	QuotaPeakNonPagedPoolUsage uintptr
	QuotaNonPagedPoolUsage     uintptr
	PagefileUsage              uintptr
	PeakPagefileUsage          uintptr
}

// procRSS 返回本进程的常驻内存（工作集）字节数。
func procRSS() (uint64, bool) {
	h, _, _ := procGetCurrentProcessForRSS.Call()
	if h == 0 {
		return 0, false
	}
	var c processMemoryCounters
	c.Cb = uint32(unsafe.Sizeof(c))
	r1, _, _ := procGetProcessMemoryInfo.Call(
		h,
		uintptr(unsafe.Pointer(&c)),
		uintptr(unsafe.Sizeof(c)),
	)
	if r1 == 0 || c.WorkingSetSize == 0 {
		return 0, false
	}
	return uint64(c.WorkingSetSize), true
}
