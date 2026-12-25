package gui

import (
	"context"
	"crypto/rand"
	"debug/buildinfo"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	pathpkg "path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/remote-assist/tool/internal/update"
	"github.com/remote-assist/tool/internal/upgradeflags"
)

const maxUpgradeBinarySize = 256 << 20

type connectMetadata struct {
	Connected   bool   `json:"connected"`
	SessionID   string `json:"session_id"`
	Server      string `json:"server"`
	PeerVersion string `json:"peer_version"`
	PeerHost    string `json:"peer_host"`
	HelpVersion string `json:"help_version"`
	P2P         bool   `json:"p2p"`
	// P2PPath P2P 隧道实际走的路（direct / udp_relay），旧版 help 不返回。
	P2PPath string `json:"p2p_path"`
	// ProtoVersion 协商出的工具协议版本，"1" 表示兼容旧版的模式（安全防护已降级）。
	ProtoVersion string `json:"proto_version"`
	// Datagram 会话是否协商到桌面流数据报（v3 + relay 2.0 可用）。前端据此决定自动帧率上限。
	Datagram bool `json:"datagram"`
	// DesktopReadOnly 对端明确不支持远程操控（握手能力集未包含 input）。
	DesktopReadOnly bool `json:"desktop_readonly"`
}

type remoteExecResult struct {
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	Error    string `json:"error"`
}

type remoteProcessProbe struct {
	PID          int
	Exe          string
	CWD          string
	OS           string
	Arch         string
	Version      string
	Argv         []string
	StageRoot    string
	RootExplicit bool   // old share 显式设了非空 --root（决定升级目录能否放系统临时目录）
	TempDir      string // 远端系统临时目录，用作未受限 share 的升级目录父级
}

type upgradeCodeFile struct {
	Code      string `json:"code"`
	Server    string `json:"server"`
	ExpiresAt int64  `json:"expiresAt"`
}

func decodeToolResult(raw json.RawMessage, out any) error {
	var envelope struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &envelope); err == nil && len(envelope.Content) > 0 {
		return json.Unmarshal([]byte(envelope.Content[0].Text), out)
	}
	return json.Unmarshal(raw, out)
}

func decodeConnectMetadata(raw json.RawMessage) (connectMetadata, error) {
	var meta connectMetadata
	err := decodeToolResult(raw, &meta)
	return meta, err
}

func (s *Server) recordConnectMetadata(raw json.RawMessage, code, server string, noAuth bool, minProto string) {
	s.lastCode = code
	s.lastServer = server
	s.lastNoAuth = noAuth
	s.lastMinProto = minProto
	meta, err := decodeConnectMetadata(raw)
	if err != nil {
		return
	}
	s.peerVersion = meta.PeerVersion
	s.helpVersion = meta.HelpVersion
	s.peerHost = meta.PeerHost
	s.effectiveSrv = meta.Server
	s.sessionID = meta.SessionID
	s.p2p = meta.P2P
	s.p2pPath = meta.P2PPath
	s.protoVersion = meta.ProtoVersion
	s.datagram = meta.Datagram
	s.desktopReadOnly = meta.DesktopReadOnly
	s.connectedAt = time.Now()
}

func callRemoteJSON(ctx context.Context, client *MCPClient, tool string, args map[string]any, out any) error {
	raw, err := client.CallTool(ctx, tool, args)
	if err != nil {
		return err
	}
	return decodeToolResult(raw, out)
}

func execRemote(ctx context.Context, client *MCPClient, argv []string) (remoteExecResult, error) {
	return execRemoteTimeout(ctx, client, argv, 30000)
}

// execRemoteTimeout 同 execRemote，但指定远端超时。超时后 agent 会直接杀掉进程，被杀的
// 命令来不及跑自己的收尾（例如 upgrade-stage 的 defer 还原），慢命令要给足时间。
func execRemoteTimeout(ctx context.Context, client *MCPClient, argv []string, timeoutMS int) (remoteExecResult, error) {
	var result remoteExecResult
	err := callRemoteJSON(ctx, client, "exec", map[string]any{
		"argv":       argv,
		"timeout_ms": timeoutMS,
	}, &result)
	if err != nil {
		return result, err
	}
	if result.ExitCode != 0 {
		detail := strings.TrimSpace(result.Error)
		if detail == "" {
			detail = strings.TrimSpace(result.Stderr)
		}
		if detail == "" {
			detail = fmt.Sprintf("exit code %d", result.ExitCode)
		}
		return result, errors.New(detail)
	}
	return result, nil
}

// peerHostIsWindows 按 peer_host（sysinfo.Summary："user@host Windows 10 amd64"）末尾的
// 系统字段判断，不看开头的主机名——叫 windows-box 的 Linux 不能被认成 Windows。
func peerHostIsWindows(peerHost string) bool {
	goos, _, ok := update.PlatformFromHost(peerHost)
	return ok && goos == "windows"
}

// probeOrder 决定先跑哪种探测。一律先 Linux 的话，对端是装了 Git sh 的 Windows 时会白跑
// 一轮，失败时排在前面的 Linux 报错还会盖住真正的原因。peer_host 只是对端自报的提示，
// 所以另一种探测仍作兜底，不据此拒绝。
func probeOrder(peerHost string) []string {
	if peerHostIsWindows(peerHost) {
		return []string{"windows", "linux"}
	}
	return []string{"linux", "windows"}
}

func probeRemoteShare(ctx context.Context, client *MCPClient, fallbackVersion, peerHost string) (remoteProcessProbe, error) {
	var failures []string
	for _, osName := range probeOrder(peerHost) {
		var probe remoteProcessProbe
		var err error
		label := "Linux"
		if osName == "windows" {
			label = "Windows"
			probe, err = probeWindowsShare(ctx, client, fallbackVersion)
		} else {
			probe, err = probeLinuxShare(ctx, client, fallbackVersion)
		}
		if err == nil {
			return probe, nil
		}
		failures = append(failures, fmt.Sprintf("%s: %v", label, err))
	}
	return remoteProcessProbe{}, fmt.Errorf("无法探测远端 share（%s）", strings.Join(failures, "；"))
}

func probeLinuxShare(ctx context.Context, client *MCPClient, fallbackVersion string) (remoteProcessProbe, error) {
	// 固定顺序：pid, exe, cwd, uname-s, uname-m, tmpdir, [base64 cmdline]。tmpdir 放在
	// 条件性 cmdline 之前以保证位置稳定；cmdline 若缺（无 base64）末行不出现。
	const script = `printf '%s\n' "$PPID"; readlink "/proc/$PPID/exe"; readlink "/proc/$PPID/cwd"; uname -s; uname -m; printf '%s\n' "${TMPDIR:-/tmp}"; if command -v base64 >/dev/null 2>&1; then base64 "/proc/$PPID/cmdline" | tr -d '\n'; fi; printf '\n'`
	res, err := execRemote(ctx, client, []string{"sh", "-c", script})
	if err != nil {
		return remoteProcessProbe{}, fmt.Errorf("Linux probe failed (sh may be denied): %w", err)
	}
	probe, err := parseLinuxProbeOutput(res.Stdout, fallbackVersion)
	if err != nil {
		return remoteProcessProbe{}, err
	}
	if probe.Version == "" {
		if vres, verr := execRemote(ctx, client, []string{probe.Exe, "--version"}); verr == nil {
			probe.Version = extractVersion(vres.Stdout)
		}
	}
	return probe, nil
}

// parseLinuxProbeOutput 解析 probeLinuxShare 脚本的 stdout（纯函数，便于单测）：
// 固定行 pid/exe/cwd/os/arch/tmpdir，之后可选一行 base64 编码的 /proc/PID/cmdline。
func parseLinuxProbeOutput(stdout, fallbackVersion string) (remoteProcessProbe, error) {
	lines := strings.Split(strings.ReplaceAll(strings.TrimSpace(stdout), "\r", ""), "\n")
	if len(lines) < 6 {
		return remoteProcessProbe{}, fmt.Errorf("Linux probe returned %d lines, want 6", len(lines))
	}
	pid, err := strconv.Atoi(strings.TrimSpace(lines[0]))
	if err != nil || pid <= 1 {
		return remoteProcessProbe{}, fmt.Errorf("invalid old share PID %q", lines[0])
	}
	probe := remoteProcessProbe{
		PID:     pid,
		Exe:     strings.TrimSpace(lines[1]),
		CWD:     strings.TrimSpace(lines[2]),
		OS:      strings.ToLower(strings.TrimSpace(lines[3])),
		Arch:    normalizeArch(strings.TrimSpace(lines[4])),
		TempDir: strings.TrimSpace(lines[5]),
		Version: fallbackVersion,
	}
	if probe.OS != "linux" || probe.Exe == "" || probe.CWD == "" || probe.Arch == "" {
		return remoteProcessProbe{}, fmt.Errorf("unsupported target: os=%q arch=%q", probe.OS, lines[4])
	}
	if len(lines) >= 7 && strings.TrimSpace(lines[6]) != "" {
		if cmdline, derr := base64.StdEncoding.DecodeString(strings.TrimSpace(lines[6])); derr == nil {
			for _, arg := range strings.Split(strings.TrimRight(string(cmdline), "\x00"), "\x00") {
				probe.Argv = append(probe.Argv, arg)
			}
		}
	}
	// argv 是 --root/--code-file/standalone 三项策略的唯一依据（temp-dir 选择、宿主 code-file
	// 快照、拒绝 standalone 都靠它）。远端 stage 读 /proc 拿的是真 argv；若这里因远端缺 base64
	// 或解码失败拿到空 argv 还继续，就会与远端不对称：误判 no-root→选 /tmp 致握手 read_file
	// 够不到、且宿主 --code-file 被 new share 覆写却无快照可还原。故与 Windows 一样：拿不到
	// argv 直接中止，绝不带空 argv 继续。
	if len(probe.Argv) == 0 {
		return remoteProcessProbe{}, errors.New("无法获取 old share 命令行（远端缺 base64？）——升级依赖它判定 --root/--code-file，已中止")
	}
	probe.StageRoot, probe.RootExplicit, err = upgradeflags.StageRoot(probe.OS, probe.Argv, probe.CWD)
	if err != nil {
		return remoteProcessProbe{}, err
	}
	return probe, nil
}

const windowsProbeScript = `$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = New-Object Text.UTF8Encoding($false)
$OutputEncoding = [Console]::OutputEncoding
Add-Type -TypeDefinition @'
using System;
using System.Runtime.InteropServices;
public static class RemoteAssistCommandLine {
    [DllImport("shell32.dll", SetLastError=true)]
    static extern IntPtr CommandLineToArgvW([MarshalAs(UnmanagedType.LPWStr)] string commandLine, out int argc);
    [DllImport("kernel32.dll")]
    static extern IntPtr LocalFree(IntPtr value);
    public static string[] Split(string commandLine) {
        int argc;
        IntPtr argv = CommandLineToArgvW(commandLine, out argc);
        if (argv == IntPtr.Zero) throw new System.ComponentModel.Win32Exception();
        try {
            string[] result = new string[argc];
            for (int i = 0; i < argc; i++) result[i] = Marshal.PtrToStringUni(Marshal.ReadIntPtr(argv, i * IntPtr.Size));
            return result;
        } finally { LocalFree(argv); }
    }
}
'@
$self = Get-CimInstance Win32_Process -Filter ("ProcessId=" + $PID)
$old = Get-CimInstance Win32_Process -Filter ("ProcessId=" + $self.ParentProcessId)
if (-not $old -or -not $old.ExecutablePath -or -not $old.CommandLine) { throw 'cannot inspect parent share process' }
$argv = [RemoteAssistCommandLine]::Split($old.CommandLine)
$cwd = (Get-Location).ProviderPath
$stream = [IO.File]::Open($old.ExecutablePath, [IO.FileMode]::Open, [IO.FileAccess]::Read, ([IO.FileShare]::ReadWrite -bor [IO.FileShare]::Delete))
try {
    $reader = New-Object IO.BinaryReader($stream)
    if ($reader.ReadUInt16() -ne 0x5a4d) { throw 'old share is not a PE executable' }
    $stream.Position = 0x3c; $peOffset = $reader.ReadUInt32(); $stream.Position = $peOffset
    if ($reader.ReadUInt32() -ne 0x00004550) { throw 'old share has an invalid PE header' }
    $machine = $reader.ReadUInt16()
} finally { $stream.Dispose() }
$arch = switch ($machine) { 0x8664 { 'amd64' } 0xaa64 { 'arm64' } default { throw ("unsupported old share PE machine 0x{0:x4}" -f $machine) } }
[ordered]@{
    pid = [int]$old.ProcessId
    exe = [string]$old.ExecutablePath
    cwd = [string]$cwd
    os = 'windows'
    arch = $arch
    argv = @($argv)
    temp_dir = [string][IO.Path]::GetTempPath()
} | ConvertTo-Json -Compress`

func probeWindowsShare(ctx context.Context, client *MCPClient, fallbackVersion string) (remoteProcessProbe, error) {
	res, err := execRemote(ctx, client, []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", windowsProbeScript})
	if err != nil {
		return remoteProcessProbe{}, fmt.Errorf("PowerShell probe failed: %w", err)
	}
	var raw struct {
		PID     int      `json:"pid"`
		Exe     string   `json:"exe"`
		CWD     string   `json:"cwd"`
		OS      string   `json:"os"`
		Arch    string   `json:"arch"`
		Argv    []string `json:"argv"`
		TempDir string   `json:"temp_dir"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &raw); err != nil {
		return remoteProcessProbe{}, fmt.Errorf("decode PowerShell probe: %w", err)
	}
	probe := remoteProcessProbe{
		PID: raw.PID, Exe: raw.Exe, CWD: raw.CWD, OS: raw.OS, Arch: normalizeArch(raw.Arch),
		Version: fallbackVersion, Argv: raw.Argv, TempDir: raw.TempDir,
	}
	if probe.PID <= 1 || probe.OS != "windows" || probe.Exe == "" || probe.CWD == "" || probe.Arch == "" || len(probe.Argv) == 0 {
		return remoteProcessProbe{}, fmt.Errorf("invalid Windows probe result: pid=%d os=%q arch=%q", probe.PID, probe.OS, raw.Arch)
	}
	// StageRoot（含 standalone/no-auth 拒绝、--root 解析）统一在 Go 侧从 argv+cwd 计算，
	// 与 Linux 走同一 upgradeflags.StageRoot，PowerShell 只负责采集原始事实。
	probe.StageRoot, probe.RootExplicit, err = upgradeflags.StageRoot(probe.OS, probe.Argv, probe.CWD)
	if err != nil {
		return remoteProcessProbe{}, err
	}
	if probe.Version == "" {
		if vres, verr := execRemote(ctx, client, []string{probe.Exe, "--version"}); verr == nil {
			probe.Version = extractVersion(vres.Stdout)
		}
	}
	return probe, nil
}

func normalizeArch(arch string) string {
	switch strings.ToLower(strings.TrimSpace(arch)) {
	case "x86_64", "amd64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	default:
		return ""
	}
}

func inspectLinuxELF(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	header := make([]byte, 20)
	if _, err := io.ReadFull(f, header); err != nil {
		return "", fmt.Errorf("read ELF header: %w", err)
	}
	if string(header[:4]) != "\x7fELF" || header[5] != 1 {
		return "", errors.New("selected file is not a little-endian Linux ELF binary")
	}
	machine := binary.LittleEndian.Uint16(header[18:20])
	switch machine {
	case 62:
		return "amd64", nil
	case 183:
		return "arm64", nil
	default:
		return "", fmt.Errorf("unsupported ELF machine %d", machine)
	}
}

func inspectWindowsPE(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	header := make([]byte, 64)
	if _, err := io.ReadFull(f, header); err != nil {
		return "", fmt.Errorf("read PE header: %w", err)
	}
	if string(header[:2]) != "MZ" {
		return "", errors.New("selected file is not a Windows PE executable")
	}
	peOffset := int64(binary.LittleEndian.Uint32(header[0x3c:]))
	if peOffset < 0x40 || peOffset > 64<<20 {
		return "", errors.New("selected file has an invalid PE header offset")
	}
	peHeader := make([]byte, 6)
	if _, err := f.ReadAt(peHeader, peOffset); err != nil {
		return "", fmt.Errorf("read PE machine: %w", err)
	}
	if string(peHeader[:4]) != "PE\x00\x00" {
		return "", errors.New("selected file has an invalid PE signature")
	}
	switch binary.LittleEndian.Uint16(peHeader[4:]) {
	case 0x8664:
		return "amd64", nil
	case 0xaa64:
		return "arm64", nil
	default:
		return "", fmt.Errorf("unsupported PE machine 0x%04x", binary.LittleEndian.Uint16(peHeader[4:]))
	}
}

func inspectUpgradeBinary(path, remoteOS string) (string, error) {
	switch remoteOS {
	case "linux":
		return inspectLinuxELF(path)
	case "windows":
		return inspectWindowsPE(path)
	default:
		return "", fmt.Errorf("unsupported remote OS %q", remoteOS)
	}
}

func remoteJoin(remoteOS, base string, names ...string) string {
	if remoteOS == "windows" {
		out := strings.TrimRight(base, `\/`)
		for _, name := range names {
			out += `\` + strings.Trim(name, `\/`)
		}
		return out
	}
	parts := append([]string{base}, names...)
	return pathpkg.Join(parts...)
}

func windowsPowerShellArgScript(value, body string) string {
	encoded := base64.StdEncoding.EncodeToString([]byte(value))
	return fmt.Sprintf("$ErrorActionPreference='Stop';$value=[Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('%s'));%s", encoded, body)
}

func prepareRemoteUpgradeDir(ctx context.Context, client *MCPClient, remoteOS, dir string) error {
	if remoteOS == "windows" {
		_, err := execRemote(ctx, client, []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", windowsPowerShellArgScript(dir, "[IO.Directory]::CreateDirectory($value) | Out-Null")})
		return err
	}
	// 使用 0700 创建并收紧权限，防止公共 /tmp 下的暂存目录（含活协助码与日志）被同机其他用户遍历。
	if _, err := execRemote(ctx, client, []string{"mkdir", "-p", "-m", "0700", dir}); err != nil {
		return err
	}
	_, err := execRemote(ctx, client, []string{"chmod", "0700", dir})
	return err
}

// verifyRemoteBinarySHA256 在赋予执行权限前于远端复核落盘文件的 SHA256，防止本地缓存 TOCTOU 或远端落盘损坏。
func verifyRemoteBinarySHA256(ctx context.Context, client *MCPClient, remoteOS, remotePath, wantSHA string) error {
	want := strings.ToLower(strings.TrimSpace(wantSHA))
	if want == "" {
		return nil
	}
	var candidates [][]string
	if remoteOS == "windows" {
		script := windowsPowerShellArgScript(remotePath, "$sha=[Security.Cryptography.SHA256]::Create();$fs=[IO.File]::OpenRead($value);try{([BitConverter]::ToString($sha.ComputeHash($fs))-replace'-','').ToLowerInvariant()}finally{$fs.Dispose();$sha.Dispose()}")
		candidates = [][]string{{"powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", script}}
	} else {
		// 优先 sha256sum，兼容无 coreutils 的精简 Linux/macOS 环境回退 shasum / openssl。
		candidates = [][]string{
			{"sha256sum", "--", remotePath},
			{"shasum", "-a", "256", "--", remotePath},
			{"openssl", "dgst", "-sha256", "-r", "--", remotePath},
		}
	}
	var lastErr error
	for _, argv := range candidates {
		res, err := execRemote(ctx, client, argv)
		if err != nil {
			lastErr = err
			continue
		}
		fields := strings.Fields(strings.TrimSpace(res.Stdout))
		if len(fields) == 0 {
			lastErr = errors.New("远端 SHA256 输出为空")
			continue
		}
		// GNU sha256sum 在文件名含特殊字符/反斜杠时会在哈希前输出前导 `\`，先去除。
		got := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(fields[0]), "\\"))
		if got != want {
			return fmt.Errorf("远端二进制 SHA256 不一致（期望 %s，实际 %s）", want, got)
		}
		return nil
	}
	return fmt.Errorf("远端计算 SHA256 失败: %w", lastErr)
}

// removeRemoteUpgradeDir 递归删除远端升级暂存目录。仅在升级未 commit 时调用。
func removeRemoteUpgradeDir(ctx context.Context, client *MCPClient, remoteOS, dir string) error {
	if remoteOS == "windows" {
		_, err := execRemote(ctx, client, []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", windowsPowerShellArgScript(dir, "Remove-Item -LiteralPath $value -Recurse -Force -ErrorAction SilentlyContinue")})
		return err
	}
	_, err := execRemote(ctx, client, []string{"rm", "-rf", dir})
	return err
}

var buildVersionRE = regexp.MustCompile(`(?i)(?:^|\s)v?(\d+)\.(\d+)\.(\d+)(?:-(\d+)-g[0-9a-f]+)?(?:-dirty)?(?:\s|$)`)

type buildVersion struct {
	Major, Minor, Patch, Distance int
}

func parseBuildVersion(s string) (buildVersion, bool) {
	m := buildVersionRE.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return buildVersion{}, false
	}
	values := make([]int, 4)
	for i := range values {
		if m[i+1] != "" {
			values[i], _ = strconv.Atoi(m[i+1])
		}
	}
	return buildVersion{values[0], values[1], values[2], values[3]}, true
}

// candidateVersionLDFlagRE 取构建时 -ldflags 注入的 version.Version（见 scripts/build.sh）。
var candidateVersionLDFlagRE = regexp.MustCompile(`/internal/version\.Version=([^\s"']+)`)

// localCandidateVersion 不执行候选包，只读它嵌入的 Go 构建信息（ELF/PE 都能读）拿版本号。
// 读不到（非 Go 产物、未注入版本）返回空串，交给上传后远端 `--version` 判断。
func localCandidateVersion(path string) string {
	info, err := buildinfo.ReadFile(path)
	if err != nil {
		return ""
	}
	for _, setting := range info.Settings {
		if setting.Key != "-ldflags" {
			continue
		}
		if m := candidateVersionLDFlagRE.FindStringSubmatch(setting.Value); m != nil {
			return m[1]
		}
	}
	return ""
}

func writeUpgradeNotNeeded(w http.ResponseWriter, currentVersion, candidateVersion string) {
	writeJSON(w, http.StatusConflict, map[string]any{
		"ok": false, "not_needed": true,
		"error":           fmt.Sprintf("无需升级：远端 %s，候选包 %s", currentVersion, candidateVersion),
		"current_version": currentVersion, "candidate_version": candidateVersion,
	})
}

// upgradeTransportLost 判断错误是否意味着 old 通道已经断了。此时远端命令可能已经执行完、
// 只是回执没回来，不能按"命令失败、远端没变"处理。
func upgradeTransportLost(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "tunnel_lost") || strings.Contains(msg, "not_connected") || strings.Contains(msg, "peer_gone")
}

// windowsUpgradeRecoveryHint Windows 的 upgrade-stage 会先把原 exe 改名为备份，回滚却要靠
// help 经 old 通道下发；通道一断（例如 Defender 结束了 old share 并隔离文件），远端就停在
// "原文件不见了"的半途状态。没确认回滚成功时把现场和手动恢复办法告诉用户。
// codePath 非空表示通道已失联、stage 可能其实成功了：新 share 也许正在运行。
func windowsUpgradeRecoveryHint(probe remoteProcessProbe, backupPath, codePath string) string {
	hint := fmt.Sprintf("；远端原文件可能已被改名为 %s。若 %s 缺失或不是旧版，请在远端结束候选 share 进程（如有），"+
		"把 %s 改名移开，再把 %s 改回 %s", backupPath, probe.Exe, probe.Exe, backupPath, probe.Exe)
	if codePath != "" {
		hint += "；若新 share 其实已启动，它的协助码在 " + codePath
	}
	return hint + "。若进程或文件被 Windows Defender 拦截，请在“保护历史记录”中还原，并为该目录添加排除项"
}

func extractVersion(s string) string {
	m := buildVersionRE.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s), "remote-assist "))
	}
	return strings.TrimSpace(m[0])
}

func newerBuild(candidate, current string) (newer, known bool) {
	c, cok := parseBuildVersion(candidate)
	o, ook := parseBuildVersion(current)
	if !cok || !ook {
		return false, false
	}
	ca := []int{c.Major, c.Minor, c.Patch, c.Distance}
	oa := []int{o.Major, o.Minor, o.Patch, o.Distance}
	for i := range ca {
		if ca[i] != oa[i] {
			return ca[i] > oa[i], true
		}
	}
	return false, true
}

// upgradeStageParent 选升级目录的父级：未显式 --root（文件工具默认不受限）时放系统临时
// 目录，交给 OS 临时清理机制回收（new share 退出后老化），read_file 在无限制下仍可达；
// 显式 --root 时必须留在 StageRoot 内，否则握手期 read_file 够不到升级目录。
func upgradeStageParent(probe remoteProcessProbe) string {
	if !probe.RootExplicit && probe.TempDir != "" {
		return probe.TempDir
	}
	return probe.StageRoot
}

func randomUpgradeID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b)
}

func readRemoteText(ctx context.Context, client *MCPClient, remotePath string) (string, error) {
	var result struct {
		Text string `json:"text"`
	}
	if err := callRemoteJSON(ctx, client, "read_file", map[string]any{"path": remotePath, "length": 65536}, &result); err != nil {
		return "", err
	}
	if result.Text == "" {
		return "", errors.New("remote file is empty or not text")
	}
	return result.Text, nil
}

// writeRemoteFile 通过 write_file 工具把 data 写到远端 path（truncate + create）。
// content 以 []byte 传入，经 JSON 编成 base64，远端解码后原样落盘。用于回滚还原
// 宿主 code-file。
func writeRemoteFile(ctx context.Context, client *MCPClient, path string, data []byte) error {
	var result struct {
		BytesWritten int `json:"bytes_written"`
	}
	return callRemoteJSON(ctx, client, "write_file", map[string]any{
		"path": path, "content": data, "create": true,
	}, &result)
}

func waitForUpgradeFiles(ctx context.Context, client *MCPClient, codePath, pidPath string) (upgradeCodeFile, int, error) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	var lastErr error
	var observedPID int
	for {
		codeRaw, codeErr := readRemoteText(ctx, client, codePath)
		pidRaw, pidErr := readRemoteText(ctx, client, pidPath)
		if pidErr == nil {
			if pid, err := parseUpgradePID(pidRaw); err == nil {
				observedPID = pid
			}
		}
		if codeErr == nil && pidErr == nil {
			var code upgradeCodeFile
			if json.Unmarshal([]byte(codeRaw), &code) == nil && code.Code != "" && code.Server != "" && observedPID > 1 {
				return code, observedPID, nil
			}
			lastErr = errors.New("upgrade files are not complete yet")
		} else if codeErr != nil {
			lastErr = codeErr
		} else {
			lastErr = pidErr
		}
		select {
		case <-ctx.Done():
			return upgradeCodeFile{}, observedPID, fmt.Errorf("new share did not publish its code: %w (last error: %v)", ctx.Err(), lastErr)
		case <-ticker.C:
		}
	}
}

func parseUpgradePID(raw string) (int, error) {
	pid, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || pid <= 1 {
		return 0, fmt.Errorf("invalid upgrade PID %q", strings.TrimSpace(raw))
	}
	return pid, nil
}

func (s *Server) markConnectionLost(client *MCPClient) bool {
	s.mu.Lock()
	if s.client != client {
		s.mu.Unlock()
		return false
	}
	s.connected = false
	s.peerVersion = ""
	s.helpVersion = ""
	s.peerHost = ""
	s.effectiveSrv = ""
	s.sessionID = ""
	s.p2p = false
	s.p2pPath = ""
	s.protoVersion = ""
	s.datagram = false
	s.desktopReadOnly = false
	s.connectedAt = time.Time{}
	s.mu.Unlock()
	s.broadcast("event: lost\n")
	return true
}

// upgradeReconnectServer 是通道内升级后连 new share 用的 server 参数（written 是 new share 在 code 文件里写的地址）。
// 用户连 old 时是自动模式（服务器栏留空、GUI 也没设 REMOTE_RELAY_SERVER，help 子进程按节点列表找节点，spec 6.1）
// 就不带地址，仍按新码找节点：那样会先试这个节点的本机专用地址，written 是列表里的公开地址，这边不一定连得上。
// 其余情况照旧连 written（new share 在列表节点上时写的是列表里的地址，不是它的本机专用地址）。
func upgradeReconnectServer(oldServer, defaultServer, written string) string {
	if oldServer == "" && defaultServer == "" {
		return ""
	}
	return written
}

// upgradeRetryServer 是按 tried（upgradeReconnectServer 的结果）连 new share 失败（错误 err）后再试一次用的 server 参数，
// used 是这次再试实际连的地址（server 为空时 help 子进程按 defaultServer 连），ok 为 false 表示不再试。
// 显式模式下 new share 在列表节点上时写的是节点在列表里的公开地址（spec 6.7），这边不一定连得上——比如
// 这边只能经内网地址连那个节点；连 old 时用的地址这边刚连通过，new share 多半还在同一台 relay 上，就按它再试。
// 自动模式（tried 为空）、连 old 用的就是 tried（补上默认端口后比较）时不再试。只有连 relay 这一步网络不通
// （relayDialFailed）才再试：加入、握手阶段超时说明已经连到了写下的地址，等结果超时不知道卡在哪一步；
// 被 relay 封禁、协助码不对时换地址也没用，多连一次还会让 relay 多记一次失败。
func upgradeRetryServer(oldServer, defaultServer, tried string, err error) (server, used string, ok bool) {
	if tried == "" || err == nil || !relayDialFailed(err) {
		return "", "", false
	}
	used = oldServer
	if used == "" {
		used = defaultServer // 服务器栏留空、GUI 设了 REMOTE_RELAY_SERVER：help 子进程按它连
	}
	if used == "" || sameServerAddr(used, tried) {
		return "", "", false
	}
	return oldServer, used, true
}

// relayDialFailed 判断 help 的 connect 是不是在连 relay 这一步网络不通：连不上、被拒、超时、找不到主机。
// help 把这一步的失败写成 relay connect failed（client.HelpMCPBootstrap），之后各步各有前缀。错误经 MCP 传来时
// 只剩文本，只能按文本里的网络错误字样判断。证书、TLS 的错误也带这个前缀，但不算：那是连到了写下的地址、
// 对方出示的证书不对（可能是中间人），换地址连上会把这个警告盖过去；地址是用户写的，可能碰巧带网络错误的字样，
// 所以先排除证书、TLS 的字样。连上后被断开（EOF、被重置）也不算：说明那边有东西在听。
func relayDialFailed(err error) bool {
	low := strings.ToLower(err.Error())
	if !strings.Contains(low, "relay connect failed") {
		return false
	}
	for _, s := range []string{"certificate", "证书", "x509", "tls"} {
		if strings.Contains(low, s) {
			return false
		}
	}
	for _, s := range []string{"refused", "timeout", "timed out", "deadline exceeded", "no such host", "unreachable"} {
		if strings.Contains(low, s) {
			return true
		}
	}
	return false
}

func connectToolArgs(code, server string, noAuth bool, minProto string) map[string]any {
	args := map[string]any{}
	if noAuth {
		args["no_auth"] = true
	} else {
		args["code"] = code
	}
	if server != "" {
		args["server"] = server
	}
	if minProto != "" {
		args["min_proto"] = minProto
	}
	return args
}

func reconnectPeer(ctx context.Context, client *MCPClient, code, server string, noAuth bool, minProto string) (connectMetadata, error) {
	raw, err := client.CallTool(ctx, "connect", connectToolArgs(code, server, noAuth, minProto))
	if err != nil {
		return connectMetadata{}, err
	}
	return decodeConnectMetadata(raw)
}

func (s *Server) upgradeProgress(message string) {
	message = strings.ReplaceAll(strings.ReplaceAll(message, "\r", " "), "\n", " ")
	s.AppendLog("upgrade", message)
	s.broadcast("event: upgrade-progress\ndata: " + message + "\n")
}

func (s *Server) snapshotUpgradeConn(w http.ResponseWriter) (
	client *MCPClient, oldCode, oldServer string, oldNoAuth bool, oldMinProto, peerVersion, peerHost, effectiveServer, defaultServer string, ok bool,
) {
	s.mu.Lock()
	client = s.client
	connected := s.connected
	oldCode, oldServer, oldNoAuth, oldMinProto = s.lastCode, s.lastServer, s.lastNoAuth, s.lastMinProto
	peerVersion, peerHost, effectiveServer = s.peerVersion, s.peerHost, s.effectiveSrv
	defaultServer = s.defaultServer
	if s.lastIgnoreDefault {
		defaultServer = ""
	}
	if effectiveServer == "" {
		if oldServer != "" {
			effectiveServer = oldServer
		} else {
			effectiveServer = defaultServer
		}
	}
	s.mu.Unlock()
	if !connected || client == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "当前未连接 share"})
		return nil, "", "", false, "", "", "", "", "", false
	}
	if oldNoAuth {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "standalone/no-auth 暂不支持通道内升级"})
		return nil, "", "", false, "", "", "", "", "", false
	}
	return client, oldCode, oldServer, oldNoAuth, oldMinProto, peerVersion, peerHost, effectiveServer, defaultServer, true
}

func (s *Server) rejectWhileUpgrading(w http.ResponseWriter) bool {
	if !s.upgrading.Load() {
		return false
	}
	writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "share 正在升级，请等待当前操作完成"})
	return true
}

func (s *Server) handleUpgrade(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.upgradeMu.TryLock() {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "另一个升级任务正在运行"})
		return
	}
	defer s.upgradeMu.Unlock()
	if !s.upgrading.CompareAndSwap(false, true) {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "另一个升级任务正在运行"})
		return
	}
	defer s.upgrading.Store(false)

	client, oldCode, oldServer, oldNoAuth, oldMinProto, peerVersion, peerHost, effectiveServer, defaultServer, ok := s.snapshotUpgradeConn(w)
	if !ok {
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxUpgradeBinarySize)
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "读取升级包失败: " + err.Error()})
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	upload, header, err := r.FormFile("binary")
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请选择升级二进制"})
		return
	}
	defer upload.Close()
	local, err := os.CreateTemp("", "remote-assist-upgrade-*")
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	localPath := local.Name()
	defer os.Remove(localPath)
	if _, err := io.Copy(local, upload); err != nil {
		local.Close()
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "保存升级包失败: " + err.Error()})
		return
	}
	if err := local.Close(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	// 用户已明确确认升级后让事务独立完成；浏览器刷新/关闭不能把流程截断在已切 new、
	// 尚未替换或回滚的中间状态。
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	s.upgradeProgress("正在探测 old share")
	probe, err := probeRemoteShare(ctx, client, peerVersion, peerHost)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	s.executeProbedUpgrade(ctx, w, client, localPath, header.Filename, probe, oldCode, oldServer, oldNoAuth, oldMinProto, effectiveServer, defaultServer, "")
}

func (s *Server) executeProbedUpgrade(ctx context.Context, w http.ResponseWriter, client *MCPClient,
	localPath, filename string, probe remoteProcessProbe,
	oldCode, oldServer string, oldNoAuth bool, oldMinProto, effectiveServer, defaultServer, verifiedSHA string) {
	// 服务监管的 share 不能走 make-before-break：服务看到子进程退出会再拉起一个，
	// 升级器自己起的候选会与它并存（正是多进程的来源）。改走「过渡 share 接管通道 →
	// 换文件 → 结束旧子进程（监管拉起新版）→ 读回协助码」。这一段在探测之后立刻分流，
	// 后续的上传/版本校验在两边共用。
	//
	// 新版本的服务安装会在 share 命令行写 --service-managed；旧版本没有，靠父进程是不是
	// `service run` 兜底识别（仅 Windows，见 probeServiceAncestor）。
	// 服务名不能按 share 自己的 argv 推：`service run --name X --` 在父进程的命令行里，
	// 自定义 --name 的安装会因此得到错误的默认名。Windows 从进程树取，Linux 从 cgroup
	// 的 systemd unit 取。
	managed := upgradeflags.ServiceManaged(probe.Argv)
	svcName := ""
	// 没有 code-file 的 share 即使由服务监管也无法走服务升级（读不回新码），探测只是白跑
	// 一次 PowerShell，跳过。
	if probe.OS == "windows" && (managed || upgradeflags.HostCodeFile(probe.Argv) != "") {
		if ok, name, probeErr := probeServiceAncestor(ctx, client, probe); probeErr == nil {
			managed = managed || ok
			svcName = name
		}
	} else if probe.OS == "linux" && managed {
		if name, probeErr := probeLinuxServiceUnit(ctx, client); probeErr == nil {
			svcName = name
		}
	}
	if svc := detectServiceIdentityFlag(probe, managed); svc != nil {
		if svcName != "" {
			svc.Name = svcName
		}
		s.handleServiceUpgrade(ctx, w, client, localPath, filename, probe, svc, oldCode, oldServer, oldNoAuth, oldMinProto, effectiveServer, defaultServer, verifiedSHA)
		return
	}
	packageArch, err := inspectUpgradeBinary(localPath, probe.OS)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if packageArch != probe.Arch {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": fmt.Sprintf("升级包架构为 %s/%s，远端为 %s/%s", probe.OS, packageArch, probe.OS, probe.Arch)})
		return
	}
	// 上传前先在本地比一次版本：误选旧包时不必白传一遍（弱网下 10 MiB 要传十分钟）。
	// 读到的只是 ldflags 注入值，上传后远端 `--version` 的校验仍是最终依据。
	if localVersion := localCandidateVersion(localPath); localVersion != "" {
		if newer, known := newerBuild(localVersion, probe.Version); known && !newer {
			writeUpgradeNotNeeded(w, probe.Version, localVersion)
			return
		}
	}

	// 兼容 old 的 --code-file：升级后 new share 会继续写它（upgradedShareArgs 透传
	// --code-file-mirror），但升级失败回滚时 new share 已把原路径写成了它那份即将失效的
	// 协助码。这里升级前 best-effort 快照原文件；仅当读得到（== 也能写回还原）才启用还原。
	// 快照/还原走 sandbox 化的 read_file/write_file，故只在原路径处于 old share 可达范围
	// （默认无 --root 时恒可达）时生效。链式升级时 HostCodeFile 取 mirror（真宿主路径）。
	originalCodeFile := upgradeflags.HostCodeFile(probe.Argv)
	var codeFileSnapshot []byte
	snapshotOK := false
	if originalCodeFile != "" {
		if snap, err := readRemoteText(ctx, client, originalCodeFile); err == nil {
			codeFileSnapshot = []byte(snap)
			snapshotOK = true
		} else {
			s.upgradeProgress("原 --code-file 不可读，回滚将不还原该路径: " + err.Error())
		}
	}
	staged := false
	committed := false
	defer func() {
		if committed || !staged || !snapshotOK {
			return
		}
		// 回滚：把宿主 code-file 还原为升级前内容，避免残留失效的新码。请求 ctx 可能已随
		// 响应结束，用独立后台 ctx；回连 old 由各回滚分支负责，这里只 best-effort 写回。
		restoreCtx, restoreCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer restoreCancel()
		if err := writeRemoteFile(restoreCtx, client, originalCodeFile, codeFileSnapshot); err != nil {
			s.upgradeProgress("回滚后还原原 --code-file 失败: " + err.Error())
		}
	}()

	id := randomUpgradeID()
	upgradeDir := remoteJoin(probe.OS, upgradeStageParent(probe), ".remote-assist-upgrade-"+id)
	binaryName := "remote-assist-new"
	if probe.OS == "windows" {
		binaryName += ".exe"
	}
	remoteBinary := remoteJoin(probe.OS, upgradeDir, binaryName)
	codePath := remoteJoin(probe.OS, upgradeDir, "code.json")
	pidPath := remoteJoin(probe.OS, upgradeDir, "new.pid")
	logPath := remoteJoin(probe.OS, upgradeDir, "new.log")
	homePath := remoteJoin(probe.OS, upgradeDir, "home")
	backupPath := probe.Exe + ".old-" + id
	failedPath := probe.Exe + ".failed-" + id
	if err := prepareRemoteUpgradeDir(ctx, client, probe.OS, upgradeDir); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "创建远端升级目录失败: " + err.Error()})
		return
	}
	defer func() {
		// 升级没走到 commit 就返回时，把暂存目录收掉。此前所有失败路径都直接 return，
		// 目录连同整个候选二进制永久留在远端的临时目录里，只能等 OS 老化清理——而
		// "候选包版本不够新"（409）这条最常见的路径恰好排在上传之后，误传一次同版本包
		// 就留一份完整二进制。注意版本校验本身没法提到上传之前：它要在远端跑
		// `<candidate> --version`，二进制必须先落到对端。
		//
		// best-effort：请求 ctx 可能已随响应结束，用独立后台 ctx；失败只提示不影响结论。
		// 各回滚分支已先 kill 掉 new share，此时目录里不再有活进程持有的文件。
		if committed {
			return
		}
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cleanCancel()
		if err := removeRemoteUpgradeDir(cleanCtx, client, probe.OS, upgradeDir); err != nil {
			s.upgradeProgress("清理远端升级暂存目录失败（可手动删除 " + upgradeDir + "）: " + err.Error())
		}
	}()
	var localSize int64
	if st, statErr := os.Stat(localPath); statErr == nil {
		localSize = st.Size()
	}
	s.AppendLog("upgrade", fmt.Sprintf("开始分块上传 %s（%.1f MiB）到 %s", filename, float64(localSize)/(1<<20), remoteBinary))
	s.upgradeMeter("upload", 0, 0, localSize, "正在分块上传 "+filename)
	s.beginUpgradeUploadTrack(remoteBinary, filename, localSize)
	var transfer struct {
		Bytes int64 `json:"bytes"`
	}
	uploadErr := callRemoteJSON(ctx, client, "upload_file", map[string]any{"local_path": localPath, "remote_path": remoteBinary}, &transfer)
	s.endUpgradeUploadTrack()
	if uploadErr != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "上传升级包失败，old 通道仍保留: " + uploadErr.Error()})
		return
	}
	s.AppendLog("upgrade", fmt.Sprintf("上传完成 %s（%d 字节）", filename, transfer.Bytes))
	s.upgradeMeter("stage", 100, localSize, localSize, "上传完成，正在校验远端二进制")
	if verifiedSHA != "" {
		if err := verifyRemoteBinarySHA256(ctx, client, probe.OS, remoteBinary, verifiedSHA); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "远端升级包完整性校验失败，old 通道仍保留: " + err.Error()})
			return
		}
	}
	if probe.OS == "linux" {
		if _, err := execRemote(ctx, client, []string{"chmod", "0755", remoteBinary}); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": "设置升级包执行权限失败: " + err.Error()})
			return
		}
	}
	versionResult, err := execRemote(ctx, client, []string{remoteBinary, "--version"})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "候选二进制无法在远端运行: " + err.Error()})
		return
	}
	candidateVersion := extractVersion(versionResult.Stdout)
	if candidateVersion == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "无法读取候选二进制版本"})
		return
	}
	if newer, known := newerBuild(candidateVersion, probe.Version); known && !newer {
		writeUpgradeNotNeeded(w, probe.Version, candidateVersion)
		return
	}

	s.upgradeProgress("正在启动隔离的新 share")
	stageArgs := []string{remoteBinary, "upgrade-stage",
		"--old-pid", strconv.Itoa(probe.PID), "--home", homePath, "--code-file", codePath,
		"--pid-file", pidPath, "--log-file", logPath, "--server", effectiveServer}
	if probe.OS == "windows" {
		stageArgs = append(stageArgs, "--target", probe.Exe, "--backup", backupPath, "--cwd", probe.CWD, "--")
		stageArgs = append(stageArgs, probe.Argv...)
	}
	// stage 要拷贝整个 exe、改名再起进程，实时扫描一慢就会超过默认 30 秒；超时被杀的 stage
	// 来不及跑自己的 defer 还原，原 exe 会停在备份名上。
	if _, err := execRemoteTimeout(ctx, client, stageArgs, 120000); err != nil {
		msg := "启动新 share 失败，old 通道仍保留: " + err.Error()
		switch {
		case upgradeTransportLost(err):
			// stage 可能已在远端执行（Windows 下已把原 exe 改名），只是回执没回来。
			msg = "启动新 share 时与 old 通道失联，远端状态未知: " + err.Error()
			if probe.OS == "windows" {
				msg += windowsUpgradeRecoveryHint(probe, backupPath, codePath)
			}
			s.markConnectionLost(client)
		case probe.OS == "windows":
			// 超时、panic 或 stage 自己还原失败时原 exe 可能仍在备份名上。通道还在，就先按
			// 回滚收拾一遍：备份不存在时它什么都不做，所以对干净失败的 stage 也无害。
			if rollbackErr := rollbackWindowsUpgrade(ctx, client, remoteBinary, probe, 0, pidPath, backupPath, failedPath); rollbackErr != nil {
				msg += "；恢复旧文件失败: " + rollbackErr.Error() + windowsUpgradeRecoveryHint(probe, backupPath, "")
				if upgradeTransportLost(rollbackErr) {
					s.markConnectionLost(client)
				}
			} else if strings.Contains(err.Error(), "deadline_exceeded") {
				// 被杀的 stage 可能已起了 new share 却没来得及写 pid 文件，回滚找不到它。
				msg += "；原文件已恢复，但远端可能残留一个候选 share 进程（" + remoteBinary + "），如有请手动结束"
			}
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": msg})
		return
	}
	staged = true // new share 已起，可能已写过 mirror；此后任何非 commit 返回都触发 defer 还原
	pollCtx, pollCancel := context.WithTimeout(ctx, 45*time.Second)
	newCode, newPID, err := waitForUpgradeFiles(pollCtx, client, codePath, pidPath)
	pollCancel()
	if err != nil {
		msg := err.Error() + "；old 通道仍保留，可查看 " + logPath
		if probe.OS == "windows" {
			if rollbackErr := rollbackWindowsUpgrade(ctx, client, remoteBinary, probe, newPID, pidPath, backupPath, failedPath); rollbackErr != nil {
				hintCode := ""
				if upgradeTransportLost(rollbackErr) {
					msg = err.Error() + "；old 通道已失联，可在远端查看 " + logPath
					hintCode = codePath
					s.markConnectionLost(client)
				}
				msg += "；恢复旧文件失败: " + rollbackErr.Error() + windowsUpgradeRecoveryHint(probe, backupPath, hintCode)
			}
		} else if newPID > 1 {
			if _, stopErr := execRemote(ctx, client, []string{"kill", "-TERM", strconv.Itoa(newPID)}); stopErr != nil {
				msg += "；终止候选 share 失败: " + stopErr.Error()
			}
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": msg})
		return
	}

	s.upgradeProgress("新 share 已就绪，正在切换通道")
	// 新 share 就是本次刚装上的当前版本，按默认下限（不降级）连；回连 old 才沿用原来的放宽——
	// 被升级的 old 很可能正是靠「兼容旧版」才连上的 0.0.x。
	// 自动模式下按新码找节点，不带 new share 写的地址（见 upgradeReconnectServer）；显式模式连不上它写的地址时
	// 按连 old 用的地址再试一次（见 upgradeRetryServer）。
	newServer := upgradeReconnectServer(oldServer, defaultServer, newCode.Server)
	newMeta, err := reconnectPeer(ctx, client, newCode.Code, newServer, false, "")
	if retry, used, ok := upgradeRetryServer(oldServer, defaultServer, newServer, err); ok {
		// 再试成功时第一次的错误只出现在这条提示里，要写全。
		s.upgradeProgress("连不上新 share 写下的地址 " + newServer + "（" + err.Error() + "），改用连 old 时的地址 " + used + " 再试")
		meta, retryErr := reconnectPeer(ctx, client, newCode.Code, retry, false, "")
		if retryErr == nil {
			newMeta, err, newServer = meta, nil, retry
		} else {
			err = fmt.Errorf("%w；改用连 old 时的地址 %s 再试也失败: %v", err, used, retryErr)
		}
	}
	if err != nil {
		rollbackCtx, rollbackCancel := context.WithTimeout(context.Background(), 45*time.Second)
		_, reconnectErr := reconnectPeer(rollbackCtx, client, oldCode, oldServer, oldNoAuth, oldMinProto)
		var cleanupErr error
		if reconnectErr == nil {
			if probe.OS == "windows" {
				cleanupErr = rollbackWindowsUpgrade(rollbackCtx, client, remoteBinary, probe, newPID, pidPath, backupPath, failedPath)
			} else {
				_, cleanupErr = execRemote(rollbackCtx, client, []string{"kill", "-TERM", strconv.Itoa(newPID)})
			}
		}
		rollbackCancel()
		msg := "连接新 share 失败，已保留 old share: " + err.Error()
		if reconnectErr != nil {
			msg += "；自动回连 old 也失败: " + reconnectErr.Error()
			s.markConnectionLost(client)
		} else if cleanupErr != nil {
			msg += "；清理候选 share 失败: " + cleanupErr.Error()
		}
		if probe.OS == "windows" && (reconnectErr != nil || cleanupErr != nil) {
			msg += windowsUpgradeRecoveryHint(probe, backupPath, "")
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": msg})
		return
	}
	if newMeta.PeerVersion != "" && extractVersion(newMeta.PeerVersion) != extractVersion(candidateVersion) {
		var reconnectErr, cleanupErr error
		if probe.OS == "windows" {
			_, reconnectErr = reconnectPeer(ctx, client, oldCode, oldServer, oldNoAuth, oldMinProto)
			if reconnectErr == nil {
				cleanupErr = rollbackWindowsUpgrade(ctx, client, remoteBinary, probe, newPID, pidPath, backupPath, failedPath)
			}
		} else {
			_, _ = execRemote(ctx, client, []string{"kill", "-TERM", strconv.Itoa(newPID)})
			_, reconnectErr = reconnectPeer(ctx, client, oldCode, oldServer, oldNoAuth, oldMinProto)
		}
		msg := fmt.Sprintf("新通道版本校验失败：期望 %s，实际 %s", candidateVersion, newMeta.PeerVersion)
		if reconnectErr != nil {
			msg += "；自动回连 old 失败: " + reconnectErr.Error()
			s.markConnectionLost(client)
		} else if cleanupErr != nil {
			msg += "；恢复旧文件失败: " + cleanupErr.Error()
		}
		if probe.OS == "windows" && (reconnectErr != nil || cleanupErr != nil) {
			msg += windowsUpgradeRecoveryHint(probe, backupPath, "")
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": msg})
		return
	}

	var killErr error
	if probe.OS == "windows" {
		s.upgradeProgress("新通道验证成功，正在通知 old 优雅退出并清理旧文件")
		// 用已安装到原路径的 probe.Exe 执行 commit（不占用暂存目录里的 remoteBinary），
		// 传 --target 与 --backup 供映像路径校验防 PID 复用误杀，通知 old 优雅退出后秒删备份与暂存目录。
		_, killErr = execRemote(ctx, client, []string{probe.Exe, "upgrade-finalize", "--action", "commit",
			"--old-pid", strconv.Itoa(probe.PID), "--target", probe.Exe, "--backup", backupPath, "--cleanup-dir", upgradeDir})
	} else {
		s.upgradeProgress("新通道验证成功，正在原子替换原文件")
		if _, err := execRemote(ctx, client, []string{remoteBinary, "upgrade-finalize", "--source", remoteBinary, "--target", probe.Exe}); err != nil {
			_, _ = execRemote(ctx, client, []string{"kill", "-TERM", strconv.Itoa(newPID)})
			_, reconnectErr := reconnectPeer(ctx, client, oldCode, oldServer, oldNoAuth, oldMinProto)
			msg := "替换原文件失败，old 尚未终止: " + err.Error()
			if reconnectErr != nil {
				msg += "；自动回连 old 失败: " + reconnectErr.Error()
				s.markConnectionLost(client)
			}
			writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": msg})
			return
		}
		_, killErr = execRemote(ctx, client, []string{"kill", "-TERM", strconv.Itoa(probe.PID)})
		// Linux 允许删除已打开的日志文件，提交后直接清净升级暂存目录。
		_ = removeRemoteUpgradeDir(ctx, client, probe.OS, upgradeDir)
	}
	committed = true // new share 已接管、原文件已替换/old 已终止，不再回滚，跳过 defer 还原
	s.mu.Lock()
	if s.client == client {
		s.connected = true
		s.recordConnectMetadata(mustJSON(newMeta), newCode.Code, newServer, false, "")
	}
	s.mu.Unlock()
	s.upgrading.Store(false) // 先开放普通 API，随后 connected 事件触发的 loadDrives 才能成功。
	s.broadcast("event: connected\n")
	s.upgradeMeter("done", 100, 0, 0, "升级完成")
	s.AppendLog("upgrade", fmt.Sprintf("升级完成：%s → %s", probe.Version, candidateVersion))
	result := map[string]any{
		"ok": true, "current_version": probe.Version, "new_version": candidateVersion,
		"peer_version": newMeta.PeerVersion, "replaced_path": probe.Exe,
	}
	if verifiedSHA != "" {
		result["sha256"] = verifiedSHA
	}
	if killErr != nil {
		result["warning"] = "新通道已接管且文件已替换，但终止 old PID 失败: " + killErr.Error()
		if probe.OS == "windows" {
			result["warning"] = result["warning"].(string) + "；旧文件备份 " + backupPath + " 可能未删除，确认 old 已退出后可手动删除"
		}
	}
	writeJSON(w, http.StatusOK, result)
}

func rollbackWindowsUpgrade(ctx context.Context, client *MCPClient, helper string, probe remoteProcessProbe, newPID int, pidFile, backup, failed string) error {
	args := []string{helper, "upgrade-finalize", "--action", "rollback", "--old-pid", strconv.Itoa(probe.PID),
		"--new-pid", strconv.Itoa(newPID), "--pid-file", pidFile, "--target", probe.Exe, "--backup", backup, "--failed", failed}
	_, err := execRemote(ctx, client, args)
	return err
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}
