//go:build windows

package extapi

import (
	"os"

	"golang.org/x/sys/windows"
)

// unsupportedLinkErr 模拟文件系统不支持「不覆盖改名」。
func unsupportedLinkErr(oldpath, newpath string) error {
	return &os.LinkError{Op: "movefileex", Old: oldpath, New: newpath, Err: windows.ERROR_NOT_SUPPORTED}
}
