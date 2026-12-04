//go:build !windows

package selfupdate

import "os"

// execMode 是候选二进制在 Unix 上的权限：必须可执行，否则切换后无法启动。
func execMode() os.FileMode { return 0o755 }
