//go:build windows

package extapi

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// openKeyFile 只读打开密钥文件。
func openKeyFile(path string) (*os.File, error) {
	return os.Open(path)
}

// checkKeyFileHandle 对已打开的句柄检查：只要求普通文件。访问控制靠数据目录继承的受保护
// DACL；显式指定到别处时由管理员负责。
func checkKeyFileHandle(f *os.File) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	return nil
}

// renameNoReplace 用 MoveFileEx（不带 MOVEFILE_REPLACE_EXISTING）把 oldpath 改名为
// newpath：newpath 已存在时失败（ERROR_ALREADY_EXISTS / ERROR_FILE_EXISTS，满足
// errors.Is(err, fs.ErrExist)）。
func renameNoReplace(oldpath, newpath string) error {
	from, err := windows.UTF16PtrFromString(oldpath)
	if err != nil {
		return &os.LinkError{Op: "movefileex", Old: oldpath, New: newpath, Err: err}
	}
	to, err := windows.UTF16PtrFromString(newpath)
	if err != nil {
		return &os.LinkError{Op: "movefileex", Old: oldpath, New: newpath, Err: err}
	}
	if err := windows.MoveFileEx(from, to, windows.MOVEFILE_WRITE_THROUGH); err != nil {
		return &os.LinkError{Op: "movefileex", Old: oldpath, New: newpath, Err: err}
	}
	return nil
}

// linkUnsupported 判断改名失败是否因为文件系统不支持该操作。
func linkUnsupported(err error) bool {
	return errors.Is(err, windows.ERROR_NOT_SUPPORTED) || errors.Is(err, windows.ERROR_INVALID_FUNCTION)
}

// syncDir 在 Windows 上无操作：MoveFileEx 带 MOVEFILE_WRITE_THROUGH，改名返回前已落盘。
func syncDir(string) {}
