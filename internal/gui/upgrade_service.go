package gui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/remote-assist/tool/internal/upgradeflags"
)

// 服务模式（Windows SCM / systemd）下的通道内升级。
//
// 与 make-before-break 的根本区别：服务监管看到 share 子进程退出就会拉起一个新的，
// 所以「起 new share → 验证 → 杀 old」这条路在服务模式下必然留下两个 share（旧的被服务
// 重新拉起的那份 + 升级器自己起的候选）。服务模式改为「起过渡 share 接管通道 → 换文件
// → 结束旧子进程（监管拉起新版）→ 读回新协助码」，任何时刻最多两个 share，收尾只剩
// 服务监管的那一个。
//
// 协助码由服务的 --code-file 交回：新 share 注册成功后会把码写进这个文件，help 侧
// 轮询到新码再回连。服务 share 用持久 ClientID（--service-managed，见
// client.NewShareModeWithDaemon），重启后 relay 复用原会话并沿用原码。

const (
	defaultWinServiceName   = "RemoteAssistShare"
	defaultLinuxServiceName = "remote-assist"
	serviceStopTimeout      = 30 * time.Second
	serviceStartTimeout     = 45 * time.Second
	serviceCodeTimeout      = 45 * time.Second
)

// serviceIdentity 是从 old share 命令行还原出的服务信息。
type serviceIdentity struct {
	OS       string // windows / linux
	Name     string // SCM 服务名或 systemd unit 名（不含 .service）
	CodeFile string // 服务写入协助码的文件（升级后从它读回新码）
	ExePath  string // 服务可执行文件（= probe.Exe）
}

// serviceNameFromArgv 从 `... service run --name X -- share ...` 形式的命令行取服务名。
// 服务配置里 exe 后面跟的第一个子命令是 service run；取不到时用平台默认名。
func serviceNameFromArgv(remoteOS string, argv []string) string {
	fallback := defaultWinServiceName
	if remoteOS == "linux" {
		fallback = defaultLinuxServiceName
	}
	for i := 0; i+2 < len(argv); i++ {
		if argv[i] != "service" || argv[i+1] != "run" {
			continue
		}
		j := i + 2
		for j < len(argv) {
			if argv[j] == "--" {
				break
			}
			if argv[j] == "--name" && j+1 < len(argv) {
				if name := strings.TrimSpace(argv[j+1]); name != "" {
					return name
				}
				return fallback
			}
			if v, ok := strings.CutPrefix(argv[j], "--name="); ok {
				if name := strings.TrimSpace(v); name != "" {
					return name
				}
				return fallback
			}
			j++
		}
	}
	return fallback
}

// serviceCodeFilePath 取服务 share 写入协助码的路径：优先 --code-file，兼容
// --code-file-mirror（链式升级时真宿主路径在 mirror 里，见 upgradeflags.HostCodeFile）。
func serviceCodeFilePath(argv []string) string {
	return upgradeflags.HostCodeFile(argv)
}

// detectServiceIdentity 判断 old share 是否由服务监管，是则返回服务信息。
// 不是服务模式时返回 nil。hasFlag 表示命令行里有 --service-managed（新版本服务安装），
// 没有时（旧版本安装）由调用方探测祖先进程兜底，见 handleUpgrade 的分流。
func detectServiceIdentity(probe remoteProcessProbe) *serviceIdentity {
	return detectServiceIdentityFlag(probe, upgradeflags.ServiceManaged(probe.Argv))
}

// detectServiceIdentityFlag 同 detectServiceIdentity，但服务标记由调用方判定
// （旧版服务的 share 命令行里没有 --service-managed，need 按祖先进程判定）。
func detectServiceIdentityFlag(probe remoteProcessProbe, managed bool) *serviceIdentity {
	if !managed {
		return nil
	}
	codeFile := serviceCodeFilePath(probe.Argv)
	if codeFile == "" {
		return nil // 没有 code-file 就无处读回新码；退回原来的 make-before-break
	}
	return &serviceIdentity{
		OS:       probe.OS,
		Name:     serviceNameFromArgv(probe.OS, probe.Argv),
		CodeFile: codeFile,
		ExePath:  probe.Exe,
	}
}

// serviceControl 返回操作服务的命令：Windows 用 sc.exe，Linux 用 systemctl。
func serviceControl(svc *serviceIdentity, action string) []string {
	if svc.OS == "windows" {
		return []string{"sc.exe", action, svc.Name}
	}
	if action == "start" || action == "stop" {
		return []string{"systemctl", action, svc.Name + ".service"}
	}
	return []string{"systemctl", action, svc.Name}
}

// serviceActive 返回服务是否处于活动状态：Windows 解析 sc query 的 STATE，
// Linux 用 systemctl is-active（退出码 0 且 stdout 为 active）。
func serviceActive(svc *serviceIdentity, res remoteExecResult) bool {
	text := res.Stdout
	if svc.OS == "windows" {
		return strings.Contains(text, "RUNNING") || strings.Contains(text, "START_PENDING")
	}
	return strings.TrimSpace(text) == "active"
}

// serviceStateAnswer 判断一次服务状态查询是否给出了可用答案：命令成功，或（Linux）
// stdout 里有状态词——is-active 在 inactive/failed 时退出码非零，状态仍打印在 stdout。
func serviceStateAnswer(svc *serviceIdentity, res remoteExecResult, err error) bool {
	if err == nil {
		return true
	}
	return svc.OS == "linux" && strings.TrimSpace(res.Stdout) != ""
}

// serviceMatchesState 严格判断服务是否已到达目标终态：
// Windows 上 STOP_PENDING / START_PENDING 是过渡态：等待停止（wantActive=false）必须看到 STOPPED，
// 等待启动（wantActive=true）必须看到 RUNNING，绝不能把 STOP_PENDING 误判为已停止而提前 sc start。
func serviceMatchesState(svc *serviceIdentity, res remoteExecResult, wantActive bool) bool {
	text := res.Stdout
	if svc.OS == "windows" {
		if wantActive {
			return strings.Contains(text, "RUNNING")
		}
		return strings.Contains(text, "STOPPED")
	}
	st := strings.TrimSpace(text)
	if wantActive {
		return st == "active"
	}
	return st == "inactive" || st == "failed" || st == "dead"
}

// waitServiceState 轮询直到服务到达期望状态或超时。wantActive=false 表示等它停下。
func waitServiceState(ctx context.Context, client *MCPClient, svc *serviceIdentity, wantActive bool, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	query := "query"
	if svc.OS == "linux" {
		query = "is-active"
	}
	var last remoteExecResult
	for {
		res, err := execRemoteTimeout(ctx, client, serviceControl(svc, query), 15000)
		last = res
		// Linux 的 is-active 在 inactive/failed 时退出码非零（3/4），状态仍打印在 stdout 上。
		// 不能因为它返回非零就当查询失败，否则「等它停下」永远等不到。
		if serviceStateAnswer(svc, res, err) && serviceMatchesState(svc, res, wantActive) {
			return nil
		}
		if time.Now().After(deadline) {
			state := strings.TrimSpace(last.Stdout)
			if state == "" {
				state = strings.TrimSpace(last.Error + last.Stderr)
			}
			if state == "" {
				state = "unknown"
			}
			return fmt.Errorf("等待服务 %s %s 超时（当前: %s）", svc.Name, map[bool]string{true: "启动", false: "停止"}[wantActive], state)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// remoteMTimeScript 取远端文件修改时间（Windows FILETIME 风格的 Unix 纳秒），文件不存在时输出 0。
// 服务重启用它判定"新 share 是否已经写过码文件"：只看内容会和停服务前的旧码文件混淆。
const remoteMTimeScript = `$ErrorActionPreference = 'Stop'
if (Test-Path -LiteralPath $value) {
    [IO.File]::GetLastWriteTimeUtc($value).Ticks
} else { 0 }`

// remoteMTime 返回远端文件的修改时间（Windows ticks，1 tick = 100ns；Linux 为 Unix 秒）。
func remoteMTime(ctx context.Context, client *MCPClient, remoteOS, path string) (int64, error) {
	if remoteOS == "windows" {
		res, err := execRemoteTimeout(ctx, client, []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command",
			windowsPowerShellArgScript(path, remoteMTimeScript)}, 15000)
		if err != nil {
			return 0, err
		}
		var ticks int64
		_, scanErr := fmt.Sscanf(strings.TrimSpace(res.Stdout), "%d", &ticks)
		return ticks, scanErr
	}
	res, err := execRemoteTimeout(ctx, client, []string{"stat", "-c", "%Y", path}, 15000)
	if err != nil {
		return 0, nil // 文件不存在
	}
	var sec int64
	_, scanErr := fmt.Sscanf(strings.TrimSpace(res.Stdout), "%d", &sec)
	return sec, scanErr
}

// codeFileBaseline 返回用于判定「服务 share 已写新码」的基准时间：就是重启前读到的
// 修改时间本身，要求新码文件的 mtime **严格晚于** 它。
//
// 不能像初版那样把基准往前挪 1 秒：旧文件自己的 mtime 恒大于「自己减 1 秒」，于是旧文件
// 永远满足时间条件，只能再靠内容比对排除——而服务 share 用持久 ClientID，relay 复用原
// 会话时新码与旧码**相同**（正是「协助码不变」的设计目标），内容比对会把真正的成功当成
// 失败。保持严格的「晚于」后：旧文件 mtime == 基准，天然不满足；新 share 注册后会重写
// 文件，mtime 必然更晚（服务重启本身要 2～3 秒，不存在同一次写入落在同一时间戳上的问题）。
func codeFileBaseline(mtime int64) int64 {
	return mtime
}

// parseServiceCode 判定一份码文件内容是否算「服务 share 已写出的新码」：写入时间必须严格
// 晚于重启前记录的基准，内容必须能解析出非空 code。**不比较内容是否与旧码不同**：服务
// share 用持久 ClientID，relay 在重连宽限期内复用原会话并沿用原码，这正是预期行为。
func parseServiceCode(raw string, mtime, after int64) (upgradeCodeFile, bool) {
	if mtime <= after {
		return upgradeCodeFile{}, false
	}
	var code upgradeCodeFile
	if decodeCodeFile(raw, &code) != nil || code.Code == "" {
		return upgradeCodeFile{}, false
	}
	return code, true
}

// waitServiceCode 轮询服务的 code-file，直到文件在 after 之后被重写且内容为有效协助码。
// after 是服务重启前记录的修改时间（见 codeFileBaseline）；服务重启期间旧码文件不会变，
// 只有新 share 注册后才会重写，用它区分"旧文件"和"新码"。
func waitServiceCode(ctx context.Context, client *MCPClient, svc *serviceIdentity, after int64, timeout time.Duration) (upgradeCodeFile, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		mtime, mtimeErr := remoteMTime(ctx, client, svc.OS, svc.CodeFile)
		if mtimeErr == nil && mtime > after {
			raw, err := readRemoteText(ctx, client, svc.CodeFile)
			if err == nil {
				if code, ok := parseServiceCode(raw, mtime, after); ok {
					return code, nil
				}
				lastErr = errors.New("协助码文件已重写但内容无效")
			} else {
				lastErr = err
			}
		} else if mtimeErr != nil {
			lastErr = mtimeErr
		} else {
			lastErr = errors.New("协助码文件尚未被新 share 重写")
		}
		if time.Now().After(deadline) {
			if lastErr != nil {
				return upgradeCodeFile{}, fmt.Errorf("等待新协助码超时: %w", lastErr)
			}
			return upgradeCodeFile{}, errors.New("等待新协助码超时")
		}
		select {
		case <-ctx.Done():
			return upgradeCodeFile{}, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// serviceAncestorScript 沿父进程链向上找 `remote service run --name X -- share ...`。
// 服务安装的 share 由服务监管进程（SCM 主体）派生，命令行里一定带 "service run"；旧版本
// 服务的 share 没有 --service-managed 旗标，只能靠进程树认出来。
//
// 本脚本由 share 执行，自身(parent=1) → share(parent=2) → 可能夹一层 cmd 之类的包装 →
// 服务监管进程，所以要向上遍历几层，不能只看直接父进程（直接父进程是 share 自己）。
// 输出一行：managed=1/0 + Tab + 服务名（取不到为空）。
const serviceAncestorScript = `$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = New-Object Text.UTF8Encoding($false)
$cur = Get-CimInstance Win32_Process -Filter ("ProcessId=" + $PID)
$managed = 0
$name = ''
for ($i = 0; $i -lt 5 -and $cur; $i++) {
    if (-not $cur.ParentProcessId) { break }
    $cur = Get-CimInstance Win32_Process -Filter ("ProcessId=" + $cur.ParentProcessId)
    if (-not $cur -or -not $cur.CommandLine) { break }
    if ($cur.CommandLine -match '(?i)(?:^|\s)service\s+run(?:\s|$)') {
        $managed = 1
        $head = $cur.CommandLine
        $sep = $head.IndexOf(' -- ')
        if ($sep -ge 0) { $head = $head.Substring(0, $sep) }
        if ($head -match '(?i)--name[=\s]+"?([^"\s]+)') { $name = $matches[1] }
        break
    }
}
"$managed"+[char]9+$name`

// probeServiceAncestor 在 old share 上探测其父进程是否为服务监管进程。返回 (managed, name, err)。
// 只能跑在 Windows 上（SCM 主体）：Linux 的 systemd 直接 exec share，父进程是 1 号进程，
// 命令行里没有 "service run"，旧版 Linux 服务安装无法从进程树辨认，需依赖 --service-managed。
// 因此 Linux 旧版安装会退回原升级路径；置入新二进制后再升级即可走新路径。
func probeServiceAncestor(ctx context.Context, client *MCPClient, probe remoteProcessProbe) (bool, string, error) {
	if probe.OS != "windows" {
		return false, "", errors.New("service ancestor probe only supported on windows")
	}
	res, err := execRemoteTimeout(ctx, client, []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", serviceAncestorScript}, 20000)
	if err != nil {
		return false, "", err
	}
	fields := strings.Fields(strings.TrimSpace(res.Stdout))
	if len(fields) == 0 {
		return false, "", errors.New("empty service ancestor probe result")
	}
	managed := fields[0] == "1"
	name := ""
	if len(fields) > 1 {
		name = fields[1]
	}
	return managed, name, nil
}

// serviceUnitScript 从 share 进程的 cgroup 里取 systemd unit 名：systemd 把服务进程
// 放在 /system.slice/<unit>.service；用户级服务在 user@UID.service/app.slice/<unit>.service。
// 手动启动的进程落在 session-N.scope，取不到 .service 段（user@ 是用户管理器，不算）。
const serviceUnitScript = `cat "/proc/$PPID/cgroup" 2>/dev/null || true`

// parseSystemdUnit 从 /proc/<pid>/cgroup 的内容里取 unit 名（不含 .service）。
// 取最后一个 .service 段：用户级服务的路径形如
// /user.slice/user-1000.slice/user@1000.service/app.slice/remote-assist.service，
// user@ 是用户管理器，真正的 unit 在后面。手动启动的进程只有 session-N.scope，返回空。
func parseSystemdUnit(cgroup string) string {
	unit := ""
	for _, line := range strings.Split(cgroup, "\n") {
		for _, part := range strings.Split(line, "/") {
			name, ok := strings.CutSuffix(strings.TrimSpace(part), ".service")
			if !ok || name == "" || strings.HasPrefix(name, "user@") {
				continue
			}
			unit = name
		}
	}
	return unit
}

// probeLinuxServiceUnit 在 old share 上取它所属的 systemd unit 名（不含 .service）。
// 安装时可以用 --name 自定义 unit 名，share 自己的命令行里没有这个信息，只能从 cgroup 读。
// 取不到返回空串（调用方保留按平台默认名）。
func probeLinuxServiceUnit(ctx context.Context, client *MCPClient) (string, error) {
	res, err := execRemoteTimeout(ctx, client, []string{"sh", "-c", serviceUnitScript}, 15000)
	if err != nil {
		return "", err
	}
	return parseSystemdUnit(res.Stdout), nil
}
