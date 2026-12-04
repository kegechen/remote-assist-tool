//go:build !windows

package selfupdate

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// targetLock 跨进程互斥锁，护住「备份旧 exe → 放候选 → 回滚」整个过程：
// 服务 share 与同一用户手工 share 可以并存且可能指向同一个可执行文件，
// 两个进程同时替换会让备份互相覆盖、回滚时找不到源文件，最坏留下目标路径上没有 exe
// 的坏状态。锁文件是 target 同目录下的 <target>.selfupdate.lock。
type targetLock struct {
	file *os.File
}

// lockTarget 阻塞直到拿到排它锁（另一次替换进行中时排队等待）。拿不到返回错误。
func lockTarget(target string) (io.Closer, error) {
	path := filepath.Join(filepath.Dir(target), filepath.Base(target)+".selfupdate.lock")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o666)
	if err != nil {
		return nil, fmt.Errorf("打开替换锁失败(%s): %w", path, err)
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
