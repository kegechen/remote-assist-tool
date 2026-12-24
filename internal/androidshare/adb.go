package androidshare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/remote-assist/tool/internal/adblocal"
	"github.com/remote-assist/tool/internal/agent"
	"github.com/remote-assist/tool/internal/agent/tools"
)

const (
	adbDefaultExecTimeout = 5 * time.Minute
	adbDefaultMaxOutput   = 32 * 1024
	adbMaxOutputCeiling   = 8 << 20
	adbProcListTimeout    = 8 * time.Second
	adbProcKillTimeout    = 10 * time.Second
	adbInputTimeout       = 10 * time.Second
)

// ADBStatus 描述本机无线调试自连 ADB 的实时状态，用于回传给 Android UI 与状态快照。
type ADBStatus struct {
	State     string `json:"state"` // disconnected | pairing | connecting | connected
	Connected bool   `json:"connected"`
	Paired    bool   `json:"paired"`
	Host      string `json:"host,omitempty"`
	Port      int    `json:"port,omitempty"`
	Banner    string `json:"banner,omitempty"`
	ShellV2   bool   `json:"shell_v2,omitempty"`
	Message   string `json:"message,omitempty"`
}

// ADBManager 管理持久化 RSA 密钥、无线调试配对以及到本机 adbd 的长连接。
// 独立于 Host 生命周期存在，用户可在开启共享前预先配对并连接无线调试。
type ADBManager struct {
	mu       sync.Mutex
	opMu     sync.Mutex // 串行化 Pair / Connect / Disconnect，避免并发握手竞态
	dataDir  string
	key      *adblocal.Key
	client   *adblocal.Client
	status   ADBStatus
	onChange func(ADBStatus)
}

// NewADBManager 创建 ADB 管理器。
func NewADBManager(dataDir string, onChange func(ADBStatus)) *ADBManager {
	m := &ADBManager{
		dataDir: strings.TrimSpace(dataDir),
		status: ADBStatus{
			State: "disconnected",
		},
		onChange: onChange,
	}
	m.refreshPairedLocked()
	return m
}

// Configure 更新数据目录（用于保存持久化 adbkey）和状态变更回调。
func (m *ADBManager) Configure(dataDir string, onChange func(ADBStatus)) {
	m.mu.Lock()
	if strings.TrimSpace(dataDir) != "" && m.dataDir != strings.TrimSpace(dataDir) {
		m.dataDir = strings.TrimSpace(dataDir)
		m.key = nil
	}
	if onChange != nil {
		m.onChange = onChange
	}
	m.refreshPairedLocked()
	m.mu.Unlock()
}

func (m *ADBManager) keyPathLocked() string {
	if m.dataDir == "" {
		return ""
	}
	return filepath.Join(m.dataDir, "adbkey")
}

func (m *ADBManager) pairedMarkerPathLocked() string {
	if m.dataDir == "" {
		return ""
	}
	return filepath.Join(m.dataDir, "adb_paired")
}

func (m *ADBManager) refreshPairedLocked() {
	mp := m.pairedMarkerPathLocked()
	if mp != "" {
		if _, err := os.Stat(mp); err == nil {
			m.status.Paired = true
		}
	}
}

func (m *ADBManager) ensureKey() (*adblocal.Key, error) {
	m.mu.Lock()
	if m.key != nil {
		k := m.key
		m.mu.Unlock()
		return k, nil
	}
	kp := m.keyPathLocked()
	m.mu.Unlock()

	k, err := adblocal.LoadOrCreateKey(kp, "remote-assist@android")
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	if m.key == nil {
		m.key = k
	} else {
		k = m.key
	}
	m.mu.Unlock()
	return k, nil
}

// Status 返回当前 ADB 状态快照。
func (m *ADBManager) Status() ADBStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.client != nil && !m.client.Alive() {
		m.client = nil
		m.status.Connected = false
		if m.status.State == "connected" {
			m.status.State = "disconnected"
		}
	}
	m.refreshPairedLocked()
	return m.status
}

// Client 返回当前活跃的 adblocal.Client；未连接时返回 nil。
func (m *ADBManager) Client() *adblocal.Client {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.client != nil && m.client.Alive() {
		return m.client
	}
	return nil
}

// Connected 返回当前是否已建立活跃的本机 ADB 连接。
func (m *ADBManager) Connected() bool {
	return m.Client() != nil
}

func (m *ADBManager) emitStatus(st ADBStatus) {
	m.mu.Lock()
	cb := m.onChange
	m.mu.Unlock()
	if cb != nil {
		cb(st)
	}
}

// Pair 执行 Android 11+ 无线调试 6 位配对码握手。
func (m *ADBManager) Pair(ctx context.Context, host string, port int, code string) (*adblocal.PairResult, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	key, err := m.ensureKey()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(host) == "" {
		host = "127.0.0.1"
	}

	m.mu.Lock()
	wasConnected := m.client != nil && m.client.Alive()
	prevStatus := m.status
	if !wasConnected {
		m.status.State = "pairing"
		m.status.Message = fmt.Sprintf("正在与 %s:%d 配对...", host, port)
	}
	st := m.status
	m.mu.Unlock()
	m.emitStatus(st)

	res, err := adblocal.Pair(ctx, host, port, code, key)
	if err != nil {
		m.mu.Lock()
		if !wasConnected {
			m.status = prevStatus
			m.status.State = "disconnected"
			m.status.Message = err.Error()
		}
		st = m.status
		m.mu.Unlock()
		m.emitStatus(st)
		return nil, err
	}

	m.mu.Lock()
	if mp := m.pairedMarkerPathLocked(); mp != "" {
		_ = os.MkdirAll(filepath.Dir(mp), 0o700)
		_ = os.WriteFile(mp, []byte(res.PeerGUID+"\n"), 0o600)
	}
	m.status.Paired = true
	if !wasConnected {
		m.status.State = "disconnected"
		m.status.Message = "配对成功，正在等待连接无线调试端口"
	} else {
		m.status.Message = "配对成功"
	}
	st = m.status
	m.mu.Unlock()
	m.emitStatus(st)
	return res, nil
}

// Connect 连接到本机无线调试端口（或 TCP 5555）。
func (m *ADBManager) Connect(ctx context.Context, host string, port int) (ADBStatus, error) {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	key, err := m.ensureKey()
	if err != nil {
		return m.Status(), err
	}
	if strings.TrimSpace(host) == "" {
		host = "127.0.0.1"
	}

	m.mu.Lock()
	old := m.client
	m.client = nil
	m.status.Connected = false
	m.status.State = "connecting"
	m.status.Host = host
	m.status.Port = port
	m.status.Message = fmt.Sprintf("正在连接 ADB %s:%d ...", host, port)
	st := m.status
	m.mu.Unlock()
	if old != nil {
		old.Close()
	}
	m.emitStatus(st)

	readyCh := make(chan struct{})
	var created *adblocal.Client
	c, err := adblocal.Connect(ctx, host, port, key, func(discErr error) {
		<-readyCh
		m.mu.Lock()
		if created == nil || m.client != created {
			m.mu.Unlock()
			return
		}
		m.client = nil
		m.status.Connected = false
		m.status.State = "disconnected"
		if discErr != nil {
			m.status.Message = "ADB 连接已断开: " + discErr.Error()
		} else {
			m.status.Message = "ADB 连接已断开"
		}
		cur := m.status
		m.mu.Unlock()
		m.emitStatus(cur)
	})
	if err != nil {
		close(readyCh)
		m.mu.Lock()
		m.status.Connected = false
		m.status.State = "disconnected"
		m.status.Message = err.Error()
		cur := m.status
		m.mu.Unlock()
		m.emitStatus(cur)
		return cur, err
	}

	m.mu.Lock()
	if !c.Alive() {
		m.status.Connected = false
		m.status.State = "disconnected"
		m.status.Message = "ADB 连接建立后立即断开"
		cur := m.status
		m.mu.Unlock()
		close(readyCh)
		m.emitStatus(cur)
		return cur, errors.New("adblocal: connection closed immediately after handshake")
	}
	created = c
	m.client = c
	if mp := m.pairedMarkerPathLocked(); mp != "" {
		_ = os.MkdirAll(filepath.Dir(mp), 0o700)
		_ = os.WriteFile(mp, []byte("connected\n"), 0o600)
	}
	m.status = ADBStatus{
		State:     "connected",
		Connected: true,
		Paired:    true,
		Host:      host,
		Port:      port,
		Banner:    c.Banner(),
		ShellV2:   c.HasShellV2(),
		Message:   fmt.Sprintf("已连接无线调试（%s:%d · uid=2000 Shell）", host, port),
	}
	cur := m.status
	m.mu.Unlock()
	close(readyCh)
	m.emitStatus(cur)
	return cur, nil
}

// Disconnect 主动断开当前 ADB 连接。
func (m *ADBManager) Disconnect() {
	m.opMu.Lock()
	defer m.opMu.Unlock()

	m.mu.Lock()
	old := m.client
	m.client = nil
	m.status.Connected = false
	m.status.State = "disconnected"
	m.status.Banner = ""
	m.status.ShellV2 = false
	m.status.Message = "已断开无线调试"
	cur := m.status
	m.mu.Unlock()

	if old != nil {
		old.Close()
	}
	m.emitStatus(cur)
}

// ---------- ADB 提权版工具实现（exec / process_list / process_kill / input fallback） ----------

type androidExecTool struct {
	h        *Host
	sb       *agent.Sandbox
	fallback agent.Tool
}

func (t *androidExecTool) Name() string { return "exec" }

func (t *androidExecTool) Run(ctx context.Context, raw json.RawMessage, sink agent.StreamSink) (json.RawMessage, error) {
	id, callCtx, cancel := t.h.trackCall("exec", ctx)
	defer func() {
		t.h.untrackCall(id)
		cancel()
	}()
	if !t.h.Policy().ExecEnabled {
		return nil, errors.New("exec_denied: 手机端未开启命令执行权限")
	}

	var a tools.ExecArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, fmt.Errorf("bad args: %w", err)
	}
	if len(a.Argv) == 0 {
		return nil, errors.New("argv required")
	}
	if a.Detach && a.Stream {
		return nil, errors.New("bad args: detach and stream are mutually exclusive")
	}
	if t.sb != nil {
		if err := t.sb.CheckExec(a.Argv); err != nil {
			return nil, err
		}
	}

	adb := t.h.adbClient()
	if adb == nil || a.Detach {
		// 未连接无线 ADB（或请求 detach 后台日志文件）时，回退到本地沙箱 exec
		rewritten := rewriteExecArgs(raw, t.h.defaultWorkingDir())
		return t.fallback.Run(callCtx, rewritten, sink)
	}

	timeout := adbDefaultExecTimeout
	if a.TimeoutMs > 0 {
		timeout = time.Duration(a.TimeoutMs) * time.Millisecond
	}
	runCtx, runCancel := context.WithTimeout(callCtx, timeout)
	defer runCancel()

	cmdLine := buildADBShellCommand(a.Argv, a.Cwd, a.Env, t.h.defaultWorkingDir())
	t.h.emitAudit("info", "ADB(uid=2000) 执行命令: "+truncateAuditCmd(cmdLine, 120))

	if a.Stream && sink != nil {
		outW := &sinkStreamWriter{sink: sink, name: "stdout", onErr: runCancel}
		errW := &sinkStreamWriter{sink: sink, name: "stderr", onErr: runCancel}
		exitCode, err := adb.Exec(runCtx, cmdLine, a.StdinBytes, outW, errW)
		if runCtx.Err() == context.DeadlineExceeded {
			return nil, errors.New("deadline_exceeded: exec timed out")
		}
		if err != nil {
			return json.Marshal(tools.ExecResult{ExitCode: -1, Error: err.Error()})
		}
		return json.Marshal(tools.ExecResult{ExitCode: exitCode})
	}

	maxOut := a.MaxOutputBytes
	if maxOut <= 0 {
		maxOut = adbDefaultMaxOutput
	} else if maxOut > adbMaxOutputCeiling {
		maxOut = adbMaxOutputCeiling
	}
	outBuf := newADBOutputCap(maxOut)
	errBuf := newADBOutputCap(maxOut)
	exitCode, err := adb.Exec(runCtx, cmdLine, a.StdinBytes, outBuf, errBuf)
	if runCtx.Err() == context.DeadlineExceeded {
		return nil, errors.New("deadline_exceeded: exec timed out")
	}
	if err != nil {
		return json.Marshal(tools.ExecResult{
			ExitCode:        -1,
			Stdout:          outBuf.bytes(),
			Stderr:          errBuf.bytes(),
			StdoutTruncated: outBuf.truncated,
			StderrTruncated: errBuf.truncated,
			Error:           err.Error(),
		})
	}
	return json.Marshal(tools.ExecResult{
		ExitCode:        exitCode,
		Stdout:          outBuf.bytes(),
		Stderr:          errBuf.bytes(),
		StdoutTruncated: outBuf.truncated,
		StderrTruncated: errBuf.truncated,
	})
}

type sinkStreamWriter struct {
	sink  agent.StreamSink
	name  string
	onErr context.CancelFunc
}

func (w *sinkStreamWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if err := w.sink.Send(w.name, p); err != nil {
		if w.onErr != nil {
			w.onErr()
		}
		return 0, err
	}
	return len(p), nil
}

type adbOutputCap struct {
	max       int
	buf       bytes.Buffer
	truncated bool
}

func newADBOutputCap(max int) *adbOutputCap {
	return &adbOutputCap{max: max}
}

func (c *adbOutputCap) Write(p []byte) (int, error) {
	rem := c.max - c.buf.Len()
	if rem > 0 {
		if len(p) <= rem {
			c.buf.Write(p)
		} else {
			c.buf.Write(p[:rem])
			c.truncated = true
		}
	} else if len(p) > 0 {
		c.truncated = true
	}
	return len(p), nil
}

func (c *adbOutputCap) bytes() []byte {
	b := c.buf.Bytes()
	if !c.truncated || len(b) == 0 {
		return b
	}
	// 截断时对齐到合法 UTF-8 字符边界，避免切半个多字节汉字
	for len(b) > 0 && !utf8.Valid(b) && len(b) > c.max-utf8.UTFMax {
		b = b[:len(b)-1]
	}
	return b
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func buildADBShellCommand(argv []string, cwd string, env map[string]string, defaultCwd string) string {
	var prefix strings.Builder
	// 稳定排序环境变量，便于测试与审计
	if len(env) > 0 {
		keys := make([]string, 0, len(env))
		for k := range env {
			if isValidEnvKey(k) {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			prefix.WriteString(k)
			prefix.WriteByte('=')
			prefix.WriteString(shellQuote(env[k]))
			prefix.WriteByte(' ')
		}
	}

	var body string
	if len(argv) == 3 && (argv[0] == "sh" || argv[0] == "/system/bin/sh" || argv[0] == "/bin/sh" || argv[0] == "bash") && argv[1] == "-c" {
		if prefix.Len() > 0 {
			body = prefix.String() + "/system/bin/sh -c " + shellQuote(argv[2])
		} else {
			body = argv[2]
		}
	} else {
		var parts []string
		for _, arg := range argv {
			parts = append(parts, shellQuote(arg))
		}
		body = prefix.String() + strings.Join(parts, " ")
	}

	explicitCwd := strings.TrimSpace(cwd)
	if explicitCwd != "" && explicitCwd != "/" {
		// 显式指定的目录不存在时应直接报错，避免静默在错误目录执行命令
		return "cd " + shellQuote(explicitCwd) + " && " + body
	}
	fallbackCwd := strings.TrimSpace(defaultCwd)
	if fallbackCwd != "" && fallbackCwd != "/" {
		return "cd " + shellQuote(fallbackCwd) + " 2>/dev/null; " + body
	}
	return body
}

func isValidEnvKey(k string) bool {
	if k == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		isLetter := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isLetter {
			return false
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

func truncateAuditCmd(s string, maxRunes int) string {
	r := []rune(strings.ReplaceAll(s, "\n", " "))
	if len(r) <= maxRunes {
		return string(r)
	}
	return string(r[:maxRunes]) + "..."
}

// ---------- ADB 提权版 process_list / process_kill ----------

type androidProcessListTool struct {
	h        *Host
	fallback agent.Tool
}

func (t *androidProcessListTool) Name() string { return "process_list" }

func (t *androidProcessListTool) Run(ctx context.Context, raw json.RawMessage, sink agent.StreamSink) (json.RawMessage, error) {
	id, callCtx, cancel := t.h.trackCall("exec", ctx)
	defer func() {
		t.h.untrackCall(id)
		cancel()
	}()
	if !t.h.Policy().ExecEnabled {
		return nil, errors.New("exec_denied: 手机端未开启命令与进程查看权限")
	}
	adb := t.h.adbClient()
	if adb == nil {
		return t.fallback.Run(callCtx, raw, sink)
	}

	var a tools.ProcessListArgs
	_ = json.Unmarshal(raw, &a)

	pctx, pcancel := context.WithTimeout(callCtx, adbProcListTimeout)
	defer pcancel()
	var out bytes.Buffer
	_, err := adb.Exec(pctx, "ps -A -o PID,USER,RSS,ARGS 2>/dev/null || ps -A", nil, &out, nil)
	if err != nil {
		return t.fallback.Run(callCtx, raw, sink)
	}
	procs := parseAndroidPSOutput(out.String())
	if a.Filter != "" {
		f := strings.ToLower(a.Filter)
		filtered := procs[:0]
		for _, p := range procs {
			if strings.Contains(strings.ToLower(p.Name), f) || strings.Contains(strings.ToLower(p.CmdLine), f) {
				filtered = append(filtered, p)
			}
		}
		procs = filtered
	}
	maxCount := a.MaxCount
	if maxCount <= 0 {
		maxCount = 100
	}
	total := len(procs)
	truncated := false
	if len(procs) > maxCount {
		procs = procs[:maxCount]
		truncated = true
	}
	return json.Marshal(tools.ProcessListResult{
		Procs:     procs,
		Total:     total,
		Truncated: truncated,
		Stats:     true,
		SelfPID:   os.Getpid(),
	})
}

func parseAndroidPSOutput(raw string) []tools.ProcInfo {
	lines := strings.Split(raw, "\n")
	procs := make([]tools.ProcInfo, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		// 首列为 PID（ps -A -o PID,USER,RSS,ARGS）或第二列为 PID（默认 toybox ps -A: USER PID PPID VSZ RSS ... NAME）
		if pid, err := strconv.Atoi(fields[0]); err == nil && pid > 0 {
			user := fields[1]
			rssKB, _ := strconv.ParseInt(fields[2], 10, 64)
			cmdline := strings.Join(fields[3:], " ")
			name := filepath.Base(fields[3])
			procs = append(procs, tools.ProcInfo{
				PID:      pid,
				User:     user,
				MemBytes: rssKB * 1024,
				Name:     name,
				CmdLine:  cmdline,
			})
			continue
		}
		if len(fields) >= 9 {
			if pid, err := strconv.Atoi(fields[1]); err == nil && pid > 0 {
				user := fields[0]
				rssKB, _ := strconv.ParseInt(fields[4], 10, 64)
				cmdline := strings.Join(fields[8:], " ")
				name := filepath.Base(fields[8])
				procs = append(procs, tools.ProcInfo{
					PID:      pid,
					User:     user,
					MemBytes: rssKB * 1024,
					Name:     name,
					CmdLine:  cmdline,
				})
			}
		}
	}
	return procs
}

type androidProcessKillTool struct {
	h        *Host
	fallback agent.Tool
}

func (t *androidProcessKillTool) Name() string { return "process_kill" }

func (t *androidProcessKillTool) Run(ctx context.Context, raw json.RawMessage, sink agent.StreamSink) (json.RawMessage, error) {
	id, callCtx, cancel := t.h.trackCall("exec", ctx)
	defer func() {
		t.h.untrackCall(id)
		cancel()
	}()
	if !t.h.Policy().ExecEnabled {
		return nil, errors.New("exec_denied: 手机端未开启命令与进程控制权限")
	}
	adb := t.h.adbClient()
	if adb == nil {
		return t.fallback.Run(callCtx, raw, sink)
	}
	var a tools.ProcessKillArgs
	_ = json.Unmarshal(raw, &a)
	if a.PID <= 0 {
		return json.Marshal(tools.ProcessKillResult{OK: false, Message: "需要有效的正整数 pid"})
	}
	sig := "-9"
	if a.Force != nil && !*a.Force {
		sig = "-15"
	}
	kctx, kcancel := context.WithTimeout(callCtx, adbProcKillTimeout)
	defer kcancel()
	var outBuf, errBuf bytes.Buffer
	code, err := adb.Exec(kctx, fmt.Sprintf("kill %s %d", sig, a.PID), nil, &outBuf, &errBuf)
	msg := strings.TrimSpace(strings.TrimSpace(outBuf.String()) + "\n" + strings.TrimSpace(errBuf.String()))
	msg = strings.TrimSpace(msg)
	if err != nil {
		if msg == "" {
			msg = err.Error()
		}
		return json.Marshal(tools.ProcessKillResult{OK: false, Message: msg})
	}
	if code != 0 {
		if msg == "" {
			msg = fmt.Sprintf("kill exited with code %d", code)
		}
		return json.Marshal(tools.ProcessKillResult{OK: false, Message: msg})
	}
	return json.Marshal(tools.ProcessKillResult{OK: true, Message: msg})
}

// ---------- ADB 触控兜底（未开启无障碍服务时，通过 uid=2000 input tap/swipe/keyevent 兜底注入） ----------

func (h *Host) resetADBPointerState() {
	h.adbPtrMu.Lock()
	h.adbHasDown = false
	h.adbPtrMu.Unlock()
}

func (h *Host) applyInputViaADB(ctx context.Context, adb *adblocal.Client, events []tools.InputEvent, screenW, screenH int) (int, error) {
	if screenW <= 0 || screenH <= 0 {
		screenW, screenH = 1080, 2400
	}
	cmds := make([]string, 0, len(events))
	applied := 0

	toPx := func(nx, ny float64) (int, int) {
		x := int(math.Round(nx * float64(screenW)))
		y := int(math.Round(ny * float64(screenH)))
		if x < 0 {
			x = 0
		} else if x >= screenW {
			x = screenW - 1
		}
		if y < 0 {
			y = 0
		} else if y >= screenH {
			y = screenH - 1
		}
		return x, y
	}

	h.adbPtrMu.Lock()
	if h.adbHasDown && time.Since(h.adbDownAt) > 15*time.Second {
		h.adbHasDown = false
	}
	hasDown := h.adbHasDown
	downX, downY := h.adbDownX, h.adbDownY
	downAt := h.adbDownAt
	for _, ev := range events {
		switch ev.Type {
		case "down":
			if ev.Button == "right" {
				cmds = append(cmds, "input keyevent 4")
				applied++
				continue
			}
			downX, downY = toPx(ev.X, ev.Y)
			hasDown = true
			downAt = time.Now()
		case "up":
			if !hasDown {
				continue
			}
			ux, uy := toPx(ev.X, ev.Y)
			dx := ux - downX
			dy := uy - downY
			if dx*dx+dy*dy <= 225 {
				cmds = append(cmds, fmt.Sprintf("input tap %d %d", ux, uy))
			} else {
				dur := int(time.Since(downAt).Milliseconds())
				if dur < 120 {
					dur = 120
				} else if dur > 800 {
					dur = 800
				}
				cmds = append(cmds, fmt.Sprintf("input swipe %d %d %d %d %d", downX, downY, ux, uy, dur))
			}
			hasDown = false
			applied++
		case "click":
			if ev.Button == "right" {
				cmds = append(cmds, "input keyevent 4")
				applied++
				continue
			}
			cx, cy := toPx(ev.X, ev.Y)
			cmds = append(cmds, fmt.Sprintf("input tap %d %d", cx, cy))
			applied++
		case "dblclick":
			cx, cy := toPx(ev.X, ev.Y)
			cmds = append(cmds, fmt.Sprintf("input tap %d %d && input tap %d %d", cx, cy, cx, cy))
			applied++
		case "wheel":
			cx, cy := toPx(ev.X, ev.Y)
			step := int(float64(screenH) * 0.18)
			if step < 120 {
				step = 120
			}
			startY := cy
			var endY int
			if ev.DY < 0 {
				if startY > screenH-1-step {
					startY = screenH - 1 - step
					if startY < 0 {
						startY = 0
					}
				}
				endY = startY + step
				if endY >= screenH {
					endY = screenH - 1
				}
			} else {
				if startY < step {
					startY = step
					if startY >= screenH {
						startY = screenH - 1
					}
				}
				endY = startY - step
				if endY < 0 {
					endY = 0
				}
			}
			if startY != endY {
				cmds = append(cmds, fmt.Sprintf("input swipe %d %d %d %d 160", cx, startY, cx, endY))
				applied++
			}
		case "key", "key_down":
			if kc := mapBrowserKeyToAndroidKeycode(ev.Key); kc > 0 {
				cmds = append(cmds, fmt.Sprintf("input keyevent %d", kc))
				applied++
			}
		case "text":
			if s := sanitizeADBInputText(ev.Text); s != "" {
				cmds = append(cmds, "input text "+shellQuote(s))
				applied++
			}
		case "lock":
			cmds = append(cmds, "input keyevent 26")
			applied++
		}
	}
	h.adbHasDown = hasDown
	h.adbDownX = downX
	h.adbDownY = downY
	h.adbDownAt = downAt
	h.adbPtrMu.Unlock()

	if len(cmds) == 0 {
		return 0, nil
	}
	ictx, icancel := context.WithTimeout(ctx, adbInputTimeout)
	defer icancel()
	var errBuf bytes.Buffer
	code, err := adb.Exec(ictx, strings.Join(cmds, " && "), nil, nil, &errBuf)
	if err != nil {
		return 0, fmt.Errorf("adb input failed: %w", err)
	}
	if code != 0 {
		return 0, fmt.Errorf("adb input exit %d: %s", code, strings.TrimSpace(errBuf.String()))
	}
	return applied, nil
}

func mapBrowserKeyToAndroidKeycode(key string) int {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "escape", "browserback", "goback", "back":
		return 4 // KEYCODE_BACK
	case "home":
		return 3 // KEYCODE_HOME
	case "enter", "return":
		return 66 // KEYCODE_ENTER
	case "backspace":
		return 67 // KEYCODE_DEL
	case "delete":
		return 112 // KEYCODE_FORWARD_DEL
	case "tab":
		return 61 // KEYCODE_TAB
	case "arrowup":
		return 19
	case "arrowdown":
		return 20
	case "arrowleft":
		return 21
	case "arrowright":
		return 22
	case " ":
		return 62 // KEYCODE_SPACE
	case "audiovolumeup":
		return 24
	case "audiovolumedown":
		return 25
	default:
		return 0
	}
}

func sanitizeADBInputText(s string) string {
	// Android `input text` 仅稳定支持可打印 ASCII（空格需编码为 %s；跳过字面 % 以防部分 ROM 误解析）
	var b strings.Builder
	for _, r := range s {
		if r == ' ' {
			b.WriteString("%s")
		} else if r == '%' {
			continue
		} else if r >= 0x21 && r <= 0x7e {
			b.WriteRune(r)
		}
	}
	return b.String()
}
