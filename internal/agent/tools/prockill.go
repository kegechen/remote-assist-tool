package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/remote-assist/tool/internal/agent"
)

// ProcessKillTool 结束远端进程。
//
// 本工具只负责把结束命令发出去（Windows taskkill / POSIX kill），能否杀掉取决于
// 权限与目标状态：拒绝访问、受保护进程、目标恰好退出等都可能失败。失败不返回 Go
// error，而是把 ok=false 与工具原话带回，由调用方决定怎么提示。
// 注意：杀掉 share 自己（结果里 process_list 的 self_pid）会立刻断开连接；网页界面
// 对这种目标会先弹确认。
type ProcessKillTool struct{}

type ProcessKillArgs struct {
	PID int `json:"pid"`
	// Force 默认 true：Windows 发 taskkill /F（强制），POSIX 发 SIGKILL。
	// false 发温和信号（taskkill 不带 /F 的关闭请求 / SIGTERM），对无窗口或已失去
	// 响应的进程大概率无效。
	Force *bool `json:"force,omitempty"`
}

type ProcessKillResult struct {
	OK      bool   `json:"ok"`
	Message string `json:"message,omitempty"`
}

func NewProcessKill() *ProcessKillTool  { return &ProcessKillTool{} }
func (t *ProcessKillTool) Name() string { return "process_kill" }

func (t *ProcessKillTool) Run(ctx context.Context, raw json.RawMessage, _ agent.StreamSink) (json.RawMessage, error) {
	var a ProcessKillArgs
	json.Unmarshal(raw, &a)
	if a.PID <= 0 {
		return json.Marshal(ProcessKillResult{OK: false, Message: "需要有效的正整数 pid"})
	}
	force := true
	if a.Force != nil {
		force = *a.Force
	}
	argv := killCmdFor(runtime.GOOS, a.PID, force)
	// 温和信号可能卡在无响应的窗口消息上，给个上限避免占死请求。
	kctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	// taskkill 是原生 Windows 程序，管道输出按活动代码页（中文 Windows CP936 等），与 exec
	// 同样要过 decodingWriter 转成 UTF-8，否则 Message 里的「拒绝访问」之类全是乱码。
	// stdout/stderr 各配独立的转码器（os/exec 两条复制 goroutine 会并发写，共用一个
	// bytes.Buffer 会数据竞争）；taskkill 输出就一两行，不需要截断。
	var outBuf, errBuf bytes.Buffer
	outDec := newDecodingWriter(&outBuf)
	errDec := newDecodingWriter(&errBuf)
	cmd := exec.CommandContext(kctx, argv[0], argv[1:]...)
	cmd.Stdout = outDec
	cmd.Stderr = errDec
	err := cmd.Run()
	_ = outDec.Flush()
	_ = errDec.Flush()
	msg := strings.TrimSpace(strings.Join([]string{strings.TrimSpace(outBuf.String()), strings.TrimSpace(errBuf.String())}, "\n"))
	switch {
	case kctx.Err() == context.DeadlineExceeded:
		return json.Marshal(ProcessKillResult{OK: false, Message: "结束命令超时（目标可能无响应）"})
	case err != nil:
		if msg == "" {
			msg = err.Error()
		}
		return json.Marshal(ProcessKillResult{OK: false, Message: msg})
	}
	return json.Marshal(ProcessKillResult{OK: true, Message: msg})
}

// killCmdFor 纯函数便于单测：按平台拼结束命令。pid 是数字，无注入风险。
func killCmdFor(goos string, pid int, force bool) []string {
	if goos == "windows" {
		cmd := []string{"taskkill", "/PID", strconv.Itoa(pid)}
		if force {
			cmd = append(cmd, "/F")
		}
		return cmd
	}
	sig := "-TERM"
	if force {
		sig = "-KILL"
	}
	return []string{"kill", sig, strconv.Itoa(pid)}
}
