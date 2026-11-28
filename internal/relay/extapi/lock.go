package extapi

// fileLock 是进程级独占锁，防止两个实例同时读写同一个事件目录（元数据、段文件）。
// 实现按平台分文件（与 internal/relay/blocklist 同款，复制而非引用，避免改它）。

// procLockPath 事件目录里进程锁文件的路径。
func procLockPath(dir string) string {
	return dir + "/.lock"
}
