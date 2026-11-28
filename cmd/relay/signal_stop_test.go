package main

import (
	"context"
	"testing"
	"time"
)

// TestRestoreDefaultSignalAfterFirstStop 首个停止信号送达（ctx 取消）之前不得恢复
// 默认处置；送达之后立即恢复。「第二次 Ctrl+C 立即终止进程」本身是 os/signal 的标准
// 库语义（stop 注销信号转发即恢复默认处置，默认处置是终止进程）：Windows 无法对子
// 进程定向发送 Ctrl+C 事件（只能发给共享同一终端的整组进程，会波及测试进程自身），
// 所以这里只验证装配逻辑。
func TestRestoreDefaultSignalAfterFirstStop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan struct{}, 1)
	stop := func() { stopped <- struct{}{} }

	restoreDefaultSignalAfterFirstStop(ctx, stop)

	select {
	case <-stopped:
		t.Fatal("首个停止信号之前不应恢复默认处置")
	default:
	}

	cancel()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("停止信号（ctx 取消）后应立即恢复默认处置")
	}
}
