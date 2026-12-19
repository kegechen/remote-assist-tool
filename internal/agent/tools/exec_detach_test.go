package tools

import (
	"context"
	"encoding/json"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/agent"
)

// detachArgs 构造一个后台跑约 1.5 秒、先打印一行标记的命令（跨平台）。
func detachArgs(t *testing.T) []string {
	t.Helper()
	if runtime.GOOS == "windows" {
		// 先回声再 ping 两次本机（约 1~2 秒），给测试留出「还在跑」的观察窗口。
		return []string{"cmd", "/c", "echo remote-assist-detach-ok & ping -n 3 127.0.0.1 >nul"}
	}
	return []string{"/bin/sh", "-c", "echo remote-assist-detach-ok; sleep 1"}
}

func TestExecDetachReturnsImmediately(t *testing.T) {
	tool := NewExec(nil)
	args, _ := json.Marshal(map[string]any{
		"argv":       detachArgs(t),
		"detach":     true,
		"timeout_ms": 1, // detach 必须忽略超时：否则 1ms 就报 deadline_exceeded
	})
	start := time.Now()
	out, err := tool.Run(context.Background(), args, nil)
	if err != nil {
		t.Fatalf("detach run: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("detach 应立即返回，实际耗时 %v", elapsed)
	}
	var r ExecResult
	if err := json.Unmarshal(out, &r); err != nil {
		t.Fatal(err)
	}
	if !r.Detached || r.PID <= 0 || r.LogPath == "" {
		t.Fatalf("结果字段不符: %+v", r)
	}
	defer os.Remove(r.LogPath)
	// 日志文件当场就存在（命令输出稍后写入）。
	if _, err := os.Stat(r.LogPath); err != nil {
		t.Fatalf("日志文件不存在: %v", err)
	}
	// 轮询日志，等后台进程把标记写进来（证明子进程真的跑起来并继承了日志句柄）。
	deadline := time.Now().Add(6 * time.Second)
	for {
		b, _ := os.ReadFile(r.LogPath)
		if strings.Contains(string(b), "remote-assist-detach-ok") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("后台进程未把输出写进日志: %q", string(b))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestExecDetachLogInsideSandboxRoot(t *testing.T) {
	// 配了 --root 时 read_file/tail_log 会被限制在 root 内，日志必须也落在 root 里才能读。
	// 不用 t.TempDir()：Windows 上后台进程还摸着日志文件时 TempDir 的 RemoveAll 会报占用。
	root, err := os.MkdirTemp("", "remote-assist-detach-root-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	sb := agent.NewSandbox(agent.SandboxConfig{Root: root})
	tool := NewExec(sb)
	args, _ := json.Marshal(map[string]any{"argv": detachArgs(t), "detach": true})
	out, err := tool.Run(context.Background(), args, nil)
	if err != nil {
		t.Fatalf("detach run: %v", err)
	}
	var r ExecResult
	json.Unmarshal(out, &r)
	if _, err := sb.ResolvePath(r.LogPath); err != nil {
		t.Fatalf("detach 日志应在 root 内可读，log=%s err=%v", r.LogPath, err)
	}
}

func TestExecDetachStartFailureCleanup(t *testing.T) {
	tool := NewExec(nil)
	args, _ := json.Marshal(map[string]any{
		"argv":   []string{"definitely-not-a-real-executable-remote-assist"},
		"detach": true,
	})
	if _, err := tool.Run(context.Background(), args, nil); err == nil {
		t.Fatal("启动失败应返回错误")
	}
}

func TestExecDetachStillHonorsSandbox(t *testing.T) {
	sb := agent.NewSandbox(agent.SandboxConfig{DenyExec: []string{"frobnicate"}})
	tool := NewExec(sb)
	args, _ := json.Marshal(map[string]any{
		"argv":   []string{"frobnicate", "-x"},
		"detach": true,
	})
	if _, err := tool.Run(context.Background(), args, nil); err == nil || !strings.Contains(err.Error(), "exec_denied") {
		t.Fatalf("detach 也必须走 exec 护栏，得到 %v", err)
	}
}
