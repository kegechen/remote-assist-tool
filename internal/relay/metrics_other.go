//go:build !linux && !windows

package relay

// 其它平台（macOS 等）不提供进程常驻内存：ProcessStatus 里 rss 字段省略。
// 故意留空实现而不是用各平台各一套 sysctl / procstat：扩展接口只需要一个量级参考，
// 拿不到就不报，比引入平台专用的内存查询更稳。

// procRSS 在本平台不可用。
func procRSS() (uint64, bool) { return 0, false }
