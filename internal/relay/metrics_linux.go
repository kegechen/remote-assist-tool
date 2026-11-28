//go:build linux

package relay

// Linux 的进程常驻内存：读 /proc/self/statm 第二列（常驻页数）× 页大小。
// 只读本进程的一个小文件，开销在微秒级；读不到就返回 ok=false，不做缓存与重试。

import (
	"os"
	"strconv"
	"strings"
)

// procRSS 返回本进程的常驻内存字节数。
func procRSS() (uint64, bool) {
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0, false
	}
	fields := strings.Fields(string(data))
	if len(fields) < 2 {
		return 0, false
	}
	pages, err := strconv.ParseUint(fields[1], 10, 64)
	if err != nil {
		return 0, false
	}
	return pages * uint64(os.Getpagesize()), true
}
