//go:build windows

package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/remote-assist/tool/internal/selfupdate"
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
      启动、停止或查看服务与当前协助码`)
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

	m, err := mgr.Connect()
	if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return errors.New("权限不足：请以「管理员身份」打开终端后再执行 remote service install")
		}
		return fmt.Errorf("connect SCM: %w", err)
	}
	defer m.Disconnect()

	// 若服务已存在，先停止并删除旧配置再重建，确保路径与参数最新。
	if existing, err := m.OpenService(*svcName); err == nil {
		_ = stopServiceAndWait(existing, 10*time.Second)
		if delErr := existing.Delete(); delErr != nil {
			existing.Close()
			return fmt.Errorf("delete existing service %s: %w", *svcName, delErr)
		}
		existing.Close()
		// 等待 SCM 完成标记删除。
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			s, oerr := m.OpenService(*svcName)
			if oerr != nil {
				break
			}
			s.Close()
			time.Sleep(200 * time.Millisecond)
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
	m, err := mgr.Connect()
	if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			return errors.New("权限不足：请以「管理员身份」执行 remote service uninstall")
		}
		return fmt.Errorf("connect SCM: %w", err)
	}
	defer m.Disconnect()

	s, err := m.OpenService(*svcName)
	if err != nil {
		return fmt.Errorf("open service %s: %w", *svcName, err)
	}
	defer s.Close()

	_ = stopServiceAndWait(s, 10*time.Second)
	if err := s.Delete(); err != nil {
		return fmt.Errorf("delete service %s: %w", *svcName, err)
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
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("connect SCM: %w", err)
	}
	defer m.Disconnect()
	s, err := m.OpenService(*svcName)
	if err != nil {
		return fmt.Errorf("open service %s: %w", *svcName, err)
	}
	defer s.Close()
	if err := s.Start(); err != nil {
		return fmt.Errorf("start service %s: %w", *svcName, err)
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
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("connect SCM: %w", err)
	}
	defer m.Disconnect()
	s, err := m.OpenService(*svcName)
	if err != nil {
		return fmt.Errorf("open service %s: %w", *svcName, err)
	}
	defer s.Close()
	if err := stopServiceAndWait(s, 10*time.Second); err != nil {
		return fmt.Errorf("stop service %s: %w", *svcName, err)
	}
	fmt.Printf("服务 %s 已停止\n", *svcName)
	return nil
}

func runServiceStatus(args []string) error {
	dataDir := defaultServiceDataDir()
	fs := flag.NewFlagSet("service status", flag.ContinueOnError)
	svcName := fs.String("name", defaultWinServiceName, "Windows service name")
	codeFile := fs.String("code-file", filepath.Join(dataDir, "assist_code.json"), "Assist code file path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("connect SCM: %w", err)
	}
	defer m.Disconnect()
	s, err := m.OpenService(*svcName)
	if err != nil {
		return fmt.Errorf("open service %s: %w", *svcName, err)
	}
	defer s.Close()
	st, err := s.Query()
	if err != nil {
		return fmt.Errorf("query service %s: %w", *svcName, err)
	}
	fmt.Printf("服务: %s\n状态: %s\n", *svcName, serviceStateString(st.State))
	if data, rerr := os.ReadFile(*codeFile); rerr == nil && len(strings.TrimSpace(string(data))) > 0 {
		fmt.Printf("协助码文件 (%s): %s\n", *codeFile, strings.TrimSpace(string(data)))
	}
	return nil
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
		return err
	}
	deadline := time.Now().Add(timeout)
	for st.State != svc.Stopped {
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout waiting for service stop (state=%s)", serviceStateString(st.State))
		}
		time.Sleep(250 * time.Millisecond)
		st, err = s.Query()
		if err != nil {
			return err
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

	h := &shareService{
		exePath:   exePath,
		shareArgs: shareArgs,
		workDir:   filepath.Dir(exePath),
	}
	return svc.Run(svcName, h)
}

// shareService 运行在 Session 0（LocalSystem），负责把实际的 `share` 子进程
// 以 SYSTEM 令牌拉起到当前活跃图形会话（Console Session）中，并在会话切换或子进程退出时自动拉起。
type shareService struct {
	exePath   string
	shareArgs []string
	workDir   string
}

func (s *shareService) Execute(_ []string, r <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	const accepts = svc.AcceptStop | svc.AcceptShutdown | svc.AcceptSessionChange
	changes <- svc.Status{State: svc.StartPending}
	changes <- svc.Status{State: svc.Running, Accepts: accepts}
	log.Printf("[service] started; exe=%s args=%v", s.exePath, s.shareArgs)

	var (
		childHandle  windows.Handle
		childPID     uint32
		childSession uint32 = noActiveSessionID
		childDone    chan struct{}
		restartTimer *time.Timer
		restartCh    <-chan time.Time
	)

	stopChild := func() {
		if childHandle == 0 {
			return
		}
		log.Printf("[service] terminating share child pid=%d session=%d", childPID, childSession)
		_ = windows.TerminateProcess(childHandle, 0)
		if childDone != nil {
			select {
			case <-childDone:
			case <-time.After(3 * time.Second):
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
				ensureChild()
			}
		case <-childDone:
			log.Printf("[service] share child pid=%d exited unexpectedly, will restart", childPID)
			if childHandle != 0 {
				_ = windows.CloseHandle(childHandle)
				childHandle = 0
				childPID = 0
				childSession = noActiveSessionID
			}
			childDone = nil
			armRestart(2 * time.Second)
		case <-restartCh:
			restartCh = nil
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
