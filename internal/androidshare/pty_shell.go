package androidshare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/remote-assist/tool/internal/adblocal"
	"github.com/remote-assist/tool/internal/agent"
	"github.com/remote-assist/tool/internal/agent/tools"
)

const maxPipeShellSessions = 16

// pipeShellSession 在 Android OEM ROM 禁止 untrusted_app 打开 /dev/pts（原生 PTY 失败）时，
// 提供基于独立进程组管道的交互式 /system/bin/sh 会话，带行缓冲回显、退格、进程组 Ctrl+C 旁路与退出树清理。
type pipeShellSession struct {
	id     string
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	sink   agent.StreamSink

	mu      sync.Mutex
	closed  bool
	writeMu sync.Mutex
	lineBuf []byte
}

func isPureCtrlC(b []byte) bool {
	if len(b) == 0 || len(b) > 8 {
		return false
	}
	for _, c := range b {
		if c != 0x03 {
			return false
		}
	}
	return true
}

func (s *pipeShellSession) Write(b []byte) error {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return errors.New("pty_not_found: 终端会话已结束")
	}
	// 紧急 Ctrl+C 旁路 writeMu，防止子进程阻塞 stdin 时无法打断前台进程组。
	if isPureCtrlC(b) {
		interruptPipeShellProcessGroup(s.cmd)
		if s.sink != nil {
			_ = s.sink.Send("stdout", []byte("^C\r\n$ "))
		}
		return nil
	}

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.Lock()
	closed = s.closed
	s.mu.Unlock()
	if closed {
		return errors.New("pty_not_found: 终端会话已结束")
	}

	var echo []byte
	var toSend []byte
	for i := 0; i < len(b); i++ {
		c := b[i]
		switch {
		case c == '\r' || c == '\n':
			if c == '\r' && i+1 < len(b) && b[i+1] == '\n' {
				i++
			}
			echo = append(echo, '\r', '\n')
			toSend = append(toSend, s.lineBuf...)
			toSend = append(toSend, '\n')
			s.lineBuf = s.lineBuf[:0]
		case c == 0x7f || c == 0x08:
			if len(s.lineBuf) > 0 {
				_, size := utf8.DecodeLastRune(s.lineBuf)
				if size <= 0 {
					size = 1
				}
				s.lineBuf = s.lineBuf[:len(s.lineBuf)-size]
				echo = append(echo, '\b', ' ', '\b')
			}
		case c == 0x03:
			s.lineBuf = s.lineBuf[:0]
			echo = append(echo, '^', 'C', '\r', '\n', '$', ' ')
			interruptPipeShellProcessGroup(s.cmd)
		case c == 0x04:
			if len(s.lineBuf) == 0 {
				s.Close()
				return nil
			}
		case c >= 0x20 || c == '\t':
			s.lineBuf = append(s.lineBuf, c)
			echo = append(echo, c)
		}
	}

	if len(echo) > 0 && s.sink != nil {
		_ = s.sink.Send("stdout", echo)
	}
	if len(toSend) == 0 {
		return nil
	}
	_, err := s.stdin.Write(toSend)
	return err
}

func (s *pipeShellSession) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.mu.Unlock()
	if s.stdin != nil {
		_ = s.stdin.Close()
	}
	killPipeShellProcessGroup(s.cmd)
	if s.stdout != nil {
		_ = s.stdout.Close()
	}
}

type androidPTYHub struct {
	h           *Host
	innerMap    map[string]agent.Tool
	mu          sync.Mutex
	pipes       map[string]*pipeShellSession
	adbSessions map[string]*adblocal.PTYStream
}

func newAndroidPTYTools(h *Host) []agent.Tool {
	inner := make(map[string]agent.Tool, 4)
	for _, t := range tools.NewPTYTools(tools.PTYDisabled(true)) {
		inner[t.Name()] = t
	}
	hub := &androidPTYHub{
		h:           h,
		innerMap:    inner,
		pipes:       make(map[string]*pipeShellSession),
		adbSessions: make(map[string]*adblocal.PTYStream),
	}
	return []agent.Tool{
		&androidPTYOpenTool{hub: hub},
		&androidPTYWriteTool{hub: hub},
		&androidPTYResizeTool{hub: hub},
		&androidPTYCloseTool{hub: hub},
	}
}

func (hub *androidPTYHub) getPipe(id string) *pipeShellSession {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	return hub.pipes[id]
}

func (hub *androidPTYHub) getADB(id string) *adblocal.PTYStream {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	return hub.adbSessions[id]
}

func (hub *androidPTYHub) registerPipe(id string, s *pipeShellSession) error {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if _, exists := hub.pipes[id]; exists {
		return fmt.Errorf("bad args: session %q 已存在", id)
	}
	if _, exists := hub.adbSessions[id]; exists {
		return fmt.Errorf("bad args: session %q 已存在", id)
	}
	if len(hub.pipes)+len(hub.adbSessions) >= maxPipeShellSessions {
		return fmt.Errorf("server_busy: 终端会话数已达上限 (%d)", maxPipeShellSessions)
	}
	hub.pipes[id] = s
	return nil
}

func (hub *androidPTYHub) registerADB(id string, s *adblocal.PTYStream) error {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if _, exists := hub.pipes[id]; exists {
		return fmt.Errorf("bad args: session %q 已存在", id)
	}
	if _, exists := hub.adbSessions[id]; exists {
		return fmt.Errorf("bad args: session %q 已存在", id)
	}
	if len(hub.pipes)+len(hub.adbSessions) >= maxPipeShellSessions {
		return fmt.Errorf("server_busy: 终端会话数已达上限 (%d)", maxPipeShellSessions)
	}
	hub.adbSessions[id] = s
	return nil
}

func (hub *androidPTYHub) delPipeIf(id string, target *pipeShellSession) {
	hub.mu.Lock()
	if hub.pipes[id] == target {
		delete(hub.pipes, id)
	}
	hub.mu.Unlock()
}

func (hub *androidPTYHub) delADBIf(id string, target *adblocal.PTYStream) {
	hub.mu.Lock()
	if hub.adbSessions[id] == target {
		delete(hub.adbSessions, id)
	}
	hub.mu.Unlock()
}

func (hub *androidPTYHub) delPipe(id string) *pipeShellSession {
	hub.mu.Lock()
	s := hub.pipes[id]
	delete(hub.pipes, id)
	hub.mu.Unlock()
	return s
}

func (hub *androidPTYHub) delADB(id string) *adblocal.PTYStream {
	hub.mu.Lock()
	s := hub.adbSessions[id]
	delete(hub.adbSessions, id)
	hub.mu.Unlock()
	return s
}

func shouldFallbackToPipeShell(err error) bool {
	if err == nil {
		return false
	}
	if runtime.GOOS != "android" && runtime.GOOS != "linux" {
		return false
	}
	s := err.Error()
	// 参数错误、权限拒绝或会话满额不得绕过校验降级
	if strings.Contains(s, "bad args:") || strings.Contains(s, "exec_denied:") || strings.Contains(s, "server_busy:") {
		return false
	}
	return true
}

type androidPTYOpenTool struct{ hub *androidPTYHub }

func (t *androidPTYOpenTool) Name() string { return "pty_open" }

func (t *androidPTYOpenTool) Run(ctx context.Context, raw json.RawMessage, sink agent.StreamSink) (json.RawMessage, error) {
	id, callCtx, cancel := t.hub.h.trackCall("pty", ctx)
	defer func() {
		t.hub.h.untrackCall(id)
		cancel()
	}()
	p := t.hub.h.Policy()
	if !p.ExecEnabled || !p.AllowPTY {
		return nil, errors.New("exec_denied: 手机端未开启终端命令权限")
	}

	var args struct {
		Session string            `json:"session"`
		ID      string            `json:"id"`
		Cwd     string            `json:"cwd"`
		Shell   string            `json:"shell"`
		Cols    uint16            `json:"cols"`
		Rows    uint16            `json:"rows"`
		Env     map[string]string `json:"env"`
	}
	_ = json.Unmarshal(raw, &args)
	sessID := strings.TrimSpace(args.Session)
	if sessID == "" {
		sessID = strings.TrimSpace(args.ID)
	}
	if sessID == "" {
		sessID = fmt.Sprintf("android-%d", time.Now().UnixNano())
	}

	if adb := t.hub.h.adbClient(); adb != nil {
		return t.runADBPTY(callCtx, adb, sessID, args.Cols, args.Rows, sink)
	}

	rewritten := rewritePTYOpenArgs(raw, t.hub.h.defaultWorkingDir())
	if inner := t.hub.innerMap["pty_open"]; inner != nil {
		res, err := inner.Run(callCtx, rewritten, sink)
		if err == nil {
			return res, nil
		}
		if callCtx.Err() != nil || !shouldFallbackToPipeShell(err) {
			return nil, err
		}
	}

	return t.runPipeShell(callCtx, sessID, args.Cwd, args.Env, sink)
}

func (t *androidPTYOpenTool) runADBPTY(
	ctx context.Context,
	adb *adblocal.Client,
	sessID string,
	cols, rows uint16,
	sink agent.StreamSink,
) (json.RawMessage, error) {
	if cols == 0 {
		cols = 80
	}
	if rows == 0 {
		rows = 24
	}
	ps, err := adb.OpenPTY(ctx, "xterm-256color", cols, rows)
	if err != nil {
		return nil, fmt.Errorf("internal_error: 打开 ADB PTY 失败: %w", err)
	}
	if err := t.hub.registerADB(sessID, ps); err != nil {
		ps.Close()
		return nil, err
	}
	defer func() {
		t.hub.delADBIf(sessID, ps)
		ps.Close()
	}()

	t.hub.h.emitAudit("info", fmt.Sprintf("ADB(uid=2000) 真终端已打开 (%s · %dx%d)", sessID, cols, rows))

	stopWatch := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			ps.Close()
		case <-stopWatch:
		}
	}()

	for {
		chunk, rerr := ps.ReadOutput(ctx)
		if len(chunk) > 0 && sink != nil {
			if serr := sink.Send("stdout", chunk); serr != nil {
				ps.Close()
				break
			}
		}
		if rerr != nil {
			// ctx 取消或非正常退出时必须立即关闭流，防止 pumpOutput 阻塞导致 ps.Wait() 永久死锁
			if !errors.Is(rerr, io.EOF) {
				ps.Close()
			}
			break
		}
	}
	close(stopWatch)
	ps.Close()

	exitCode, _ := ps.Wait()
	reason := "exited"
	if ctx.Err() != nil {
		reason = "cancelled"
	}
	return json.Marshal(map[string]any{
		"session":   sessID,
		"exit_code": exitCode,
		"reason":    reason,
	})
}

func (t *androidPTYOpenTool) runPipeShell(
	ctx context.Context,
	sessID, reqCwd string,
	extraEnv map[string]string,
	sink agent.StreamSink,
) (json.RawMessage, error) {
	shPath := resolveAndroidShell()
	cwd := strings.TrimSpace(reqCwd)
	if cwd == "" || cwd == "/" {
		cwd = t.hub.h.defaultWorkingDir()
	} else if t.hub.h.cfg.FileRoot != "" {
		mapped := resolveAndroidLogicalPath(cwd, t.hub.h.cfg.FileRoot)
		if fi, err := os.Stat(mapped); err == nil && fi.IsDir() {
			cwd = mapped
		}
	}

	cmd := exec.CommandContext(ctx, shPath)
	configurePipeShellProcessGroup(cmd)
	if cwd != "" {
		cmd.Dir = cwd
	}
	env := append([]string{}, os.Environ()...)
	env = append(env, "TERM=dumb", "PS1=$ ")
	for k, v := range extraEnv {
		env = append(env, k+"="+v)
	}
	cmd.Env = env

	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("internal_error: pipe failed: %w", err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return nil, fmt.Errorf("internal_error: stdin pipe failed: %w", err)
	}
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		_ = stdin.Close()
		return nil, fmt.Errorf("internal_error: 启动 shell 失败: %w", err)
	}
	_ = pw.Close()

	ps := &pipeShellSession{id: sessID, cmd: cmd, stdin: stdin, stdout: pr, sink: sink}
	if err := t.hub.registerPipe(sessID, ps); err != nil {
		ps.Close()
		return nil, err
	}
	defer func() {
		t.hub.delPipeIf(sessID, ps)
		ps.Close()
	}()

	// 监听 ctx 取消时立刻向整个进程组发 SIGKILL，避免孙子进程占着 stdout 管道挂死 Wait。
	stopKill := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			ps.Close()
		case <-stopKill:
		}
	}()

	if sink != nil {
		banner := fmt.Sprintf("Android Shell 已就绪 (%s · %s)\r\n$ ", shPath, cwd)
		_ = sink.Send("stdout", []byte(banner))
	}

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		buf := make([]byte, 4096)
		for {
			n, rerr := pr.Read(buf)
			if n > 0 && sink != nil {
				chunk := normalizeLFtoCRLF(buf[:n])
				if serr := sink.Send("stdout", chunk); serr != nil {
					ps.Close()
					return
				}
			}
			if rerr != nil {
				return
			}
		}
	}()

	waitErr := cmd.Wait()
	close(stopKill)
	_ = pr.Close()
	<-readDone

	exitCode := 0
	if cmd.ProcessState != nil {
		exitCode = cmd.ProcessState.ExitCode()
	} else if waitErr != nil {
		exitCode = -1
	}
	reason := "exited"
	if ctx.Err() != nil {
		reason = "cancelled"
	}
	return json.Marshal(map[string]any{
		"session":   sessID,
		"exit_code": exitCode,
		"reason":    reason,
	})
}

type androidPTYWriteTool struct{ hub *androidPTYHub }

func (t *androidPTYWriteTool) Name() string { return "pty_write" }

func (t *androidPTYWriteTool) Run(ctx context.Context, raw json.RawMessage, sink agent.StreamSink) (json.RawMessage, error) {
	id, callCtx, cancel := t.hub.h.trackCall("pty", ctx)
	defer func() {
		t.hub.h.untrackCall(id)
		cancel()
	}()
	p := t.hub.h.Policy()
	if !p.ExecEnabled || !p.AllowPTY {
		return nil, errors.New("exec_denied: 手机端未开启终端命令权限")
	}
	var a struct {
		Session string `json:"session"`
		ID      string `json:"id"`
		Data    []byte `json:"data"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, fmt.Errorf("bad args: %w", err)
	}
	sid := strings.TrimSpace(a.Session)
	if sid == "" {
		sid = strings.TrimSpace(a.ID)
	}
	if aps := t.hub.getADB(sid); aps != nil {
		if err := aps.Write(callCtx, a.Data); err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"written": len(a.Data)})
	}
	if ps := t.hub.getPipe(sid); ps != nil {
		if err := ps.Write(a.Data); err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"written": len(a.Data)})
	}
	if inner := t.hub.innerMap["pty_write"]; inner != nil {
		return inner.Run(callCtx, raw, sink)
	}
	return nil, errors.New("pty_not_found: 终端会话不存在")
}

type androidPTYResizeTool struct{ hub *androidPTYHub }

func (t *androidPTYResizeTool) Name() string { return "pty_resize" }

func (t *androidPTYResizeTool) Run(ctx context.Context, raw json.RawMessage, sink agent.StreamSink) (json.RawMessage, error) {
	id, callCtx, cancel := t.hub.h.trackCall("pty", ctx)
	defer func() {
		t.hub.h.untrackCall(id)
		cancel()
	}()
	p := t.hub.h.Policy()
	if !p.ExecEnabled || !p.AllowPTY {
		return nil, errors.New("exec_denied: 手机端未开启终端命令权限")
	}
	var a struct {
		Session string `json:"session"`
		ID      string `json:"id"`
		Cols    uint16 `json:"cols"`
		Rows    uint16 `json:"rows"`
	}
	_ = json.Unmarshal(raw, &a)
	sid := strings.TrimSpace(a.Session)
	if sid == "" {
		sid = strings.TrimSpace(a.ID)
	}
	if aps := t.hub.getADB(sid); aps != nil {
		if err := aps.Resize(a.Cols, a.Rows); err != nil {
			return nil, err
		}
		return json.Marshal(map[string]any{"ok": true})
	}
	if t.hub.getPipe(sid) != nil {
		return json.Marshal(map[string]any{"ok": true})
	}
	if inner := t.hub.innerMap["pty_resize"]; inner != nil {
		return inner.Run(callCtx, raw, sink)
	}
	return json.Marshal(map[string]any{"ok": true})
}

type androidPTYCloseTool struct{ hub *androidPTYHub }

func (t *androidPTYCloseTool) Name() string { return "pty_close" }

func (t *androidPTYCloseTool) Run(ctx context.Context, raw json.RawMessage, sink agent.StreamSink) (json.RawMessage, error) {
	id, callCtx, cancel := t.hub.h.trackCall("pty", ctx)
	defer func() {
		t.hub.h.untrackCall(id)
		cancel()
	}()
	var a struct {
		Session string `json:"session"`
		ID      string `json:"id"`
	}
	_ = json.Unmarshal(raw, &a)
	sid := strings.TrimSpace(a.Session)
	if sid == "" {
		sid = strings.TrimSpace(a.ID)
	}
	if aps := t.hub.delADB(sid); aps != nil {
		aps.Close()
		return json.Marshal(map[string]any{"closed": true})
	}
	if ps := t.hub.delPipe(sid); ps != nil {
		ps.Close()
		return json.Marshal(map[string]any{"closed": true})
	}
	if inner := t.hub.innerMap["pty_close"]; inner != nil {
		return inner.Run(callCtx, raw, sink)
	}
	return json.Marshal(map[string]any{"closed": true})
}

func resolveAndroidShell() string {
	for _, cand := range []string{"/system/bin/sh", "/bin/sh", "sh"} {
		if p, err := exec.LookPath(cand); err == nil {
			return p
		}
	}
	return "/system/bin/sh"
}

func rewritePTYOpenArgs(raw json.RawMessage, defaultCwd string) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return raw
	}
	changed := false
	if cwd, _ := m["cwd"].(string); (strings.TrimSpace(cwd) == "" || cwd == "/") && defaultCwd != "" {
		m["cwd"] = defaultCwd
		changed = true
	}
	if sh, _ := m["shell"].(string); strings.TrimSpace(sh) == "" && runtime.GOOS == "android" {
		m["shell"] = resolveAndroidShell()
		changed = true
	}
	if !changed {
		return raw
	}
	b, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return b
}

func normalizeLFtoCRLF(in []byte) []byte {
	out := make([]byte, 0, len(in)+16)
	for i := 0; i < len(in); i++ {
		if in[i] == '\n' && (i == 0 || in[i-1] != '\r') {
			out = append(out, '\r', '\n')
		} else {
			out = append(out, in[i])
		}
	}
	return out
}
