//go:build linux

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/remote-assist/tool/internal/selfupdate"
)

// Linux systemd 服务模式：与 Windows 版 service 子命令语义对齐
// （install/uninstall/start/stop/status），unit 写 /etc/systemd/system/<name>.service。
// install 以 root（sudo）运行；服务进程以活跃图形会话的用户运行，
// 这样才能连上 Wayland/X 合成器并持有 uinput 权限。

func runServiceCommand(args []string) error {
	if len(args) == 0 {
		printServiceUsage()
		return errors.New("missing service subcommand")
	}
	switch args[0] {
	case "install":
		return runServiceInstall(args[1:])
	case "uninstall":
		return runServiceUninstall(args[1:])
	case "start":
		return runServiceStart(args[1:])
	case "stop":
		return runServiceStop(args[1:])
	case "status":
		return runServiceStatus(args[1:])
	case "run":
		return errors.New("`service run` 仅由 Windows 服务管理器使用；Linux 上 systemd 直接运行 share，无需该子命令")
	case "-h", "--help", "help":
		printServiceUsage()
		return nil
	default:
		printServiceUsage()
		return fmt.Errorf("unknown service subcommand: %s", args[0])
	}
}

func printServiceUsage() {
	fmt.Println(`Linux systemd 服务模式（开机自启的后台协助端）：

  remote service install [options] [-- <share 额外参数>]
      安装并启动 systemd 服务（写 /etc/systemd/system/<name>.service，需 sudo）
      --name string        unit 名（默认 remote-assist，即 remote-assist.service）
      --user string        服务运行用户（默认自动探测活跃图形会话用户）
      --server string      中转服务地址（可选，留空走默认节点列表）
      --enable-desktop     启用远程桌面（默认 true）
      --code-file string   协助码文件路径（默认 <运行用户家目录>/.remote_assist/assist_code.json）
      --log-file string    share 日志路径（默认 <运行用户家目录>/.remote_assist/share.log）
      --self-update string 自升级档位 off/stage/auto（默认 auto：服务长期无人值守，空闲时自行升级）
      --no-start           仅安装不立即启动

  remote service uninstall [--name remote-assist]
      停止并卸载服务（需 sudo）

  remote service start | stop | status [--name remote-assist]
      启动、停止或查看服务与当前协助码`)
}

// systemctl 执行 systemctl 子命令；stdout/stderr 直接透传终端。
func systemctl(subcommand string, args ...string) error {
	cmd := exec.Command("systemctl", append([]string{subcommand}, args...)...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// systemctlWithStderr 执行 systemctl：stdout 直接透传，stderr 同时留一份，
// 失败提示要判断 systemctl 究竟报了什么。
func systemctlWithStderr(subcommand string, args ...string) (string, error) {
	var buf strings.Builder
	cmd := exec.Command("systemctl", append([]string{subcommand}, args...)...)
	// 固定 C locale：只有这样才能可靠识别 "Access denied"。systemctl 的错误文本
	// 经 gettext 本地化，中文环境下是「权限不够」之类，按英文匹配会漏报。
	// 先剔除继承来的 LC_ALL/LANG：go 的 dedupEnv 在 Linux 上保留**最后**一次出现的
	// 键，但 glibc getenv 取第一个，重复项会让强设不生效。
	cmd.Env = withCLocale(os.Environ())
	cmd.Stdout = os.Stdout
	cmd.Stderr = io.MultiWriter(os.Stderr, &buf)
	err := cmd.Run()
	return buf.String(), err
}

// withCLocale 返回把 LC_ALL/LANG 固定为 C 的环境变量列表，其余变量保持不变。
func withCLocale(env []string) []string {
	out := make([]string, 0, len(env)+2)
	for _, kv := range env {
		if strings.HasPrefix(kv, "LC_ALL=") || strings.HasPrefix(kv, "LANG=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "LC_ALL=C", "LANG=C")
}

// permissionHint 只在 systemctl 明确报权限问题时补一句 sudo 提示。unit 不存在、
// 名字打错、服务自身启动失败都不是 sudo 能解决的，给了反而误导。
func permissionHint(sub, stderrText string) string {
	if os.Geteuid() == 0 {
		return ""
	}
	lower := strings.ToLower(stderrText)
	// systemctl 已按 LC_ALL=C 运行，命中英文即可；中文 marker 兼容 polkit 自己
	// 本地化的提示（polkit 不在 systemctl 进程里，不受 LC_ALL 影响）。
	// 不匹配裸 "polkit"：任何提到它的失败都会被引向 sudo，而多数与权限无关。
	for _, marker := range []string{
		"access denied", "permission denied", "not authorized",
		"interactive authentication required", "authentication is required",
		"权限不足", "权限不够", "需要认证", "需要授权", "需要 root",
	} {
		if strings.Contains(lower, marker) {
			return fmt.Sprintf("（系统级服务需要 root 权限，请用 sudo remote service %s 重试）", sub)
		}
	}
	return ""
}

func unitFilePath(name string) string {
	return "/etc/systemd/system/" + name + ".service"
}

func requireRoot(op string) error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("权限不足：%s 需要写系统目录，请用 sudo 执行 `sudo remote service %s`", op, op)
	}
	return nil
}

// detectServiceUser 决定服务运行用户：--user 显式指定优先；否则解析活跃图形会话；
// 再回退 SUDO_USER（sudo 安装时的真实用户）。全都没有时返回错误要求显式指定。
func detectServiceUser(flagVal string) (string, error) {
	if strings.TrimSpace(flagVal) != "" {
		return strings.TrimSpace(flagVal), nil
	}
	if out, err := exec.Command("loginctl", "list-sessions", "--no-legend").Output(); err == nil {
		if u := detectGraphicalUserFromSessions(string(out)); u != "" {
			return u, nil
		}
	}
	if u := strings.TrimSpace(os.Getenv("SUDO_USER")); u != "" && u != "root" {
		return u, nil
	}
	return "", errors.New("找不到活跃的图形会话用户；请用 --user <用户名> 显式指定运行服务的用户")
}

// detectUserEnv 探测服务用户 uid/gid/附加组/主目录，以及桌面会话需要注入的环境变量。
func detectUserEnv(userName string) (uid, gid int, gids []int, home string, env [][2]string, err error) {
	u, err := user.Lookup(userName)
	if err != nil {
		return 0, 0, nil, "", nil, fmt.Errorf("lookup user %s: %w", userName, err)
	}
	uid, err = strconv.Atoi(u.Uid)
	if err != nil {
		return 0, 0, nil, "", nil, fmt.Errorf("uid of %s: %w", userName, err)
	}
	gid, err = strconv.Atoi(u.Gid)
	if err != nil {
		return 0, 0, nil, "", nil, fmt.Errorf("gid of %s: %w", userName, err)
	}
	gids = groupIDsOf(u, gid)
	home = u.HomeDir

	runDir := filepath.Join("/run/user", u.Uid)
	env = append(env, [2]string{"XDG_RUNTIME_DIR", runDir})
	if sock := detectWaylandSocket(runDir); sock != "" {
		env = append(env, [2]string{"WAYLAND_DISPLAY", sock})
	} else if auth := filepath.Join(home, ".Xauthority"); xauthorityUsable(auth) {
		// X11 会话兜底：share 端 DISPLAY 为空时会自己尝试 :0。
		env = append(env, [2]string{"XAUTHORITY", auth})
	}
	return uid, gid, gids, home, env, nil
}

// groupIDsOf 返回用户的附加组 gid（含主组）：systemd 设置 User= 时默认 initgroups()，
// 判断目录权限必须带上附加组，否则会把「靠附加组拿到的写权限」误判成没有。
// 取不到附加组时退回只有主组——最坏结果是保守关闭自升级并打印原因，不会留下坏开关。
func groupIDsOf(u *user.User, primaryGID int) []int {
	gids := []int{primaryGID}
	ids, err := u.GroupIds()
	if err != nil {
		return gids
	}
	for _, id := range ids {
		g, err := strconv.Atoi(id)
		if err != nil || g == primaryGID {
			continue
		}
		gids = append(gids, g)
	}
	return gids
}

// detectWaylandSocket 在 /run/user/<uid> 下挑 Wayland socket（root 可读该目录），
// 选择逻辑见 pickWaylandSocketFrom（与 share 端优先级一致）。
func detectWaylandSocket(runDir string) string {
	des, err := os.ReadDir(runDir)
	if err != nil {
		return ""
	}
	names := make([]string, 0, len(des))
	for _, de := range des {
		fi, err := de.Info()
		if err != nil || fi.Mode()&os.ModeSocket == 0 {
			continue
		}
		names = append(names, de.Name())
	}
	return pickWaylandSocketFrom(names)
}

func xauthorityUsable(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir() && fi.Size() > 0
}

// prepareDataDirs 创建协助码与日志目录并交给服务用户（否则 root 建的目录
// 服务用户写不进去）。--log-file 的 off/auto 是 share 端特殊值（不写日志/临时目录），
// 不是路径，跳过（大小写不敏感，与 logfile.Open 一致）。
func prepareDataDirs(codeFile, logFile string, uid, gid int) error {
	for _, p := range []string{codeFile, logFile} {
		if strings.TrimSpace(p) == "" || isLogFileSpecialValue(p) {
			continue
		}
		dir := filepath.Dir(p)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create data dir %s: %w", dir, err)
		}
		if err := os.Chown(dir, uid, gid); err != nil {
			return fmt.Errorf("chown %s: %w", dir, err)
		}
	}
	return nil
}

// serviceUserCanReplaceExe 判断服务用户能否替换 exe：自升级要先把旧 exe 改名成备份，
// 再往原路径写候选、最后删备份——三步都只改目录项，所以**只看所在目录**（写位 + 搜索位，
// 搜索位缺了连路径都解析不了），不看文件本身的权限位。exe 归 root 但目录归用户可写时，
// replace 照样成功。
//
// 用服务用户的真实身份去探，而不是当前安装者：install 通常以 root 运行，root 永远
// 可写，按安装者判断会得出错误的「可以」。
func serviceUserCanReplaceExe(exe string, uid int, gids []int) (bool, string) {
	dir := filepath.Dir(exe)
	if err := permissionForUID(dir, uid, gids, 0o2|0o1); err != nil {
		return false, fmt.Sprintf("服务用户对可执行文件所在目录没有%s权限：%v", permName(0o2|0o1), err)
	}
	// 目录带粘滞位（如 1777）时，只有文件属主和目录属主能改名/删除目录项：目录「可写」
	// 在这里并不代表能替换 root 装的 exe。root 不受粘滞位约束（uid==0 由内核直接放行），
	// 所以只有普通服务用户才需要再判一次。
	if uid != 0 && dirHasStickyBit(dir) {
		owner, ok := entryOwnerUID(exe)
		if ok && owner != uint32(uid) && !dirOwnedBy(dir, uid, gids) {
			return false, fmt.Sprintf("%s 带粘滞位且 %s 与目录都不属于服务用户 %d（非属主无法改名/删除目录里的文件）", dir, filepath.Base(exe), uid)
		}
	}
	return true, ""
}

// reinstallService 移除已存在的同名 unit（stop + disable + 删文件），确保参数最新。
func reinstallService(name string) {
	unit := unitFilePath(name)
	if _, err := os.Stat(unit); err != nil {
		return
	}
	_ = systemctl("stop", name+".service")
	_ = systemctl("disable", name+".service")
	_ = os.Remove(unit)
	_ = systemctl("daemon-reload")
}

func runServiceInstall(args []string) error {
	if err := requireRoot("install"); err != nil {
		return err
	}
	fs := flag.NewFlagSet("service install", flag.ContinueOnError)
	svcName := fs.String("name", defaultLinuxServiceName, "systemd unit name")
	userFlag := fs.String("user", "", "User to run the service as (default: active graphical session user)")
	server := fs.String("server", "", "Relay server address")
	enableDesktop := fs.Bool("enable-desktop", true, "Enable remote desktop")
	// 默认路径留空，探测到「服务运行用户」的家目录后再填——sudo 场景下安装者
	// 是 root（或管理员的 HOME），协助码默认路径绝不能落到服务用户进不去的位置。
	codeFile := fs.String("code-file", "", "Assist code file path (default: <user home>/.remote_assist/assist_code.json)")
	logFile := fs.String("log-file", "", "Share log file path (default: <user home>/.remote_assist/share.log)")
	noStart := fs.Bool("no-start", false, "Install without starting immediately")
	// 服务长期无人值守：默认开启自升级（与 Windows 服务安装一致）。
	selfUpdate := fs.String("self-update", string(selfupdate.ModeAuto), "Self-update mode for the service: off, stage or auto")
	if err := fs.Parse(args); err != nil {
		return err
	}
	suMode, err := selfupdate.ParseMode(*selfUpdate)
	if err != nil {
		return err
	}
	extra := fs.Args()
	name := strings.TrimSpace(*svcName)
	if err := validServiceName(name); err != nil {
		return err
	}

	userGuess, err := detectServiceUser(*userFlag)
	if err != nil {
		return err
	}
	if err := validServiceUserName(userGuess); err != nil {
		return err
	}
	uid, gid, gids, home, env, err := detectUserEnv(userGuess)
	if err != nil {
		return err
	}
	if home == "" {
		return fmt.Errorf("用户 %s 没有可用的主目录（请检查该用户的 passwd/NSS 主目录配置）", userGuess)
	}

	// 相对路径统一转为绝对：unit 里 share 相对 WorkingDirectory（家目录）解析、
	// install 轮询与 status 相对各自 CWD 解析，不转会被拆到三个不同位置。
	// --log-file 的 off/auto 是 share 端特殊值不是路径，原样保留（与 Windows 版一致）。
	codeFilePath := strings.TrimSpace(*codeFile)
	if codeFilePath == "" {
		codeFilePath, _ = defaultDataPathsFor(home)
	} else if codeFilePath, err = filepath.Abs(codeFilePath); err != nil {
		return fmt.Errorf("resolve code-file path: %w", err)
	}
	logFilePath := strings.TrimSpace(*logFile)
	switch {
	case logFilePath == "":
		_, logFilePath = defaultDataPathsFor(home)
	case isLogFileSpecialValue(logFilePath):
		// share 端特殊值（off/auto），原样传给 share。
	default:
		if logFilePath, err = filepath.Abs(logFilePath); err != nil {
			return fmt.Errorf("resolve log-file path: %w", err)
		}
	}

	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable path: %w", err)
	}
	exePath, err = filepath.Abs(exePath)
	if err != nil {
		return fmt.Errorf("abs executable path: %w", err)
	}

	if err := prepareDataDirs(codeFilePath, logFilePath, uid, gid); err != nil {
		return err
	}

	// 自升级要能替换 exe：服务以普通用户运行，而 exe 常由 root 装在 /usr/local/bin。
	// 换不动就**关掉**自升级并说明原因——stage 档同样要先改名旧 exe 再往原路径写候选，
	// 对目录权限的要求与 auto 完全一样，降级到 stage 只是把「永远失败的 auto」换成
	// 「永远失败的 stage」，没有任何好处。
	selfUpdateDisabled := ""
	if suMode != selfupdate.ModeOff {
		if ok, why := serviceUserCanReplaceExe(exePath, uid, gids); !ok {
			selfUpdateDisabled = why
			suMode = selfupdate.ModeOff
		}
	}
	if suMode != selfupdate.ModeOff {
		extra = append(extra, "--self-update", string(suMode))
	}
	shareArgs := serviceShareArgs(*server, *enableDesktop, codeFilePath, logFilePath, extra)
	unit, err := buildSystemdUnit(serviceUnitConfig{
		Name:      name,
		ExePath:   exePath,
		UserName:  userGuess,
		HomeDir:   home,
		Env:       env,
		ShareArgs: shareArgs,
	})
	if err != nil {
		return err
	}

	reinstallService(name)
	if err := os.WriteFile(unitFilePath(name), []byte(unit), 0o644); err != nil {
		return fmt.Errorf("write unit file: %w", err)
	}
	if err := systemctl("daemon-reload"); err != nil {
		return fmt.Errorf("daemon-reload: %w", err)
	}
	// Windows 版对应 StartAutomatic：enable 才有开机自启，缺了它服务只在本次手动启动。
	if err := systemctl("enable", name+".service"); err != nil {
		return fmt.Errorf("enable service %s: %w", name, err)
	}

	fmt.Printf("服务 %s 已安装（以用户 %s 运行，开机自启）\n", name, userGuess)
	fmt.Printf("可执行文件: %s\n", exePath)
	fmt.Printf("协助码文件: %s\n", codeFilePath)
	if selfUpdateDisabled != "" {
		fmt.Printf("注意：自升级已关闭：%s\n", selfUpdateDisabled)
		fmt.Printf("      服务升级版本要靠自己重装；想开启自升级，请让 %s 对 %s 可写（含写与搜索权限），或把可执行文件装到该用户可写的位置后重装服务\n", userGuess, filepath.Dir(exePath))
	}

	if *noStart {
		return nil
	}
	// 旧协助码先删掉（与 Windows 版一致）：留着会被下一轮询当成"当前协助码"打印。
	_ = os.Remove(codeFilePath)
	if err := systemctl("restart", name+".service"); err != nil {
		return fmt.Errorf("start service %s: %w", name, err)
	}
	fmt.Printf("服务 %s 已启动，等待协助码生成...\n", name)

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if data, rerr := os.ReadFile(codeFilePath); rerr == nil && len(strings.TrimSpace(string(data))) > 0 {
			fmt.Printf("当前协助码: %s\n", strings.TrimSpace(string(data)))
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	fmt.Printf("服务已启动，协助码稍后写入 %s\n", codeFilePath)
	return nil
}

func runServiceUninstall(args []string) error {
	if err := requireRoot("uninstall"); err != nil {
		return err
	}
	fs := flag.NewFlagSet("service uninstall", flag.ContinueOnError)
	svcName := fs.String("name", defaultLinuxServiceName, "systemd unit name")
	if err := fs.Parse(args); err != nil {
		return err
	}
	name := strings.TrimSpace(*svcName)
	if err := validServiceName(name); err != nil {
		return err
	}
	unit := unitFilePath(name)
	if _, err := os.Stat(unit); err != nil {
		return fmt.Errorf("open service %s: %w", name, err)
	}
	_ = systemctl("stop", name+".service")
	_ = systemctl("disable", name+".service")
	if err := os.Remove(unit); err != nil {
		return fmt.Errorf("delete service %s: %w", name, err)
	}
	_ = systemctl("daemon-reload")
	fmt.Printf("服务 %s 已停止并卸载\n", name)
	return nil
}

func runServiceStart(args []string) error {
	fs := flag.NewFlagSet("service start", flag.ContinueOnError)
	svcName := fs.String("name", defaultLinuxServiceName, "systemd unit name")
	if err := fs.Parse(args); err != nil {
		return err
	}
	name := strings.TrimSpace(*svcName)
	if err := validServiceName(name); err != nil {
		return err
	}
	if stderrText, err := systemctlWithStderr("start", name+".service"); err != nil {
		return fmt.Errorf("start service %s: %w%s", name, err, permissionHint("start", stderrText))
	}
	fmt.Printf("服务 %s 已启动\n", name)
	return nil
}

func runServiceStop(args []string) error {
	fs := flag.NewFlagSet("service stop", flag.ContinueOnError)
	svcName := fs.String("name", defaultLinuxServiceName, "systemd unit name")
	if err := fs.Parse(args); err != nil {
		return err
	}
	name := strings.TrimSpace(*svcName)
	if err := validServiceName(name); err != nil {
		return err
	}
	if stderrText, err := systemctlWithStderr("stop", name+".service"); err != nil {
		return fmt.Errorf("stop service %s: %w%s", name, err, permissionHint("stop", stderrText))
	}
	fmt.Printf("服务 %s 已停止\n", name)
	return nil
}

func runServiceStatus(args []string) error {
	fs := flag.NewFlagSet("service status", flag.ContinueOnError)
	svcName := fs.String("name", defaultLinuxServiceName, "systemd unit name")
	if err := fs.Parse(args); err != nil {
		return err
	}
	name := strings.TrimSpace(*svcName)
	if err := validServiceName(name); err != nil {
		return err
	}
	state := "inactive"
	if out, err := exec.Command("systemctl", "is-active", name+".service").Output(); err == nil || len(out) > 0 {
		// is-active 以退出码表达 inactive/failed，stdout 仍有状态文本。
		if s := strings.TrimSpace(string(out)); s != "" {
			state = s
		}
	}
	enabled := "unknown"
	if out, err := exec.Command("systemctl", "is-enabled", name+".service").Output(); err == nil || len(out) > 0 {
		// is-enabled 对 disabled 等同样以非零退出码表达，stdout 仍有状态文本。
		if s := strings.TrimSpace(string(out)); s != "" {
			enabled = s
		}
	}
	fmt.Printf("服务: %s\n状态: %s (%s)\n", name, state, enabled)

	// 协助码路径优先取 unit 里 share 的 --code-file（服务可能以别的用户运行，
	// 默认路径会落到当前用户家目录下）；unit 读不到再回落当前用户默认路径。
	codeFile := ""
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		codeFile, _ = defaultDataPathsFor(home)
	}
	if content, err := os.ReadFile(unitFilePath(name)); err == nil {
		if p := parseUnitCodeFile(string(content)); p != "" {
			codeFile = p
		}
	}
	if codeFile != "" {
		if data, err := os.ReadFile(codeFile); err == nil && len(strings.TrimSpace(string(data))) > 0 {
			fmt.Printf("协助码文件 (%s): %s\n", codeFile, strings.TrimSpace(string(data)))
		}
	}
	return nil
}
