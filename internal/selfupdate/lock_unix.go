//go:build !windows

package selfupdate

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// targetLock 跨进程互斥锁，护住「备份旧 exe → 放候选 → 回滚」及「启动清理旧备份」临界区。
// 锁文件放在按当前 EUID 隔离的 0700 私有运行时目录中（优先 XDG_RUNTIME_DIR，否则系统临时
// 目录下的用户私有子目录），既不在可执行文件旁边残留 .selfupdate.lock，又彻底规避 sticky /tmp
// 下多用户 EACCES（fs.protected_regular）与同机预占位/符号链接劫持风险。
type targetLock struct {
	file *os.File
}

func ensurePrivateLockDir() (string, error) {
	uid := os.Geteuid()
	var base string
	if rt := os.Getenv("XDG_RUNTIME_DIR"); rt != "" {
		base = filepath.Join(rt, "remote-assist-lock")
	} else {
		base = filepath.Join(os.TempDir(), fmt.Sprintf("remote-assist-lock-%d", uid))
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", err
	}
	fi, err := os.Lstat(base)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("锁目录路径非法（非真实目录）: %s", base)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != uid {
		return "", fmt.Errorf("锁目录属主不符: %s", base)
	}
	_ = os.Chmod(base, 0o700)
	return base, nil
}

func targetLockPath(target string) (string, error) {
	dir, err := ensurePrivateLockDir()
	if err != nil {
		return "", err
	}
	norm := target
	if abs, err := filepath.Abs(target); err == nil {
		norm = abs
	}
	norm = filepath.Clean(norm)
	sum := sha256.Sum256([]byte(norm))
	return filepath.Join(dir, "selfupdate-"+hex.EncodeToString(sum[:12])+".lock"), nil
}

// lockTarget 阻塞直到拿到排它锁（另一次替换进行中时排队等待）。拿不到返回错误。
func lockTarget(target string) (io.Closer, error) {
	path, err := targetLockPath(target)
	if err != nil {
		return nil, fmt.Errorf("准备替换锁目录失败: %w", err)
	}
	fd, err := unix.Open(path, unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("打开替换锁失败(%s): %w", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	fi, serr := f.Stat()
	if serr != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("替换锁非普通文件(%s)", path)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		f.Close()
		return nil, fmt.Errorf("锁定 %s 失败: %w", path, err)
	}
	return &targetLock{file: f}, nil
}

func (l *targetLock) Close() error {
	return l.file.Close() // 关闭即释放 flock
}
