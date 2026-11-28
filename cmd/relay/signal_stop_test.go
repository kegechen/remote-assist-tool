package main

import (
	"bytes"
	"context"
	"log"
	"strings"
	"sync"
	"testing"
	"time"
)

// 「再按一次 Ctrl+C 立即终止进程」本身是 os/signal 的标准库语义（stop 注销信号转发即
// 恢复默认处置，默认处置是终止进程）。Windows 无法对子进程定向发送 Ctrl+C 事件（只能发给
// 共享同一终端的整组进程，会波及测试进程自身），所以这里只验证装配逻辑。

// TestAllowForceExitAfterFirstStop 关停会变慢（扩展接口已打开）时：首个停止信号送达（ctx
// 取消）之前不恢复默认处置、不打印提示；送达之后打印提示并立即恢复。
func TestAllowForceExitAfterFirstStop(t *testing.T) {
	logs := captureLog(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan struct{}, 1)
	allowForceExitAfterFirstStop(ctx, func() { stopped <- struct{}{} }, func() bool { return true })

	select {
	case <-stopped:
		t.Fatal("首个停止信号之前不应恢复默认处置")
	case <-time.After(50 * time.Millisecond):
	}
	if strings.Contains(logs.String(), forceExitHint) {
		t.Fatal("首个停止信号之前不应打印提示")
	}

	cancel()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("停止信号（ctx 取消）后应立即恢复默认处置")
	}
	if !strings.Contains(logs.String(), forceExitHint) {
		t.Fatalf("恢复默认处置时应打印提示 %q，日志：%q", forceExitHint, logs.String())
	}
}

// TestNoForceExitWhenShutdownIsFast 关停不会变慢（扩展接口没打开）时：首个停止信号之后也
// 不恢复默认处置、不打印提示——与以前相同，后续信号被忽略，关停与退出前的名单保存照常走完。
func TestNoForceExitWhenShutdownIsFast(t *testing.T) {
	logs := captureLog(t)
	ctx, cancel := context.WithCancel(context.Background())
	checked := make(chan struct{})
	stopped := make(chan struct{}, 1)
	allowForceExitAfterFirstStop(ctx, func() { stopped <- struct{}{} }, func() bool {
		close(checked)
		return false
	})

	cancel()
	select {
	case <-checked:
	case <-time.After(2 * time.Second):
		t.Fatal("停止信号（ctx 取消）后应检查关停是否会变慢")
	}
	select {
	case <-stopped:
		t.Fatal("关停不会变慢时不应恢复默认处置")
	case <-time.After(200 * time.Millisecond):
	}
	if strings.Contains(logs.String(), forceExitHint) {
		t.Fatal("关停不会变慢时不应打印提示")
	}
}

// lockedBuffer 是可并发写、读的日志缓冲。
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// captureLog 让标准 log 在本用例期间写进缓冲区，结束时恢复。
func captureLog(t *testing.T) *lockedBuffer {
	t.Helper()
	buf := &lockedBuffer{}
	prev := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return buf
}
