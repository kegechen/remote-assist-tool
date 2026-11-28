//go:build !windows

package extapi

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/remote-assist/tool/pkg/relayext"
)

// unsupportedLinkErr 模拟文件系统不支持硬链接（如 FAT 返回 EPERM）。
func unsupportedLinkErr(oldpath, newpath string) error {
	return &os.LinkError{Op: "link", Old: oldpath, New: newpath, Err: unix.EPERM}
}

// TestKeyStorePermissionCheck Unix 上 mode & 0o037 必须为 0：允许属组只读，属组写或
// 其他人任何权限都按无效处理。
func TestKeyStorePermissionCheck(t *testing.T) {
	cases := []struct {
		mode os.FileMode
		ok   bool
	}{
		{0o600, true},
		{0o400, true},
		{0o640, true},
		{0o660, false},
		{0o644, false},
		{0o604, false},
		{0o610, false},
	}
	for _, c := range cases {
		t.Run(c.mode.String(), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "ext-api.key")
			writeKeyFile(t, path, relayext.EncodeKeyFile(mustKey(t)))
			if err := os.Chmod(path, c.mode); err != nil {
				t.Fatal(err)
			}
			ks, _ := newTestKeyStore(path)
			if _, ok := ks.snapshot(); ok != c.ok {
				t.Fatalf("mode %#o: 可用 = %v，应为 %v", c.mode, ok, c.ok)
			}
		})
	}
}

// TestKeyStorePermissionRecheckedOnReload 每次重读都复查权限：换成新密钥但权限放宽了，
// 按无效处理（继续用旧密钥）；权限改回后热换生效。
func TestKeyStorePermissionRecheckedOnReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ext-api.key")
	k1, k2 := mustKey(t), mustKey(t)
	writeKeyFile(t, path, relayext.EncodeKeyFile(k1))
	ks, fc := newTestKeyStore(path)
	if got, _ := ks.snapshot(); got != k1 {
		t.Fatal("应先读到 k1")
	}
	writeKeyFile(t, path, relayext.EncodeKeyFile(k2))
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	fc.Advance(DefaultKeyReload + time.Millisecond)
	if got, ok := ks.snapshot(); !ok || got != k1 {
		t.Fatal("权限不合格时应继续用 k1")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	fc.Advance(DefaultKeyReload + time.Millisecond)
	if got, ok := ks.snapshot(); !ok || got != k2 {
		t.Fatal("权限改回后应换成 k2")
	}
}

// TestKeyStoreRejectsFIFO 路径被换成命名管道时不阻塞、按无效处理。
func TestKeyStoreRejectsFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ext-api.key")
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	ks, _ := newTestKeyStore(path)
	done := make(chan bool, 1)
	go func() {
		_, ok := ks.snapshot()
		done <- ok
	}()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("命名管道不能当作密钥文件")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("读命名管道不应阻塞")
	}
}
