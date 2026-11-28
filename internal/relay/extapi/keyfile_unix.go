//go:build !windows

package extapi

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// openKeyFile 只读打开密钥文件。带 O_NONBLOCK：路径被换成命名管道时 open 不会阻塞
// （随后的句柄检查按「不是普通文件」拒绝）；对普通文件没有影响。
func openKeyFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
}

// checkKeyFileHandle 对已打开的句柄做 fstat（File.Stat 在 Unix 上就是 fstat，不再按路径
// 查找，没有 TOCTOU 窗口）：要求普通文件、属主为 relay 自身用户（有效 UID）、
// mode & 0o037 == 0（属组最多只读，其他人没有任何权限）。
func checkKeyFileHandle(f *os.File) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("cannot determine file owner")
	}
	if euid := os.Geteuid(); int(st.Uid) != euid {
		return fmt.Errorf("owned by uid %d, want uid %d", st.Uid, euid)
	}
	if perm := fi.Mode().Perm(); perm&0o037 != 0 {
		return fmt.Errorf("mode %#o grants group write or access to others (want mode & 0o037 == 0)", perm)
	}
	return nil
}

// renameNoReplace 把 oldpath 改名为 newpath，newpath 已存在时失败（EEXIST，满足
// errors.Is(err, fs.ErrExist)）：link 到位后删掉临时名。删临时名失败不影响结果（目标已
// 到位），调用方的清理会再删一次。
func renameNoReplace(oldpath, newpath string) error {
	if err := os.Link(oldpath, newpath); err != nil {
		return err
	}
	_ = os.Remove(oldpath)
	return nil
}

// linkUnsupported 判断 link 失败是否因为文件系统不支持硬链接（如 FAT 返回 EPERM）。
func linkUnsupported(err error) bool {
	return errors.Is(err, unix.EPERM) || errors.Is(err, unix.ENOTSUP) ||
		errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOSYS)
}

// syncDir fsync 目录，让新建的目录项落盘（尽力而为，失败不影响结果）。
func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}
