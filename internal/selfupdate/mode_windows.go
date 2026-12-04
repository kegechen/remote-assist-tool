//go:build windows

package selfupdate

import "os"

// execMode 在 Windows 上不表示可执行位，0600 足够（可执行由扩展名与 ACL 决定）。
func execMode() os.FileMode { return 0o600 }
