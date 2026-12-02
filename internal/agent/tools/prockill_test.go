package tools

import (
	"context"
	"encoding/json"
	"os/exec"
	"runtime"
	"testing"
	"time"
)

func TestKillCmdFor(t *testing.T) {
	cases := []struct {
		goos  string
		pid   int
		force bool
		want  []string
	}{
		{"windows", 123, true, []string{"taskkill", "/PID", "123", "/F"}},
		{"windows", 123, false, []string{"taskkill", "/PID", "123"}},
		{"linux", 456, true, []string{"kill", "-KILL", "456"}},
		{"linux", 456, false, []string{"kill", "-TERM", "456"}},
		{"darwin", 789, true, []string{"kill", "-KILL", "789"}},
	}
	for _, tc := range cases {
		got := killCmdFor(tc.goos, tc.pid, tc.force)
		if len(got) != len(tc.want) {
			t.Fatalf("killCmdFor(%s,%d,%v) = %v, want %v", tc.goos, tc.pid, tc.force, got, tc.want)
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Fatalf("killCmdFor(%s,%d,%v) = %v, want %v", tc.goos, tc.pid, tc.force, got, tc.want)
			}
		}
	}
}

func TestProcessKillInvalidPid(t *testing.T) {
	tool := NewProcessKill()
	for _, pid := range []int{0, -1} {
		args, _ := json.Marshal(map[string]any{"pid": pid})
		out, err := tool.Run(context.Background(), args, nil)
		if err != nil {
			t.Fatalf("pid=%d run: %v", pid, err)
		}
		var r ProcessKillResult
		json.Unmarshal(out, &r)
		if r.OK {
			t.Fatalf("pid=%d 应失败", pid)
		}
		if r.Message == "" {
			t.Fatal("失败要有说明")
		}
	}
}

// TestProcessKillMissingProcess 对着几乎不可能存在的 PID 发结束命令：工具应把
// taskkill/kill 的失败原话带回（ok=false），而不是报 Go error。
// Windows 上 taskkill 偶发被安全软件拖到超时（工具内 15s 上限），超时就跳过。
func TestProcessKillMissingProcess(t *testing.T) {
	tool := NewProcessKill()
	args, _ := json.Marshal(map[string]any{"pid": 2147483000})
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	out, err := tool.Run(ctx, args, nil)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	var r ProcessKillResult
	json.Unmarshal(out, &r)
	if r.OK {
		t.Fatal("对不存在的进程应 ok=false")
	}
	if r.Message == "" {
		t.Fatal("应带回工具输出/错误说明")
	}
}

// TestProcessKillRealChild 起一个真 sleep 子进程再通过工具杀掉，验证 POSIX 真实
// 链路（命令拼装 + CombinedOutput + 退出码判断）。Windows 链路由
// TestProcessKillMissingProcess（真实 taskkill 失败路径）+ 手工验收覆盖。
func TestProcessKillRealChild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 侧链路由 TestProcessKillMissingProcess 覆盖")
	}
	sleep := exec.Command("sleep", "30")
	if err := sleep.Start(); err != nil {
		t.Skipf("起 sleep 失败: %v", err)
	}
	defer func() {
		if sleep.Process != nil {
			_ = sleep.Process.Kill()
			_, _ = sleep.Process.Wait()
		}
	}()
	tool := NewProcessKill()
	args, _ := json.Marshal(map[string]any{"pid": sleep.Process.Pid})
	out, err := tool.Run(context.Background(), args, nil)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	var r ProcessKillResult
	json.Unmarshal(out, &r)
	if !r.OK {
		t.Fatalf("杀 sleep 子进程应成功: %+v", r)
	}
}
