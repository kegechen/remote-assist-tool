//go:build linux

package main

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// permissionForUID 判断以 (uid, gids) 身份访问 path 时是否具备 want 里的**全部**权限位
// （unix.R_OK / unix.W_OK / unix.X_OK，可组合）。gids 是主组加附加组：systemd 设置
// User= 时默认会 initgroups() 初始化附加组，只看主组会把「靠附加组拿到的权限」误判成没有。
//
// POSIX ACL 不在判断范围内：mode 位之外额外授予的权限判不出来，会被当成「没有」
// 并保守地关闭自升级（安装输出里有原因），不会留下一个永远不会成功的开关。
//
// root（uid==0）按 UNIX 语义一律放行，但这里的调用方只用于「普通用户的服务」，
// 所以 root 会得到 true——那是正确结果，不是漏洞。
func permissionForUID(path string, uid int, gids []int, want uint32) error {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return fmt.Errorf("stat %s: %w", path, err)
	}
	if uid == 0 {
		return nil
	}
	if bits := accessBitsFor(st.Mode, st.Uid, st.Gid, uid, gids); bits&want == want {
		return nil
	}
	return fmt.Errorf("%s 的权限是 %04o，以该用户身份没有%s权限", path, st.Mode&0o777, permName(want))
}

// accessBitsFor 返回以 (uid, gids) 身份访问 mode/uid/gid 描述的文件时命中的三位权限。
// 属主优先、其次附加组（含主组）、最后 other，与内核 access(2) 的判定顺序一致。
func accessBitsFor(mode, fileUID, fileGID uint32, uid int, gids []int) uint32 {
	if fileUID == uint32(uid) {
		return (mode >> 6) & 0o7
	}
	for _, g := range gids {
		if fileGID == uint32(g) {
			return (mode >> 3) & 0o7
		}
	}
	return mode & 0o7
}

// dirHasStickyBit 报告目录是否带粘滞位（unix.S_ISVTX，/tmp、/var/tmp 这类共享目录常见）。
// 带粘滞位时「目录可写」不足以判断能否替换文件，见 serviceUserCanReplaceExe。
func dirHasStickyBit(path string) bool {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return false
	}
	return st.Mode&unix.S_ISVTX != 0 && st.Mode&unix.S_IFMT == unix.S_IFDIR
}

// dirOwnedBy 报告目录是否归属该用户（粘滞位下目录属主同样可以改名/删除里面的文件）。
func dirOwnedBy(dir string, uid int, gids []int) bool {
	var st unix.Stat_t
	if err := unix.Stat(dir, &st); err != nil {
		return false
	}
	if st.Uid == uint32(uid) {
		return true
	}
	for _, g := range gids {
		if st.Gid == uint32(g) {
			return true
		}
	}
	return false
}

// entryOwnerUID 返回 path 这个**目录项**的属主 uid；取不到时 ok=false（宁可判为可替换，
// 不误降级）。用 Lstat 而非 Stat：粘滞位限制的是「被改名/删除的那个目录项」的属主，
// 不是它指向的目标。
func entryOwnerUID(path string) (uint32, bool) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return 0, false
	}
	return st.Uid, true
}

// permName 把权限位翻成便于阅读的说明。
func permName(want uint32) string {
	switch want {
	case 0o2:
		return "写"
	case 0o1:
		return "执行（搜索）"
	case 0o2 | 0o1:
		return "写和执行（搜索）"
	case unix.R_OK:
		return "读"
	}
	return fmt.Sprintf("%o", want)
}
