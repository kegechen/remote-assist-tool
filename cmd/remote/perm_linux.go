//go:build linux

package main

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// permissionForUID 判断以 (uid, gid) 身份访问 path 时是否具备 want 位（unix.R_OK /
// unix.W_OK / unix.X_OK）。辅助组（supplementary groups）不参与判断：服务以 systemd
// unit 运行，默认不带调用者的附加组，只按主组算更接近真实情况。
//
// root（uid==0）按 UNIX 语义一律放行，但这里的调用方只用于「普通用户的服务」，
// 所以 root 会得到 true——那是正确结果，不是漏洞。
func permissionForUID(path string, uid, gid int, want uint32) error {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return fmt.Errorf("stat %s: %w", path, err)
	}
	if uid == 0 {
		return nil
	}
	var bits uint32
	switch {
	case st.Uid == uint32(uid):
		bits = (st.Mode >> 6) & 0o7
	case st.Gid == uint32(gid):
		bits = (st.Mode >> 3) & 0o7
	default:
		bits = st.Mode & 0o7
	}
	if bits&want != 0 {
		return nil
	}
	return fmt.Errorf("%s 的权限是 %04o，对应的权限位不含 %s", path, st.Mode&0o777, permName(want))
}

// dirHasStickyBit 报告目录是否带粘滞位（0o1000，/tmp、/var/tmp 这类共享目录常见）。
// 带粘滞位时「目录可写」不足以判断能否替换文件，见 serviceUserCanReplaceExe。
func dirHasStickyBit(path string) bool {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return false
	}
	return st.Mode&unix.S_ISVTX != 0 && st.Mode&unix.S_IFMT == unix.S_IFDIR
}

// fileOwnerUID 返回 path 这个**目录项**的属主 uid；取不到时 ok=false（宁可判为可替换，
// 不误降级）。用 Lstat 而非 Stat：粘滞位目录下能否改名取决于链接/文件本身（目录项）的
// 属主，而不是它指向的目标。
func fileOwnerUID(path string) (uint32, bool) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return 0, false
	}
	return st.Uid, true
}

// permName 把 want 位翻成便于阅读的「写/读/执行」。
func permName(want uint32) string {
	switch want {
	case unix.W_OK:
		return "写"
	case unix.R_OK:
		return "读"
	case unix.X_OK:
		return "执行"
	}
	return fmt.Sprintf("%o", want)
}
