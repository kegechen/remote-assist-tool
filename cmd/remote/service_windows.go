//go:build windows

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/remote-assist/tool/internal/selfupdate"
	"github.com/remote-assist/tool/internal/upgradeflags"
)

const (
	defaultWinServiceName = "RemoteAssistShare"
	defaultWinServiceDesc = "Remote Assist background share service (LocalSystem, supports lock screen & UAC)"
	noActiveSessionID     = ^uint32(0) // 0xFFFFFFFF
)

var (
	userenvDLL               = windows.NewLazySystemDLL("userenv.dll")
	pCreateEnvironmentBlock  = userenvDLL.NewProc("CreateEnvironmentBlock")
	pDestroyEnvironmentBlock = userenvDLL.NewProc("DestroyEnvironmentBlock")
)

func defaultServiceDataDir() string {
	pd := strings.TrimSpace(os.Getenv("ProgramData"))
	if pd == "" {
		pd = `C:\ProgramData`
	}
	return filepath.Join(pd, "RemoteAssist")
}

// 服务句柄访问权限按子命令区分，申请最小权限。x/sys 的 mgr.Connect 请求
// SC_MANAGER_ALL_ACCESS、mgr.Mgr.OpenService 请求 SERVICE_ALL_ACCESS，普通用户
// 在连接 SCM 这一步就被拒绝——连只读的 status 都跑不了。这与 exe 从哪个目录
// 运行无关，换个路径、换个账户一样被拒；按需申请后，status 不开管理员终端也能查，
// start/stop/uninstall 则只在真正需要写的位置报「权限不足」。
const (
	scmAccessManage = windows.SC_MANAGER_CONNECT        // 查询、启停、卸载
	scmAccessCreate = windows.SC_MANAGER_CREATE_SERVICE // 只有 install 需要建服务

	// Windows 给 Interactive Users 的默认服务 DACL 就带 CC（QUERY_CONFIG），
	// 所以 status 先按「状态 + 配置」打开，能直接拿到 BinaryPathName；加固镜像
	// 收回 QUERY_CONFIG 时再降级为只查状态（见 openServiceForStatus）。
	svcAccessStatus    = windows.SERVICE_QUERY_STATUS | windows.SERVICE_QUERY_CONFIG
	svcAccessStateOnly = windows.SERVICE_QUERY_STATUS
	svcAccessStart     = windows.SERVICE_START | windows.SERVICE_QUERY_STATUS
	svcAccessStop      = windows.SERVICE_STOP | windows.SERVICE_QUERY_STATUS
	svcAccessDelete    = windows.DELETE | windows.SERVICE_STOP | windows.SERVICE_QUERY_STATUS
)

// adminHint 把 ERROR_ACCESS_DENIED 翻译成可操作的提示；其它错误原样包装。
func adminHint(op string, err error) error {
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return fmt.Errorf("权限不足：%s 需要管理员权限，请以「管理员身份」打开终端后重试: %w", op, err)
	}
	return fmt.Errorf("%s: %w", op, err)
}

func connectSCM(access uint32) (*mgr.Mgr, error) {
	h, err := windows.OpenSCManager(nil, nil, access)
	if err != nil {
		return nil, adminHint("连接 Windows 服务管理器", err)
	}
	return &mgr.Mgr{Handle: h}, nil
}

func closeSCM(m *mgr.Mgr) {
	if m != nil && m.Handle != 0 {
		_ = windows.CloseServiceHandle(m.Handle)
	}
}

// openServiceMinimal 以指定权限打开服务；服务不存在时返回 (nil, nil)，
// 由调用方决定是当作「未安装」还是「无需清理」。
func openServiceMinimal(m *mgr.Mgr, name string, access uint32) (*mgr.Service, error) {
	ptr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, fmt.Errorf("service name %q: %w", name, err)
	}
	h, err := windows.OpenService(m.Handle, ptr, access)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return nil, nil
	}
	if err != nil {
		return nil, adminHint("打开服务 "+name, err)
	}
	return &mgr.Service{Name: name, Handle: h}, nil
}

// openServiceForStatus 以「状态 + 配置」打开服务；DACL 收回了 QUERY_CONFIG 时
// 自动降级为只查状态。降级后 Config() 会失败，调用方再走注册表 ImagePath。
func openServiceForStatus(m *mgr.Mgr, name string) (*mgr.Service, error) {
	s, err := openServiceMinimal(m, name, svcAccessStatus)
	if err != nil && errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		s, err = openServiceMinimal(m, name, svcAccessStateOnly)
	}
	if err != nil {
		return nil, err
	}
	if s == nil {
		return nil, fmt.Errorf("服务 %s 未安装（确认 --name 是否正确；安装用 remote service install）", name)
	}
	return s, nil
}

func requireService(m *mgr.Mgr, name string, access uint32) (*mgr.Service, error) {
	s, err := openServiceMinimal(m, name, access)
	if err != nil {
		return nil, err
	}
	if s == nil {
		return nil, fmt.Errorf("服务 %s 未安装（确认 --name 是否正确；安装用 remote service install）", name)
	}
	return s, nil
}

// statusCodeFile 决定 status 该读哪个协助码文件：显式 --code-file 优先；
// 否则取服务命令行自己的 --code-file（含升级链上的 --code-file-mirror）。
// argv 为空表示服务配置没读到（或读到了但解析不出命令），此时返回空串，
// 由调用方回落到安装默认路径。
func statusCodeFile(override string, argv []string) string {
	if strings.TrimSpace(override) != "" {
		return strings.TrimSpace(override)
	}
	return upgradeflags.HostCodeFile(argv)
}

// isMarkedForDelete 报告 open 失败是否因为服务还在删除流程里（服务名已被占用，
// 但条目尚未从 SCM 清掉）。这时既不能当作「已安装」去停/删，也不能马上建同名服务。
func isMarkedForDelete(err error) bool {
	return errors.Is(err, windows.ERROR_SERVICE_MARKED_FOR_DELETE)
}

// waitServiceGone 等 SCM 彻底清掉服务条目；删除中的服务（MARKED_FOR_DELETE）
// 继续等，只有真正查不到才算完成。
func waitServiceGone(m *mgr.Mgr, name string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		s, err := openServiceMinimal(m, name, svcAccessStatus)
		if err != nil && !isMarkedForDelete(err) {
			return err
		}
		if err == nil && s == nil {
			return nil
		}
		if s != nil {
			s.Close()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("服务 %s 仍处于删除中，请稍后重试（或重启机器后再试）", name)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// serviceCommandLine 把服务命令行拆成 argv，让 status 还原服务真正的可执行文件与
// --code-file，而不是猜默认路径。解析失败返回 nil，调用方回退。
//
// 不对结果做环境变量展开：SCM 返回的 BinaryPathName 已由系统展开过，注册表回退也
// 只在 ImagePath 是 REG_EXPAND_SZ 时才展开（见 serviceImagePathFromRegistry）。
// share 参数里的 % 必须保持字面量（例如 --code-file C:\100%data%\a.json），
// 对整行展开会把参数值改掉，status 就会去读一个 share 从未写过的路径。
func serviceCommandLine(binaryPath string) []string {
	binaryPath = strings.TrimSpace(binaryPath)
	if binaryPath == "" {
		return nil
	}
	argv, err := windows.DecomposeCommandLine(binaryPath)
	if err != nil {
		return nil
	}
	return argv
}

// serviceImagePathFromRegistry 从注册表读服务的 ImagePath（即 SCM 的
// BinaryPathName）。服务 DACL 或 SCM 查询被拒时，HKLM\\SYSTEM\\CurrentControlSet\\
// Services 下的条目通常仍对 Users 可读——status 因此仍能还原服务自己的可执行文件
// 与 --code-file，而不是退回猜默认路径。
//
// 只在值类型为 REG_EXPAND_SZ 时展开：REG_SZ 里的 % 是字面量，展开会改掉路径。
func serviceImagePathFromRegistry(name string) (string, error) {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE,
		`SYSTEM\CurrentControlSet\Services\`+name, registry.QUERY_VALUE)
	if err != nil {
		return "", fmt.Errorf("打开注册表键: %w", err)
	}
	defer k.Close()
	v, typ, err := k.GetStringValue("ImagePath")
	if err != nil {
		return "", fmt.Errorf("读取注册表 ImagePath: %w", err)
	}
	v = strings.TrimSpace(v)
	if v == "" {
		return "", errors.New("注册表 ImagePath 为空")
	}
	if typ == registry.EXPAND_SZ {
		v = expandEnvStrings(v)
	}
	return v, nil
}

// expandEnvStrings 展开 %VAR%；没有占位符或调用失败时原样返回。
func expandEnvStrings(s string) string {
	src, err := windows.UTF16PtrFromString(s)
	if err != nil {
		return s
	}
	n, _ := windows.ExpandEnvironmentStrings(src, nil, 0)
	if n == 0 {
		return s
	}
	buf := make([]uint16, n)
	if n, _ = windows.ExpandEnvironmentStrings(src, &buf[0], uint32(len(buf))); n == 0 {
		return s
	}
	return windows.UTF16ToString(buf)
}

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
		return runServiceExec(args[1:])
	case "-h", "--help", "help":
		printServiceUsage()
		return nil
	default:
		printServiceUsage()
		return fmt.Errorf("unknown service subcommand: %s", args[0])
	}
}

func printServiceUsage() {
	fmt.Println(`Windows SYSTEM 服务模式（支持锁屏界面查看/输密码解锁与 UAC 操控）：

  remote service install [options] [-- <share 额外参数>]
      安装并启动 LocalSystem 后台服务（需以管理员身份运行）
      --name string        服务名（默认 RemoteAssistShare）
      --server string      中转服务地址（可选，留空走默认节点列表）
      --enable-desktop     启用远程桌面（默认 true）
      --code-file string   协助码文件路径（默认 C:\ProgramData\RemoteAssist\assist_code.json）
      --log-file string    share 日志路径（默认 C:\ProgramData\RemoteAssist\share.log）
      --self-update string 自升级档位 off/stage/auto（默认 auto：服务长期无人值守，空闲时自行升级）
      --no-start           仅安装不立即启动

  remote service uninstall [--name RemoteAssistShare]
      停止并卸载服务（需以管理员身份运行）

  remote service start | stop | status [--name RemoteAssistShare]
      启动、停止或查看服务与当前协助码
      （status 不需要管理员权限，从任何路径执行都可以；普通用户能看到状态与
       协助码是否已生成，码内容需管理员身份才显示；start/stop 需要管理员权限）`)
}

// buildServiceRunArgs 构造写入 SCM 的命令行参数（不含 exe 自身）。
func buildServiceRunArgs(svcName string, shareArgs []string) []string {
	out := []string{"service", "run", "--name", svcName, "--"}
	out = append(out, shareArgs...)
	return out
}

// splitServiceRunArgs 解析 `remote service run [--name X] [--] <share args...>`。
func splitServiceRunArgs(args []string) (svcName string, shareArgs []string) {
	svcName = defaultWinServiceName
	i := 0
	for i < len(args) {
		if args[i] == "--" {
			return svcName, append([]string(nil), args[i+1:]...)
		}
		if args[i] == "--name" && i+1 < len(args) {
			svcName = args[i+1]
			i += 2
			continue
		}
		if strings.HasPrefix(args[i], "--name=") {
			svcName = strings.TrimPrefix(args[i], "--name=")
			i++
			continue
		}
		break
	}
	return svcName, append([]string(nil), args[i:]...)
}

func runServiceInstall(args []string) error {
	dataDir := defaultServiceDataDir()
	fs := flag.NewFlagSet("service install", flag.ContinueOnError)
	svcName := fs.String("name", defaultWinServiceName, "Windows service name")
	server := fs.String("server", "", "Relay server address")
	enableDesktop := fs.Bool("enable-desktop", true, "Enable remote desktop")
	codeFile := fs.String("code-file", filepath.Join(dataDir, "assist_code.json"), "Assist code file path")
	logFile := fs.String("log-file", filepath.Join(dataDir, "share.log"), "Share log file path")
	noStart := fs.Bool("no-start", false, "Install without starting immediately")
	// 服务是长期无人值守的，默认开启自升级（stage 语义不退出；auto 在空闲时换文件重启）。
	// help 端的 --self-update 由用户在命令行单独给。不想要就给 --self-update=off。
	selfUpdate := fs.String("self-update", string(selfupdate.ModeAuto), "Self-update mode for the service: off, stage or auto")
	if err := fs.Parse(args); err != nil {
		return err
	}
	suMode, err := selfupdate.ParseMode(*selfUpdate)
	if err != nil {
		return err
	}
	extra := fs.Args()

	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable path: %w", err)
	}
	exePath, err = filepath.Abs(exePath)
	if err != nil {
		return fmt.Errorf("abs executable path: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(*codeFile), 0o755); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}
	if *logFile != "" && *logFile != "auto" && *logFile != "off" {
		_ = os.MkdirAll(filepath.Dir(*logFile), 0o755)
	}

	// --service-managed 让升级编排识别「这个 share 由服务监管」，改走「结束子进程、由监管
	// 拉起新版」，而不是会与服务自动重启冲突的 make-before-break。
	shareArgs := []string{"share", "--new-instance", serviceManagedFlag}
	if *enableDesktop {
		shareArgs = append(shareArgs, "--enable-desktop")
	}
	if strings.TrimSpace(*server) != "" {
		shareArgs = append(shareArgs, "--server", strings.TrimSpace(*server))
	}
	if strings.TrimSpace(*codeFile) != "" {
		shareArgs = append(shareArgs, "--code-file", strings.TrimSpace(*codeFile))
	}
	if strings.TrimSpace(*logFile) != "" {
		shareArgs = append(shareArgs, "--log-file", strings.TrimSpace(*logFile))
	}
	if suMode != selfupdate.ModeOff {
		shareArgs = append(shareArgs, "--self-update", string(suMode))
	}
	shareArgs = append(shareArgs, extra...)
	runArgs := buildServiceRunArgs(*svcName, shareArgs)

	m, err := connectSCM(scmAccessCreate)
	if err != nil {
		return err
	}
	defer closeSCM(m)

	// 若服务已存在，先停止并删除旧配置再重建，确保路径与参数最新。
	if existing, oerr := openServiceMinimal(m, *svcName, svcAccessDelete); oerr != nil {
		if !isMarkedForDelete(oerr) {
			return oerr
		}
		// 上一次卸载还没被 SCM 清完：没有可停/可删的条目，等它消失即可。
		if werr := waitServiceGone(m, *svcName, 15*time.Second); werr != nil {
			return werr
		}
	} else if existing != nil {
		// 停止失败仍继续重建（Delete 只会标记删除），但要说出来：旧 share 可能还在跑。
		if stopErr := stopServiceAndWait(existing, 10*time.Second); stopErr != nil {
			fmt.Fprintf(os.Stderr, "警告：旧服务未在 10 秒内停止（%v），重建后旧进程可能仍在运行\n", stopErr)
		}
		if delErr := existing.Delete(); delErr != nil {
			existing.Close()
			return fmt.Errorf("delete existing service %s: %w", *svcName, delErr)
		}
		existing.Close()
		// 等 SCM 真正清掉条目：删除中的服务仍能打开，但 OpenService 返回
		// ERROR_SERVICE_MARKED_FOR_DELETE，直接 CreateService 会失败。
		if werr := waitServiceGone(m, *svcName, 15*time.Second); werr != nil {
			return werr
		}
	}

	cfg := mgr.Config{
		DisplayName:      *svcName,
		Description:      defaultWinServiceDesc,
		StartType:        mgr.StartAutomatic,
		ServiceStartName: "LocalSystem",
	}
	s, err := m.CreateService(*svcName, exePath, cfg, runArgs...)
	if err != nil {
		return fmt.Errorf("create service %s: %w", *svcName, err)
	}
	defer s.Close()

	// 异常退出自动拉起。
	_ = s.SetRecoveryActions([]mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 10 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 30 * time.Second},
	}, 86400)

	fmt.Printf("服务 %s 已安装（LocalSystem，开机自启）\n", *svcName)
	fmt.Printf("可执行文件: %s\n", exePath)
	fmt.Printf("协助码文件: %s\n", *codeFile)

	if *noStart {
		return nil
	}

	_ = os.Remove(*codeFile)
	if err := s.Start(); err != nil {
		return fmt.Errorf("start service %s: %w", *svcName, err)
	}
	fmt.Printf("服务 %s 已启动，等待协助码生成...\n", *svcName)

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if data, rerr := os.ReadFile(*codeFile); rerr == nil && len(strings.TrimSpace(string(data))) > 0 {
			fmt.Printf("当前协助码: %s\n", strings.TrimSpace(string(data)))
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	fmt.Printf("服务已启动，协助码稍后写入 %s\n", *codeFile)
	return nil
}

func runServiceUninstall(args []string) error {
	fs := flag.NewFlagSet("service uninstall", flag.ContinueOnError)
	svcName := fs.String("name", defaultWinServiceName, "Windows service name")
	if err := fs.Parse(args); err != nil {
		return err
	}
	m, err := connectSCM(scmAccessManage)
	if err != nil {
		return err
	}
	defer closeSCM(m)

	s, err := requireService(m, *svcName, svcAccessDelete)
	if err != nil {
		return err
	}
	defer s.Close()

	// 停止超时仍会调用 Delete（SCM 只是标记删除）。Delete 成功后卸载已经生效，
	// 所以超时只作警告、不返回错误——否则脚本里的 `uninstall && install` 会中断，
	// 而服务其实已经卸载。进程可能在重启前继续以 LocalSystem 运行。
	stopErr := stopServiceAndWait(s, 10*time.Second)
	if err := s.Delete(); err != nil {
		return adminHint("卸载服务 "+*svcName, err)
	}
	if stopErr != nil {
		fmt.Fprintf(os.Stderr, "警告：服务 %s 的停止未确认（%v）；进程可能在重启前继续运行\n", *svcName, stopErr)
		fmt.Printf("服务 %s 已卸载（停止未确认，进程可能仍在运行）\n", *svcName)
		return nil
	}
	fmt.Printf("服务 %s 已停止并卸载\n", *svcName)
	return nil
}

func runServiceStart(args []string) error {
	fs := flag.NewFlagSet("service start", flag.ContinueOnError)
	svcName := fs.String("name", defaultWinServiceName, "Windows service name")
	if err := fs.Parse(args); err != nil {
		return err
	}
	m, err := connectSCM(scmAccessManage)
	if err != nil {
		return err
	}
	defer closeSCM(m)
	s, err := requireService(m, *svcName, svcAccessStart)
	if err != nil {
		return err
	}
	defer s.Close()
	if err := s.Start(); err != nil {
		if errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
			fmt.Printf("服务 %s 已在运行\n", *svcName)
			return nil
		}
		return adminHint("启动服务 "+*svcName, err)
	}
	fmt.Printf("服务 %s 已启动\n", *svcName)
	return nil
}

func runServiceStop(args []string) error {
	fs := flag.NewFlagSet("service stop", flag.ContinueOnError)
	svcName := fs.String("name", defaultWinServiceName, "Windows service name")
	if err := fs.Parse(args); err != nil {
		return err
	}
	m, err := connectSCM(scmAccessManage)
	if err != nil {
		return err
	}
	defer closeSCM(m)
	s, err := requireService(m, *svcName, svcAccessStop)
	if err != nil {
		return err
	}
	defer s.Close()
	if err := stopServiceAndWait(s, 10*time.Second); err != nil {
		return adminHint("停止服务 "+*svcName, err)
	}
	fmt.Printf("服务 %s 已停止\n", *svcName)
	return nil
}

func runServiceStatus(args []string) error {
	fs := flag.NewFlagSet("service status", flag.ContinueOnError)
	svcName := fs.String("name", defaultWinServiceName, "Windows service name")
	codeFileFlag := fs.String("code-file", "", "Override the assist code file (default: read from the service's own command line)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	// status 只要查询权限：普通用户、任意目录、任意账户都能查，不依赖安装时的 exe 路径。
	m, err := connectSCM(scmAccessManage)
	if err != nil {
		return err
	}
	defer closeSCM(m)
	s, err := openServiceForStatus(m, *svcName)
	if err != nil {
		return err
	}
	defer s.Close()
	st, err := s.Query()
	if err != nil {
		return fmt.Errorf("query service %s: %w", *svcName, err)
	}
	fmt.Printf("服务: %s\n状态: %s\n", *svcName, serviceStateString(st.State))

	// 协助码与可执行文件都取自服务自己的命令行（含 --code-file），而不是本进程所在
	// 目录：install 可能用了自定义 --code-file，查询者也可能在完全不同的路径下运行。
	// 优先 SCM 的 Config；被拒（加固镜像收回了 QUERY_CONFIG）时退回注册表 ImagePath，
	// 两者是同一个值，不必要求管理员或特定目录。
	cfg, cfgErr := s.Config()
	binaryPath := cfg.BinaryPathName
	configUnreadable := cfgErr != nil
	if configUnreadable {
		regPath, regErr := serviceImagePathFromRegistry(*svcName)
		if regErr != nil {
			// 两条路都读不到（极少见）：只剩安装默认路径，且必须让用户知道。
			fmt.Fprintf(os.Stderr, "读取服务配置失败，协助码路径回落到安装默认值（可能不是服务实际写入的位置）：\n")
			fmt.Fprintf(os.Stderr, "  服务配置: %v\n  注册表: %v\n", cfgErr, regErr)
		}
		binaryPath = regPath
	}
	// 解析不出命令行有两种原因：配置读不到（上面已说明），或者服务本身没有配
	// 可执行路径（驱动类或异常条目）。后者不是「读不到」，措辞必须分开，
	// 否则会把排查方向引到权限上。
	argv := serviceCommandLine(binaryPath)
	configRead := len(argv) > 0
	switch {
	case configRead:
		fmt.Printf("可执行文件: %s\n", argv[0])
	case !configUnreadable && strings.TrimSpace(binaryPath) == "":
		fmt.Fprintf(os.Stderr, "服务未配置可执行路径，协助码路径回落到安装默认值（可能不是服务实际写入的位置）\n")
	case !configUnreadable:
		fmt.Fprintf(os.Stderr, "服务命令行无法解析，协助码路径回落到安装默认值（可能不是服务实际写入的位置）: %q\n", binaryPath)
	}
	// codeFile 为空有两种含义：服务命令行里确实没有 --code-file（无从显示），
	// 或者配置读不到（回落到安装默认路径，并在上面的 stderr 说明原因）。
	codeFile := statusCodeFile(*codeFileFlag, argv)
	if codeFile == "" && configRead {
		return nil
	}
	// 协助码等于这台机器的远程控制权（服务以 LocalSystem 运行，可操控锁屏与 UAC）。
	// 服务状态本身对普通用户可见，码只给已提权的调用者看；未提权时仍报「已生成/
	// 未生成」，只是不打印内容。注意这是本命令的输出策略，不是文件访问控制——
	// 协助码文件本身的 ACL 未加固（见文档）。
	reveal := windows.GetCurrentProcessToken().IsElevated()
	writeServiceCodeFile(os.Stdout, codeFile, reveal)
	return nil
}

// defaultServiceCodeFile 返回 status 在「配置读不到」时使用的协助码默认路径。
func defaultServiceCodeFile() string {
	return filepath.Join(defaultServiceDataDir(), "assist_code.json")
}

// writeServiceCodeFile 输出服务写入的协助码；codeFile 为空表示没能从服务配置里
// 取到路径，回落到安装默认路径，并在 stdout 明确标注——否则可能打印出旧安装残留的
// 过期协助码。具体原因（配置读不到 / 没配可执行路径 / 命令行解析失败）由调用方在
// stderr 说明，这里只用中性措辞，避免把权限问题写进每一种情况。
// reveal=false 时只报「已生成/未生成/内容为空/读取失败」，不打印内容。
//
// 「不打印」只是本命令的输出策略，不是访问控制：协助码文件当前对本地 Users 可读，
// 所以措辞不能说成「仅管理员可见」。
func writeServiceCodeFile(w io.Writer, codeFile string, reveal bool) {
	if codeFile == "" {
		codeFile = defaultServiceCodeFile()
		fmt.Fprintf(w, "（以下为安装默认路径，可能不是服务实际写入的位置；原因见上方提示）\n")
	}
	code, state, readErr := readServiceCodeFile(codeFile)
	if reveal && state == codeStatePresent {
		fmt.Fprintf(w, "协助码文件 (%s): %s\n", codeFile, code)
		return
	}
	switch state {
	case codeStatePresent:
		fmt.Fprintf(w, "协助码文件 (%s): 已生成（内容需管理员身份查看）\n", codeFile)
		fmt.Fprintln(w, "（以「管理员身份」运行 remote service status 可显示内容）")
	case codeStateEmpty:
		fmt.Fprintf(w, "协助码文件 (%s): 内容为空\n", codeFile)
	case codeStateMissing:
		fmt.Fprintf(w, "协助码文件 (%s): 未生成\n", codeFile)
	default:
		fmt.Fprintf(w, "协助码文件 (%s): 读取失败: %v\n", codeFile, readErr)
	}
}

const (
	codeStateMissing = iota
	codeStateEmpty
	codeStatePresent
	codeStateUnreadable
)

// readServiceCodeFile 读协助码并归类；内容本身只用于确认是否为空。
// unreadable 保留原始错误：读取失败往往是权限问题，直接吞掉会让用户无法判断
// 是「没生成」还是「没权限」。
func readServiceCodeFile(path string) (string, int, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", codeStateMissing, nil
		}
		return "", codeStateUnreadable, err
	}
	if code := strings.TrimSpace(string(data)); code != "" {
		return code, codeStatePresent, nil
	}
	return "", codeStateEmpty, nil
}

func serviceStateString(state svc.State) string {
	switch state {
	case svc.Stopped:
		return "Stopped"
	case svc.StartPending:
		return "StartPending"
	case svc.StopPending:
		return "StopPending"
	case svc.Running:
		return "Running"
	case svc.ContinuePending:
		return "ContinuePending"
	case svc.PausePending:
		return "PausePending"
	case svc.Paused:
		return "Paused"
	default:
		return fmt.Sprintf("Unknown(%d)", state)
	}
}

func stopServiceAndWait(s *mgr.Service, timeout time.Duration) error {
	st, err := s.Control(svc.Stop)
	if err != nil {
		if errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
			return nil
		}
		return fmt.Errorf("请求停止失败: %w", err)
	}
	deadline := time.Now().Add(timeout)
	for st.State != svc.Stopped {
		if time.Now().After(deadline) {
			return fmt.Errorf("超过 %s 仍未停止（当前状态 %s）", timeout, serviceStateString(st.State))
		}
		time.Sleep(250 * time.Millisecond)
		st, err = s.Query()
		if err != nil {
			return fmt.Errorf("查询停止进度失败: %w", err)
		}
	}
	return nil
}

func runServiceExec(args []string) error {
	isSvc, err := svc.IsWindowsService()
	if err != nil {
		return fmt.Errorf("check windows service: %w", err)
	}
	if !isSvc {
		return errors.New("`remote service run` 仅由 Windows 服务管理器调用；请使用 `remote service install` 安装服务")
	}

	svcName, shareArgs := splitServiceRunArgs(args)
	if len(shareArgs) == 0 {
		shareArgs = []string{"share", "--new-instance", serviceManagedFlag, "--enable-desktop"}
	}
	exePath, err := os.Executable()
	if err != nil {
		return err
	}

	// 将服务守护日志写入 ProgramData\RemoteAssist\service.log（尽力而为，不阻断启动）。
	dataDir := defaultServiceDataDir()
	_ = os.MkdirAll(dataDir, 0o755)
	if lf, lerr := os.OpenFile(filepath.Join(dataDir, "service.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); lerr == nil {
		defer lf.Close()
		log.SetOutput(lf)
	}

	// 服务启动时顺手清理早前升级遗留且已无进程占用的旧 exe 备份与旧锁文件。
	go selfupdate.CleanupOldBackups(exePath)

	h := &shareService{
		svcName:   svcName,
		exePath:   exePath,
		shareArgs: shareArgs,
		workDir:   filepath.Dir(exePath),
	}
	return svc.Run(svcName, h)
}

// shareService 运行在 Session 0（LocalSystem），负责把实际的 `share` 子进程
// 以 SYSTEM 令牌拉起到当前活跃图形会话（Console Session）中，并在会话切换或子进程退出时自动拉起。
type shareService struct {
	svcName   string
	exePath   string
	shareArgs []string
	workDir   string
}

func (s *shareService) Execute(_ []string, r <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	const accepts = svc.AcceptStop | svc.AcceptShutdown | svc.AcceptSessionChange
	changes <- svc.Status{State: svc.StartPending}
	changes <- svc.Status{State: svc.Running, Accepts: accepts}
	log.Printf("[service] started; name=%s exe=%s args=%v", s.svcName, s.exePath, s.shareArgs)

	var (
		childHandle         windows.Handle
		childPID            uint32
		childSession        uint32 = noActiveSessionID
		childDone           chan struct{}
		restartTimer        *time.Timer
		restartCh           <-chan time.Time
		restartingForUpdate bool
	)

	stopChild := func() {
		if childHandle == 0 {
			return
		}
		log.Printf("[service] stopping share child pid=%d session=%d", childPID, childSession)
		// 先礼貌发优雅退出事件让 share 释放键鼠并正常关连接，3 秒未退再强制结束。
		exitedGracefully := false
		if trySignalGracefulExit(int(childPID)) && childDone != nil {
			select {
			case <-childDone:
				exitedGracefully = true
			case <-time.After(gracefulExitDefaultTimeout):
			}
		}
		if !exitedGracefully {
			_ = windows.TerminateProcess(childHandle, 0)
			if childDone != nil {
				select {
				case <-childDone:
				case <-time.After(3 * time.Second):
				}
			}
		}
		_ = windows.CloseHandle(childHandle)
		childHandle = 0
		childPID = 0
		childSession = noActiveSessionID
		childDone = nil
	}

	armRestart := func(d time.Duration) {
		if restartTimer != nil {
			restartTimer.Stop()
		}
		restartTimer = time.NewTimer(d)
		restartCh = restartTimer.C
	}

	ensureChild := func() {
		sid := windows.WTSGetActiveConsoleSessionId()
		if sid == noActiveSessionID {
			return
		}
		if childHandle != 0 && childSession == sid {
			return
		}
		if childHandle != 0 {
			log.Printf("[service] active console session changed %d -> %d", childSession, sid)
			stopChild()
		}
		h, pid, err := spawnInSessionAsSystem(s.exePath, s.shareArgs, s.workDir, sid)
		if err != nil {
			log.Printf("[service] spawn share in session %d failed: %v", sid, err)
			armRestart(3 * time.Second)
			return
		}
		childHandle = h
		childPID = pid
		childSession = sid
		done := make(chan struct{})
		childDone = done
		log.Printf("[service] spawned share child pid=%d in session=%d (LocalSystem)", pid, sid)
		go func(proc windows.Handle, ch chan struct{}) {
			_, _ = windows.WaitForSingleObject(proc, windows.INFINITE)
			close(ch)
		}(h, done)
	}

	ensureChild()
	poll := time.NewTicker(3 * time.Second)
	defer poll.Stop()

	for {
		select {
		case c := <-r:
			switch c.Cmd {
			case svc.Interrogate:
				changes <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				changes <- svc.Status{State: svc.StopPending}
				if restartTimer != nil {
					restartTimer.Stop()
				}
				stopChild()
				log.Printf("[service] stopped")
				return false, 0
			case svc.SessionChange:
				if !restartingForUpdate {
					ensureChild()
				}
			}
		case <-childDone:
			var exitCode uint32
			if childHandle != 0 {
				_ = windows.GetExitCodeProcess(childHandle, &exitCode)
				_ = windows.CloseHandle(childHandle)
				childHandle = 0
				childPID = 0
				childSession = noActiveSessionID
			}
			childDone = nil
			if exitCode == selfUpdateServiceRestartExitCode {
				// 子进程已完成自升级换文件：通过已换好的新版 exe 拉起脱离助手执行完整 SCM 重启
				// （stop → 当场删除旧 exe 备份 → start），让 Session 0 宿主进程也同步升级到新版。
				// 同时保底 8 秒后若服务仍未停止则重拉子进程，绝不让服务失联。
				log.Printf("[service] share child requested full service restart after self-update; launching restart helper")
				if err := launchServiceRestartHelper(s.exePath, s.svcName); err != nil {
					log.Printf("[service] launch restart helper failed (%v), falling back to child restart", err)
					armRestart(2 * time.Second)
				} else {
					restartingForUpdate = true
					armRestart(8 * time.Second)
				}
			} else {
				log.Printf("[service] share child exited (code=%d), will restart", exitCode)
				armRestart(2 * time.Second)
			}
		case <-restartCh:
			restartCh = nil
			restartingForUpdate = false
			ensureChild()
		case <-poll.C:
			if restartCh == nil || (childHandle != 0 && windows.WTSGetActiveConsoleSessionId() != childSession) {
				ensureChild()
			}
		}
	}
}

// spawnInSessionAsSystem 复制当前服务的 LocalSystem 主令牌，将其 TokenSessionId
// 改为目标活跃图形会话 ID，并以隐藏窗口方式拉起子进程（保留 SYSTEM 权限，可切入 Winlogon 锁屏桌面）。
func spawnInSessionAsSystem(exePath string, args []string, workDir string, sessionID uint32) (windows.Handle, uint32, error) {
	var selfTok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ALL_ACCESS, &selfTok); err != nil {
		return 0, 0, fmt.Errorf("OpenProcessToken: %w", err)
	}
	defer selfTok.Close()

	var dupTok windows.Token
	if err := windows.DuplicateTokenEx(
		selfTok,
		windows.MAXIMUM_ALLOWED,
		nil,
		windows.SecurityIdentification,
		windows.TokenPrimary,
		&dupTok,
	); err != nil {
		return 0, 0, fmt.Errorf("DuplicateTokenEx: %w", err)
	}
	defer dupTok.Close()

	if err := windows.SetTokenInformation(
		dupTok,
		windows.TokenSessionId,
		(*byte)(unsafe.Pointer(&sessionID)),
		uint32(unsafe.Sizeof(sessionID)),
	); err != nil {
		return 0, 0, fmt.Errorf("SetTokenInformation(TokenSessionId=%d): %w", sessionID, err)
	}

	var envBlock *uint16
	creationFlags := uint32(windows.CREATE_NO_WINDOW)
	if r, _, _ := pCreateEnvironmentBlock.Call(uintptr(unsafe.Pointer(&envBlock)), uintptr(dupTok), 0); r != 0 && envBlock != nil {
		defer pDestroyEnvironmentBlock.Call(uintptr(unsafe.Pointer(envBlock)))
		creationFlags |= windows.CREATE_UNICODE_ENVIRONMENT
	}

	exePtr, err := windows.UTF16PtrFromString(exePath)
	if err != nil {
		return 0, 0, err
	}
	cmdLine := windows.ComposeCommandLine(append([]string{exePath}, args...))
	cmdPtr, err := windows.UTF16PtrFromString(cmdLine)
	if err != nil {
		return 0, 0, err
	}
	var dirPtr *uint16
	if workDir != "" {
		dirPtr, _ = windows.UTF16PtrFromString(workDir)
	}

	var si windows.StartupInfo
	si.Cb = uint32(unsafe.Sizeof(si))
	si.Desktop = windows.StringToUTF16Ptr(`winsta0\default`)
	var pi windows.ProcessInformation

	err = windows.CreateProcessAsUser(
		dupTok,
		exePtr,
		cmdPtr,
		nil,
		nil,
		false,
		creationFlags,
		envBlock,
		dirPtr,
		&si,
		&pi,
	)
	if err != nil {
		return 0, 0, fmt.Errorf("CreateProcessAsUser: %w", err)
	}
	_ = windows.CloseHandle(pi.Thread)
	return pi.Process, pi.ProcessId, nil
}

// launchServiceRestartHelper 在服务子进程自升级换好文件后，用已换上的新版 exe 启动一个脱离会话的
// 短命助手，执行「停服务（释放旧 Session 0 宿主进程映射）→ 当场删除旧 exe 备份 → 启动新版服务」。
func launchServiceRestartHelper(exePath, svcName string) error {
	if exePath == "" || svcName == "" {
		return errors.New("service exePath and svcName are required")
	}
	cmd := exec.Command(exePath, "upgrade-finalize", "--action", "restart-service", "--service", svcName, "--target", exePath)
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW,
		HideWindow:    true,
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// restartWindowsServiceAndCleanup 供 `upgrade-finalize --action restart-service` 使用：
// 停止指定 Windows 服务 → 等待彻底停止 → 清理同目录已无占用的旧 exe 备份 → 带退避重试重新启动服务。
// 关键日志写入 ProgramData\RemoteAssist\service.log，避免无人值守故障无据可查。
func restartWindowsServiceAndCleanup(svcName, targetExe string) error {
	if strings.TrimSpace(svcName) == "" {
		return errors.New("service name is required")
	}
	dataDir := defaultServiceDataDir()
	_ = os.MkdirAll(dataDir, 0o755)
	if lf, lerr := os.OpenFile(filepath.Join(dataDir, "service.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); lerr == nil {
		defer lf.Close()
		log.SetOutput(lf)
	}
	log.Printf("[service-restart-helper] starting full restart for service=%s target=%s", svcName, targetExe)

	m, err := connectSCM(scmAccessManage)
	if err != nil {
		log.Printf("[service-restart-helper] connectSCM failed: %v", err)
		return err
	}
	defer closeSCM(m)

	s, err := requireService(m, svcName, svcAccessStop|svcAccessStart)
	if err != nil {
		log.Printf("[service-restart-helper] open service failed: %v", err)
		return err
	}
	defer s.Close()

	if err := stopServiceAndWait(s, 30*time.Second); err != nil {
		log.Printf("[service-restart-helper] stop service failed: %v", err)
		return fmt.Errorf("停止服务 %s 失败: %w", svcName, err)
	}
	if targetExe != "" {
		// SCM 汇报 Stopped 后旧服务宿主进程还需数毫秒完成 ExitProcess 释放 exe 映射，
		// 短暂重试直至同目录旧备份全部删净。
		deadline := time.Now().Add(3 * time.Second)
		for selfupdate.CleanupOldBackups(targetExe) > 0 && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
		}
	}
	// s.Start() 在刚换 exe 后可能撞上杀软实时扫描或 SCM 短暂锁库，必须带退避重试，
	// 绝不能单次失败就退出让无人值守服务永久停死在 STOPPED。
	startDeadline := time.Now().Add(30 * time.Second)
	var lastStartErr error
	for attempt := 1; ; attempt++ {
		err := s.Start()
		if err == nil || errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
			log.Printf("[service-restart-helper] service %s started successfully (attempt=%d)", svcName, attempt)
			return nil
		}
		lastStartErr = err
		log.Printf("[service-restart-helper] start service %s attempt %d failed: %v", svcName, attempt, err)
		if time.Now().After(startDeadline) {
			return fmt.Errorf("重新启动服务 %s 失败: %w", svcName, lastStartErr)
		}
		wait := 500 * time.Millisecond
		if attempt >= 4 {
			wait = time.Second
		}
		time.Sleep(wait)
	}
}
