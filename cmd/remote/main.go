package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/remote-assist/tool/internal/agent"
	"github.com/remote-assist/tool/internal/client"
	"github.com/remote-assist/tool/internal/crypto"
	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/selfupdate"
	"github.com/remote-assist/tool/internal/version"
)

// detectLANIPv4 找一个 non-loopback、non-down 的 IPv4 私网地址（用于 standalone 模式
// 提示用户告诉 Claude 哪个地址）。优先返回 192.168.* / 10.* / 172.16-31.*；
// 找不到私网地址时回退到第一个非环回 IPv4。空字符串表示完全找不到 IPv4。
// standaloneCertDirName standalone relay 自签证书的固定存放目录名（位于用户主目录下）。
const standaloneCertDirName = ".remote_assist_standalone_certs"

// standaloneCertDir 返回 standalone relay 自签证书的存放目录，以及一个清理函数。
//
// 用固定路径而不是 os.MkdirTemp：证书指纹钉扎（TOFU，见 internal/crypto/tofu.go）要求
// 同一个 relay 地址的证书跨进程稳定，每次启动换一张新证书会让 LAN 上的 help 端第二次
// 会话必然撞上「指纹变了」而拒连。固定路径也更贴合 0dac99c 里「避免残留」的本意——
// 它就一份，不随运行次数累积，异常退出也没有需要兜底清理的东西（cleanup 是空操作）。
//
// 拿不到主目录时退回临时目录并保留清理逻辑：此时钉扎在该地址上会反复重新学习，属于
// 可接受的降级，总好过起不来。
func standaloneCertDir() (string, func(), error) {
	noop := func() {}
	if home, err := os.UserHomeDir(); err == nil {
		dir := filepath.Join(home, standaloneCertDirName)
		if err := os.MkdirAll(dir, 0700); err == nil {
			return dir, noop, nil
		}
	}
	dir, err := os.MkdirTemp("", "remote-standalone-certs-")
	if err != nil {
		return "", noop, err
	}
	return dir, func() { os.RemoveAll(dir) }, nil
}

func detectLANIPv4() string {
	ifaces, _ := net.Interfaces()
	var fallback string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := iface.Addrs()
		for _, addr := range addrs {
			ipnet, ok := addr.(*net.IPNet)
			if !ok || ipnet.IP.IsLoopback() {
				continue
			}
			v4 := ipnet.IP.To4()
			if v4 == nil {
				continue
			}
			if v4[0] == 10 ||
				(v4[0] == 172 && v4[1] >= 16 && v4[1] <= 31) ||
				(v4[0] == 192 && v4[1] == 168) {
				return v4.String()
			}
			if fallback == "" {
				fallback = v4.String()
			}
		}
	}
	return fallback
}

func main() {
	// 无参数（典型场景：直接双击 exe，会弹出一个 console 窗口）默认进 share 协助端模式，
	// 方便非命令行用户一键起协助端、看协助码。命令行完整用法见 `remote --help`。
	if len(os.Args) < 2 {
		log.Printf("remote-assist %s", version.Info())
		fmt.Println("（无参数启动 → 默认 share 协助端模式；命令行用法见 `remote --help`）")
		runShare(nil)
		return
	}

	log.Printf("remote-assist %s", version.Info())

	switch os.Args[1] {
	case "share":
		runShare(os.Args[2:])
	case "help":
		runHelp(os.Args[2:])
	case "--version", "-version", "version":
		fmt.Printf("remote-assist %s\n", version.Info())
		return
	case "skill":
		runSkill(os.Args[2:])
		return
	case "service":
		if err := runServiceCommand(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "service:", err)
			os.Exit(1)
		}
		return
	case "upgrade-stage", "upgrade-finalize":
		if err := runUpgradeCommand(os.Args[1], os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "upgrade helper:", err)
			os.Exit(1)
		}
		return
	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n\n", os.Args[1])
		printUsage()
		os.Exit(1)
	}
}

func runShare(args []string) {
	fs := flag.NewFlagSet("share", flag.ExitOnError)
	server := fs.String("server", defaultRelayServer(), "Relay server address (host 或 host:port；省略端口时默认 8443)。不写 --server、也没设 REMOTE_RELAY_SERVER 时按节点列表自动选节点；写了就只连它")
	sshAddr := fs.String("ssh", "127.0.0.1:22", "Local SSH address")
	newInstance := fs.Bool("new-instance", false, "Start an additional independent share with a new assist code")
	insecure := fs.Bool("insecure", true, "Skip TLS verification (default true: built-in relay uses a self-signed cert). WARNING: default also skips verification for public/CA relays — transport identity is NOT authenticated; security then relies on tool-channel AEAD + SSH host-key. Use --insecure=false to enforce.")
	caFile := fs.String("ca", "", "CA certificate file")
	trustNewCert := fs.Bool("trust-new-cert", false, "Accept a relay certificate whose fingerprint differs from the one recorded on first connect, and re-pin it. Use after the relay legitimately regenerated its cert.")
	plain := fs.Bool("plain", false, "Use plain TCP (insecure, for dev only)")
	transport := fs.String("transport", client.TransportAuto, "Relay transport: auto (race TCP and QUIC in parallel, prefer QUIC with a 150ms grace so QUIC datagrams stay available for desktop streaming), tcp, quic")
	p2pMode := fs.String("p2p", "auto", "P2P mode: disabled, auto, required")
	stunServer := fs.String("stun", "", "STUN server for P2P and UDP relay fallback (default: relay:3478); relay-advertised and built-in public STUN servers are also tried in parallel for address discovery")
	bindIP := fs.String("bind-ip", "", "Bind UDP to specific IP (bypass TUN proxy auto-detection)")
	rootDir := fs.String("root", "", "Optional: limit file tools to this subtree (empty = no limit). Guards against slips, NOT a security boundary — exec is not confined by it.")
	allowExec := fs.String("allow-exec", "", "Comma-separated exec basename allowlist (empty = no restriction beyond deny)")
	allowPTY := fs.Bool("allow-pty", false, "Enable the real terminal (PTY) for the helper. Off by default, like --enable-desktop: a shell inside a PTY can run any command, so it bypasses --allow-exec, --deny-exec and --root. Add --allow-pty only when you accept that those guards no longer constrain the helper.")
	denyExec := fs.String("deny-exec", "rm,shutdown,reboot,mkfs,dd", "Comma-separated exec basename denylist")
	elevate := fs.Bool("elevate", false, "Windows: request UAC elevation on startup via ShellExecuteW runas")
	unsafeExec := fs.Bool("unsafe-exec", false, "DANGER: drop the exec deny/allow lists, letting any command run")
	standalone := fs.Bool("standalone", false, "Embed relay in-process and listen on --standalone-listen; share connects to loopback. For LAN-only scenarios where no external relay is available.")
	standaloneListen := fs.String("standalone-listen", ":8443", "Standalone mode: address relay listens on (use :port to listen on all interfaces)")
	noAuth := fs.Bool("no-auth", false, "Standalone mode: use a fixed code instead of random generation, so the help side needs no --code. DANGER: any device that can reach this relay can connect and control this machine. Use ONLY on a fully trusted private LAN.")
	codeFile := fs.String("code-file", "", "Write assist code + expiry as JSON to this file once registered (for host programs to read instead of parsing stdout)")
	codeFileMirror := fs.String("code-file-mirror", "", "Internal (make-before-break upgrade): additionally mirror the assist code JSON here, so a prior --code-file path keeps refreshing after an in-channel upgrade")
	relayHint := fs.String("relay-hint", "", "Internal (in-channel upgrade): the relay the previous share was on; tried first when picking a node from the relay list. Ignored when --server or REMOTE_RELAY_SERVER is set")
	enableDesktop := fs.Bool("enable-desktop", false, "Allow the helper to view this machine's screen and inject mouse/keyboard input (screen_capture + input tools). Off by default: without it the helper cannot see or control the screen. When on, the console prints a warning the first time each helper session views the screen and the first time it controls the mouse/keyboard. A self-update keeps this flag (the restarted share carries the same command line); an in-channel upgrade from the web UI turns it off because that share runs without a visible console. Windows / Linux (X11) / macOS; must be started in a logged-in interactive graphical session (not a service); the lock screen and elevated/UAC windows are not controllable.")
	logFile := logFileFlag(fs)
	minProto := fs.String("min-proto", "", "Minimum acceptable tool protocol version. Default 2 refuses to talk to 0.0.x clients; pass 1 to allow falling back to the legacy v1 channel (disables AAD binding, sealed-args enforcement and anti-replay — trusted networks only). Old clients do not have this flag, so it must be set on this (newer) side.")
	selfUpdateMode := fs.String("self-update", "off", "Self-update mode: off (default), stage (download and verify a newer relay-announced build, used on next start) or auto (also switch to it when no assist session is active — service mode restarts the service, keeping the assist code when the relay has not restarted; a regular share replaces itself and prints the new code). Requires the relay to announce --auto-update with a sha256.")

	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "Share mode - allow others to assist you\n\n")
		fmt.Fprintf(os.Stderr, "Usage:\n")
		fmt.Fprintf(os.Stderr, "  %s share [options]\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "Options:\n")
		fs.PrintDefaults()
		fmt.Fprintf(os.Stderr, "\n")
	}
	// 以下是内部旗标，不注册为 flag，必须在 fs.Parse 之前预先剥离，否则
	// flag.ExitOnError 会因"flag provided but not defined"直接 os.Exit(2)。
	hasElevatedChild := false
	isUpgradeSuccessor := false
	isServiceManaged := false
	clean := make([]string, 0, len(args))
	for _, a := range args {
		switch a {
		case "--elevated-child":
			hasElevatedChild = true
		case upgradeSuccessorFlag:
			isUpgradeSuccessor = true
		case serviceManagedFlag:
			isServiceManaged = true
		default:
			clean = append(clean, a)
		}
	}
	args = clean

	fs.Parse(args)
	rejectPositionalArgs(fs, "share")
	// 自动模式（spec 6.1）：没指定 relay 时按节点列表选节点；指定了时只学它转发的列表。要在下面还原升级隔离的 HOME 之前取。
	relayMode := newShareRelay(fs, *standalone, *plain, isUpgradeSuccessor, *relayHint)
	// 参数校验紧跟 parse：非法取值要在任何启动输出和副作用之前就退出。
	*minProto = normalizeMinProto(*minProto)

	resolveTLSVerify(fs, insecure, *caFile)

	*server = client.NormalizeServerAddr(*server) // 无端口补默认 :8443（standalone 走 loopback 不受影响）

	// 日志文件（spec 6.8）：参数校验过了再开，之后面向用户的输出、log 的输出都再写一份进去。
	closeLog := openLogFile(fs, *logFile, "share")
	defer closeLog()

	if *unsafeExec {
		fmt.Fprint(stderrLog(), "\033[1;31m!!! DANGER: --unsafe-exec drops the exec deny/allow lists.\nAny command can run, including rm / shutdown / mkfs.\nAborting in 5 seconds — press Ctrl+C to abort.\033[0m\n")
		for i := 5; i > 0; i-- {
			fmt.Fprintf(stderrLog(), "%d... ", i)
			time.Sleep(time.Second)
		}
		fmt.Fprintln(stderrLog())
	}

	// share 由本机用户主动发起、凭协助码授权，信任边界是“协助码交给谁”。--root 是可选的
	// 防手滑护栏，不是安全边界（exec 不受其约束），故默认不限制。
	if *rootDir == "" {
		fmt.Fprintln(stderrLog(), "File access: unrestricted (--root <dir> limits file tools to a subtree)")
	} else {
		fmt.Fprintf(stderrLog(), "File access: file tools limited to %s (exec is NOT limited by --root)\n", *rootDir)
	}

	sbCfg := agent.SandboxConfig{
		Root:       *rootDir,
		AllowExec:  splitCSV(*allowExec),
		DenyExec:   splitCSV(*denyExec),
		UnsafeExec: *unsafeExec,
	}

	if *elevate && !hasElevatedChild {
		if err := agent.RelaunchElevated(); err != nil {
			fmt.Fprintf(stderrLog(), "Elevation failed: %v\nContinuing without elevation.\n", err)
		}
	}

	if hasElevatedChild || agent.IsElevated() {
		fmt.Fprintln(stdoutLog(), "Running as: ELEVATED")
	} else if u, err := user.Current(); err == nil {
		fmt.Fprintf(stdoutLog(), "Running as: %s (non-elevated)\n", u.Username)
	} else {
		fmt.Fprintln(stdoutLog(), "Running as: unknown (non-elevated)")
	}
	// 服务监管的 share 用服务专用锁（与用户手工 share 互不排斥）；它也可能带着
	// --upgrade-successor（服务模式升级走 stop→start，不经过 make-before-break，
	// 该组合只会在旧版本留下的参数里出现，按普通服务 share 处理即可）。
	lockDaemon := isServiceManaged
	if !*newInstance || lockDaemon {
		if isUpgradeSuccessor {
			// make-before-break：new 必须先上线，但 old 此时仍持有标准锁。交接门锁
			// 会挡住第三个默认 share，直到 new 在 old 退出后取得标准锁。
			begin := client.BeginShareInstanceLockHandover
			if lockDaemon {
				begin = client.BeginServiceInstanceLockHandover
			}
			handover, err := begin()
			if err != nil {
				log.Fatalf("Error: %v", err)
			}
			acquired := make(chan io.Closer, 1)
			defer func() {
				select {
				case instanceLock := <-acquired:
					_ = instanceLock.Close()
				default:
				}
			}()
			go func() {
				result := <-handover
				if result.Err != nil {
					log.Fatalf("Error: 接管 share 单实例锁失败: %v", result.Err)
				}
				// 先放出交接门锁，再登记主锁：门锁挡住的是「另一个普通启动」，主锁已经
				// 在自己手上，之后放行不会让别人抢到。
				if result.Gate != nil {
					_ = result.Gate.Close()
				}
				acquired <- result.Lock
				// 拿到标准锁 == old 已退出，HOME/USERPROFILE 的升级隔离到此结束，
				// 还原成真实家目录，随后解绑临时日志句柄并清净升级暂存目录。
				announceRestoredUpgradeHome()
				cleanupUpgradeStageDir()
			}()
		} else {
			instanceLock, err := client.AcquireShareInstanceLockFor(lockDaemon)
			if err != nil {
				log.Fatalf("Error: %v", err)
			}
			defer instanceLock.Close()
		}
	} else if isUpgradeSuccessor {
		// --new-instance 的继任者不参与锁交接，可立即还原 HOME；但暂存目录（含握手期所需的
		// code.json、new.pid 与候选二进制）必须等到 oldPID 真正退出（升级已 commit）后才清理。
		announceRestoredUpgradeHome()
		cleanupUpgradeStageDirAfterOldExit()
	}

	// Standalone (LAN) 模式：进程内启动 relay，share 连 loopback；
	// LAN 上其他人通过 LAN IP 直连这个 relay，不依赖任何外部服务器。
	if *standalone {
		_, listenPort, err := net.SplitHostPort(*standaloneListen)
		if err != nil || listenPort == "" {
			log.Fatalf("invalid --standalone-listen %q: %v", *standaloneListen, err)
		}
		// 进程内 relay 走 TLS（临时自签证书），让 help 端连 standalone 与连公网 relay
		// 命令完全一致（默认 --insecure=true 跳过自签校验），消除原先必须 --plain 的陷阱。
		if *plain {
			fmt.Fprintln(stderrLog(), "standalone mode: ignoring --plain; embedded relay uses TLS with a self-signed cert so the help side needs no special flag")
			*plain = false
		}
		certDir, cleanupCerts, err := standaloneCertDir()
		if err != nil {
			log.Fatalf("standalone: prepare cert dir failed: %v", err)
		}
		defer cleanupCerts()
		certFile := filepath.Join(certDir, "server.crt")
		keyFile := filepath.Join(certDir, "server.key")
		fresh, err := crypto.LoadOrCreateSelfSignedCert(certFile, keyFile)
		if err != nil {
			cleanupCerts() // log.Fatalf 会 os.Exit 跳过 defer，手动兜底清理
			log.Fatalf("standalone: generate self-signed cert failed: %v", err)
		}
		if fresh {
			fmt.Fprintf(stderrLog(), "standalone: 已在 %s 生成自签证书；此前连过本机的 help 端会看到「指纹变了」，需要加 --trust-new-cert 重新信任。\n", certDir)
		}
		relayCfg := standaloneRelayConfig{
			ListenAddr:  *standaloneListen,
			TLSCertFile: certFile,
			TLSKeyFile:  keyFile,
			CodeTTL:     30 * time.Minute,
			CodeMaxAge:  24 * time.Hour, // 与独立 relay 默认一致：码绝对寿命上限，限制泄露窗口
			CodeLength:  12,
			NoAuth:      *noAuth,
		}
		if *noAuth {
			fmt.Fprintln(stderrLog(), "\033[1;31m!!! WARNING: NO-AUTH mode enabled. Any device that can reach this relay can connect and fully control this machine (exec, read/write files). Use ONLY on a fully trusted private LAN.\033[0m")
		}
		relaySrv, err := newStandaloneRelay(relayCfg)
		if err != nil {
			cleanupCerts() // log.Fatalf 会 os.Exit 跳过 defer，手动兜底清理
			log.Fatalf("standalone relay init failed: %v", err)
		}
		go func() {
			if err := relaySrv.StartWithContext(context.Background()); err != nil {
				cleanupCerts() // 后台 goroutine 内 log.Fatalf 直接 os.Exit，主 goroutine 的 defer 不会执行，手动兜底清理
				log.Fatalf("standalone relay error: %v", err)
			}
		}()

		// share 端连 loopback，走 TLS + insecure（自签证书）；外部 LAN 用户连 LAN IP
		*server = "127.0.0.1:" + listenPort
		*insecure = true      // 自签证书：share 与 help 两端都跳过校验
		*p2pMode = "disabled" // standalone 内部不用 P2P
		*stunServer = ""

		lanIP := detectLANIPv4()
		fmt.Fprintln(stdoutLog())
		fmt.Fprintln(stdoutLog(), "================ standalone (LAN) mode ================")
		if lanIP != "" {
			fmt.Fprintf(stdoutLog(), "Relay (TLS, self-signed) listening at: %s:%s (LAN reachable)\n", lanIP, listenPort)
			if *noAuth {
				fmt.Fprintf(stdoutLog(), "NO-AUTH mode: help side needs no --code:\n")
				fmt.Fprintf(stdoutLog(), "    remote help --server %s:%s --no-auth --p2p disabled\n", lanIP, listenPort)
				fmt.Fprintf(stdoutLog(), "Or tell your AI agent: connect(server=\"%s:%s\", no_auth=true)\n", lanIP, listenPort)
			} else {
				fmt.Fprintf(stdoutLog(), "Help side connects exactly like a normal relay (no --plain needed):\n")
				fmt.Fprintf(stdoutLog(), "    remote help --server %s:%s --code <code> --p2p disabled\n", lanIP, listenPort)
				fmt.Fprintf(stdoutLog(), "Or tell your AI agent: \"协助码 <code> 在 %s:%s\" (connect tool overrides server).\n", lanIP, listenPort)
			}
			fmt.Fprintf(stdoutLog(), "    (self-signed cert covers localhost only — on LAN keep the default --insecure=true; --insecure=false will fail)\n")
		} else {
			fmt.Fprintf(stdoutLog(), "Relay (TLS, self-signed) listening at: 0.0.0.0:%s (LAN IP auto-detect failed; find this host's LAN IP manually)\n", listenPort)
		}
		fmt.Fprintln(stdoutLog(), "=======================================================")
		fmt.Fprintln(stdoutLog())
	}

	// Derive STUN server if not specified（自动模式下不推导，见 shareRelay.stun）
	*stunServer = relayMode.stun(*stunServer, *server)

	if !client.ValidTransport(*transport) {
		log.Fatalf("Error: invalid --transport %q (want auto, tcp or quic)", *transport)
	}
	cfg := &client.Config{
		ServerAddr:   *server,
		InsecureSkip: *insecure,
		CAFile:       *caFile,
		UseTLS:       !*plain,
		P2PMode:      *p2pMode,
		STUNServer:   *stunServer,
		BindIP:       *bindIP,
		TrustNewCert: *trustNewCert,
		MinProto:     *minProto,
		Transport:    *transport,
	}

	// 新进程启动后异步清理上一代旧 exe 备份与同目录残留 .selfupdate.lock / .old-*。
	startPendingOldCleanup(selfUpdateTarget())
	stopGraceful := startGracefulExitListener(isServiceManaged, func() {
		selfUpdateExit(closeLog, 0)
	})
	defer stopGraceful()

	share := client.NewShareModeWithDaemon(cfg, *sshAddr, *newInstance, isServiceManaged, sbCfg, *codeFile, *codeFileMirror)
	relayMode.apply(share)
	// 自升级：默认关闭；开启后由 relay 下发的 UpdateInfo 触发下载。服务 share 换文件后
	// 以专用退出码退出、由服务监管重启到新版并当场清净旧备份；普通 share 换文件后拉起继任者
	// 并由继任者等本进程退出后秒删旧备份。
	suMode, suErr := selfupdate.ParseMode(*selfUpdateMode)
	if suErr != nil {
		fmt.Fprintf(stderrLog(), "Error: %v\n", suErr)
		os.Exit(2)
	}
	if suMode != selfupdate.ModeOff {
		// standalone / no-auth / plain 是临时或排障场景，自动重启只会添乱：只提示不下载。
		switch {
		case *standalone || *noAuth || *plain:
			fmt.Fprintln(stderrLog(), "自升级在 --standalone / --no-auth / --plain 下不可用，已忽略 --self-update")
		default:
			if target := selfUpdateTarget(); target != "" {
				var beforeExit func(backupPath string) error
				if !isServiceManaged {
					beforeExit = func(backupPath string) error {
						return spawnShareSuccessor(target, os.Getpid(), backupPath)
					}
				}
				fmt.Fprintln(stderrLog(), selfupdate.Describe(suMode, true))
				apply := switchApply(suMode, target, beforeExit)
				// auto 换好文件后主动退出：Windows 服务 share 以退出码 42 通知 Session 0 宿主完整重启服务
				// 并清理旧 exe；Linux systemd 服务以 0 正常退出交由 Restart=always 拉起新版；普通 share
				// 以 0 交棒给已拉起的继任者秒删旧 exe。stage 不退出（下次启动生效）。
				var onExit func()
				if suMode == selfupdate.ModeAuto {
					exitCode := 0
					if runtime.GOOS == "windows" && isServiceManaged {
						exitCode = selfUpdateServiceRestartExitCode
					}
					onExit = func() { selfUpdateExit(closeLog, exitCode) }
				}
				if r := newSelfUpdateRunner(suMode, isServiceManaged, share.Idle, apply, onExit); r != nil {
					share.SetSelfUpdate(r)
					go r.Run(context.Background())
				}
			}
		}
	}
	// 远程桌面（看屏 + 键鼠注入）必须由被控端显式 --enable-desktop 开启：默认开启会让被协助方在不知情时被看屏、被操控。
	share.SetEnableDesktop(*enableDesktop)
	// 真终端（PTY）默认关闭，需被控端显式 --allow-pty 开启；开放后 shell 会绕过
	// --allow-exec / --deny-exec / --root 等护栏。
	share.SetAllowPTY(*allowPTY)
	// 用户直接结束 share（Ctrl+C、关控制台窗口、systemd stop）时也要把仍按住的键抬起来：
	// 会话收尾的 defer 在 Run 的无限循环里跑不到，强杀则连信号都没有。仅启用桌面控制时才安装，
	// 避免给未启用桌面的 share 进程增加多余的信号拦截。
	if *enableDesktop {
		installExitInputRelease()
	}
	code, expiresAt, err := share.Run()
	if err != nil {
		log.Fatalf("Error: %v", err)
	}

	if expiresAt.IsZero() {
		fmt.Fprintf(stdoutLog(), "\nSession ended. Code %s is no longer valid\n", code)
		return
	}
	fmt.Fprintf(stdoutLog(), "\nSession ended. Code %s expired at %s\n", code, expiresAt.Local().Format("2006-01-02 15:04:05"))
}

func runHelp(args []string) {
	fs := flag.NewFlagSet("help", flag.ExitOnError)
	server := fs.String("server", defaultRelayServer(), "Relay server address (host 或 host:port；省略端口时默认 8443)。不写 --server、也没设 REMOTE_RELAY_SERVER 时按节点列表找发这个协助码的节点；写了就只连它")
	code := fs.String("code", "", "Assist code (required)")
	listenAddr := fs.String("listen", "127.0.0.1:2222", "Local listen address")
	insecure := fs.Bool("insecure", true, "Skip TLS verification (default true: built-in relay uses a self-signed cert). WARNING: default also skips verification for public/CA relays — transport identity is NOT authenticated; security then relies on tool-channel AEAD + SSH host-key. Use --insecure=false to enforce.")
	caFile := fs.String("ca", "", "CA certificate file")
	trustNewCert := fs.Bool("trust-new-cert", false, "Accept a relay certificate whose fingerprint differs from the one recorded on first connect, and re-pin it. Use after the relay legitimately regenerated its cert.")
	plain := fs.Bool("plain", false, "Use plain TCP (insecure, for dev only)")
	transport := fs.String("transport", client.TransportAuto, "Relay transport: auto (race TCP and QUIC in parallel, prefer QUIC with a 150ms grace so QUIC datagrams stay available for desktop streaming), tcp, quic")
	p2pMode := fs.String("p2p", "auto", "P2P mode: disabled, auto, required")
	stunServer := fs.String("stun", "", "STUN server for P2P and UDP relay fallback (default: relay:3478); relay-advertised and built-in public STUN servers are also tried in parallel for address discovery")
	bindIP := fs.String("bind-ip", "", "Bind UDP to specific IP (bypass TUN proxy auto-detection)")
	noAuthHelp := fs.Bool("no-auth", false, "Connect without an assist code (use with --no-auth share/relay). DANGER: any device that can reach the relay can connect. Use ONLY on a fully trusted private LAN.")
	minProtoHelp := fs.String("min-proto", "", "Minimum acceptable tool protocol version. Default 2 refuses to talk to 0.0.x clients; pass 1 to allow falling back to the legacy v1 channel (disables AAD binding, sealed-args enforcement and anti-replay — trusted networks only). Old clients do not have this flag, so it must be set on this (newer) side.")
	mcpStdio := fs.Bool("mcp-stdio", false, "Run as an MCP stdio server for any MCP-capable AI agent (Claude Code, Codex, Doubao, ...)")
	selfUpdateHelp := fs.String("self-update", "off", "Self-update mode: off (default), stage (download and verify a newer relay-announced build, used on next start) or auto (also switch when idle). Under --mcp-stdio auto is downgraded to stage: replacing this process would drop the MCP connection.")
	logFileHelp := logFileFlag(fs)
	legacySSH := fs.Bool("legacy-ssh", false, "Force original SSH tunnel mode (default if --mcp-stdio not set)")

	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "Help mode - assist someone else\n\n")
		fmt.Fprintf(os.Stderr, "Usage:\n")
		fmt.Fprintf(os.Stderr, "  %s help --code <code> [options]\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "Options:\n")
		fs.PrintDefaults()
		fmt.Fprintf(os.Stderr, "\n")
	}
	fs.Parse(args)
	rejectPositionalArgs(fs, "help")
	// 自动模式（spec 6.1）：没指定 relay 时按协助码首位找节点（spec 6.4）。
	relayMode := newHelpRelay(fs, *plain)
	*minProtoHelp = normalizeMinProto(*minProtoHelp)

	resolveTLSVerify(fs, insecure, *caFile)

	if *noAuthHelp && *code == "" {
		*code = proto.NoAuthCode
	}

	if *code == "" && !*mcpStdio {
		fmt.Fprintf(os.Stderr, "Error: --code is required (or use --mcp-stdio for bootstrap mode where the AI agent supplies the code via the connect tool, or use --no-auth for trusted LANs)\n\n")
		fs.Usage()
		os.Exit(1)
	}

	if *mcpStdio && *legacySSH {
		fmt.Fprintln(os.Stderr, "Error: --mcp-stdio and --legacy-ssh are mutually exclusive")
		os.Exit(1)
	}

	// 日志文件（spec 6.8）：参数校验过了再开，之后面向用户的输出、log 的输出都再写一份进去。
	closeLog := openLogFile(fs, *logFileHelp, "help")
	defer closeLog()
	if *noAuthHelp {
		fmt.Fprintln(stderrLog(), "\033[1;31m!!! WARNING: NO-AUTH mode. Any device that can reach the relay can connect and control the remote share side. Use ONLY on a fully trusted private LAN.\033[0m")
	}

	*server = client.NormalizeServerAddr(*server) // 无端口补默认 :8443

	if !client.ValidTransport(*transport) {
		log.Fatalf("Error: invalid --transport %q (want auto, tcp or quic)", *transport)
	}
	cfg := &client.Config{
		ServerAddr:           *server,
		InsecureSkip:         *insecure,
		CAFile:               *caFile,
		UseTLS:               !*plain,
		P2PMode:              *p2pMode,
		STUNServer:           *stunServer,
		BindIP:               *bindIP,
		TrustNewCert:         *trustNewCert,
		MinProto:             *minProtoHelp,
		Transport:            *transport,
		FrontendCapabilities: splitCaps(os.Getenv(frontendCapsEnv)),
	}

	suMode, suErr := selfupdate.ParseMode(*selfUpdateHelp)
	if suErr != nil {
		fmt.Fprintf(stderrLog(), "Error: %v\n", suErr)
		os.Exit(2)
	}
	if suMode == selfupdate.ModeAuto {
		if *mcpStdio {
			fmt.Fprintln(stderrLog(), "注意：--mcp-stdio 下 --self-update=auto 会降级为 stage：替换本进程会断开 MCP 连接；下载的新版在下次启动生效")
		} else {
			fmt.Fprintln(stderrLog(), "注意：help 端只下载暂存、不自动切换（替换本进程会断开当前 SSH 会话）；下载的新版在下次启动生效")
		}
		suMode = selfupdate.ModeStage
	}
	if suMode != selfupdate.ModeOff && (*plain || *noAuthHelp) {
		fmt.Fprintln(stderrLog(), "自升级在 --plain / --no-auth 下不可用，已忽略 --self-update")
		suMode = selfupdate.ModeOff
	}

	var suRunner *selfupdate.Runner
	if suMode != selfupdate.ModeOff {
		fmt.Fprintln(stderrLog(), selfupdate.Describe(suMode, true))
		// help 只暂存、不让位：替换正在运行的协助进程会断掉 SSH/MCP 会话，用户看不到新版，
		// 收益也有限。auto 在此已降级为 stage（下载暂存，下次启动生效），onExit 恒为 nil。
		// stage 语义下 Runner 从不查询 IsIdle（只在 auto 的空闲切换里用），给恒 true 兜底。
		apply := switchApply(selfupdate.ModeStage, selfUpdateTarget(), nil)
		suRunner = newSelfUpdateRunner(suMode, false, func() bool { return true }, apply, nil)
	}
	run := newHelpRunner(cfg, *code, *listenAddr, *mcpStdio, relayMode, suRunner)
	if err := run(); err != nil {
		reportHelpFailure(err, *mcpStdio, closeLog)
		os.Exit(1)
	}
	if *mcpStdio {
		return
	}

	fmt.Fprintln(stdoutLog(), "\nSession ended.")
}

// newHelpRunner 按参数建 help 并接上自动模式（spec 6.1）：先按 relay 方式补全 cfg 里的 P2P 配置（helpRelay.configure），
// 再建 help。--mcp-stdio 没给协助码时等 AI agent 用 connect 工具给，给了就直接连；不带 --mcp-stdio 是命令行协助（SSH 隧道）。
// suRunner 非 nil 时注入自升级执行器（--self-update）。返回的函数阻塞跑完整个会话。
func newHelpRunner(cfg *client.Config, code, listenAddr string, mcpStdio bool, relayMode helpRelay, suRunner *selfupdate.Runner) func() error {
	relayMode.configure(cfg)
	switch {
	case mcpStdio && code == "":
		boot := client.NewHelpMCPBootstrap(cfg)
		relayMode.apply(boot) // 之后不带 server 的 connect 按协助码找节点
		if suRunner != nil {
			boot.SetSelfUpdate(suRunner)
		}
		return func() error { return boot.Run(context.Background()) }
	case mcpStdio:
		help := client.NewHelpModeMCP(cfg, code)
		relayMode.apply(help)
		if suRunner != nil {
			help.SetSelfUpdate(suRunner)
		}
		return help.Run
	default:
		help := client.NewHelpMode(cfg, code, listenAddr)
		relayMode.apply(help)
		if suRunner != nil {
			help.SetSelfUpdate(suRunner)
		}
		return help.Run
	}
}

// reportHelpFailure 把 help 异常结束的原因打到 stderr、也写进日志文件（spec 6.8），再关掉日志文件：调用方随后 os.Exit，
// 不跑 defer。
func reportHelpFailure(err error, mcp bool, closeLog func()) {
	fmt.Fprint(stderrLog(), helpFailureText(err, mcp))
	closeLog()
}

// helpFailureText 是 help 异常结束时打到 stderr 的文字。被 relay 封禁时只给那一句话：
// 「请重新运行 / 重新 connect」在封禁期内无效，留着只会让人反复重试。
func helpFailureText(err error, mcp bool) string {
	if errors.Is(err, proto.ErrBlocked) {
		return "\n" + proto.BlockedMessage + "\n"
	}
	if mcp {
		return fmt.Sprintf("\n连接中断: %v\nMCP 通道已断开。请让 AI agent 重新调用 connect 工具重连（或重启此 MCP server）。\n", err)
	}
	return fmt.Sprintf("\n连接中断: %v\n协助会话已结束。如需继续，请重新运行 remote help（SSH 隧道断开后原 ssh 会话也需重连）。\n", err)
}

// rejectPositionalArgs 在解析后拦下任何多余的位置参数。
//
// Go 的 flag 在第一个非旗标处停止解析，剩下的全落进 fs.Args()，默认被静默忽略——
// 而这里的旗标大多是安全护栏（--root / --allow-exec / --deny-exec）。一旦命令行被
// 意外撕开（历史上 Windows --elevate 的空格拼接就会这样，见 internal/agent/winargs.go），
// 表现是"提权成功了，但白名单悄悄变成空"，也就是放行一切。宁可报错退出，也不能让
// 护栏无声消失。
func rejectPositionalArgs(fs *flag.FlagSet, mode string) {
	if fs.NArg() == 0 {
		return
	}
	fmt.Fprintf(os.Stderr, "Error: unexpected argument %q after the %s options: %v\n",
		fs.Arg(0), mode, fs.Args())
	fmt.Fprintf(os.Stderr, "Options must all start with '-'; a value containing spaces needs quoting.\n"+
		"Refusing to continue: flags after this point were ignored, which can silently disable --root / --allow-exec / --deny-exec.\n\n")
	fs.Usage()
	os.Exit(2)
}

// frontendCapsEnv 是持有前端页面的进程（web UI）声明「页面支持哪些流能力」的环境变量。
// 必须用环境变量而非命令行旗标：flag.ExitOnError 遇到未注册旗标会直接 os.Exit(2)，于是
// 「新 GUI + 旧 cli」一旦带了新旗标就每次启动即退出。环境变量旧 cli 不认识，读不到就是空，
// 行为与改造前一致（指令参数只加在新端、旧端忽略未知输入）。
const frontendCapsEnv = "REMOTE_FRONTEND_CAPS"

// splitCaps 把前端能力声明的逗号分隔串切成去空白、去空项的列表。
func splitCaps(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if v := strings.TrimSpace(p); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// resolveTLSVerify 调和 --insecure 与 --ca。
//
// --insecure 默认 true 是为了让自签证书的内置/standalone relay 开箱即用（见 0dac99c），
// 这个默认值本身要保留：relay 自动生成的自签证书 SAN 只含 localhost/127.0.0.1，而客户端
// 默认连的是裸 IP，翻转默认值会让工具开箱即坏。
//
// 但用户显式传了 --ca 就已经明确表达"我要校验"，此时继续沿用 insecure 的默认值会让
// RootCAs 被 InsecureSkipVerify 静默架空。这里按意图调和：未显式传 --insecure 时自动
// 开启校验；显式传了 --insecure=true 又给 --ca 属自相矛盾，报错而不是二选一地静默忽略。
func resolveTLSVerify(fs *flag.FlagSet, insecure *bool, caFile string) {
	if caFile == "" {
		return
	}
	explicit := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "insecure" {
			explicit = true
		}
	})
	if explicit {
		if *insecure {
			fmt.Fprintf(os.Stderr, "Error: --ca conflicts with --insecure=true; specifying a CA means certificates must be verified. Drop one of them (--insecure=false enforces verification).\n")
			os.Exit(1)
		}
		return
	}
	*insecure = false
	fmt.Fprintf(os.Stderr, "--ca given: enabling certificate verification (implies --insecure=false)\n")
}

// defaultRelayServerAddr 是内置的公网 relay 地址，未显式 --server 时使用。
// 可用环境变量 REMOTE_RELAY_SERVER 覆盖，避免换 IP 时重新编译。
// 写成变量只是为了 e2e：带 remoteassist_e2e 构建时 default_relay_e2e.go 把它换成本机地址，正式构建里没有地方改它。
var defaultRelayServerAddr = "23.95.78.14:8443"

func defaultRelayServer() string {
	if v := strings.TrimSpace(os.Getenv("REMOTE_RELAY_SERVER")); v != "" {
		return v
	}
	return defaultRelayServerAddr
}

// splitCSV 按逗号切分并去掉空字符串
func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := parts[:0]
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func printUsage() {
	fmt.Fprintf(os.Stderr, "Remote Assist CLI %s\n\n", version.Info())
	fmt.Fprintf(os.Stderr, "Usage:\n")
	fmt.Fprintf(os.Stderr, "  %s <command> [options]\n\n", os.Args[0])
	fmt.Fprintf(os.Stderr, "Commands:\n")
	fmt.Fprintf(os.Stderr, "  share     - Share your SSH access with someone\n")
	fmt.Fprintf(os.Stderr, "  help      - Help someone using their assist code\n")
	fmt.Fprintf(os.Stderr, "  service   - Manage background service (Windows LocalSystem SCM / Linux systemd)\n")
	fmt.Fprintf(os.Stderr, "  --version - Show version information\n")
	fmt.Fprintf(os.Stderr, "\nUse '%s <command> -h' for more info about a command\n", os.Args[0])
	fmt.Fprintf(os.Stderr, "\n")
}

// normalizeMinProto 校验 --min-proto，非法取值直接退出。
//
// 早退而不是回落到默认值：把 --min-proto=3 之类的手误静默当成默认值处理，用户会以为
// 自己设了什么，实际什么都没生效——而这个旗标控制的恰好是一道安全闸。
func normalizeMinProto(v string) string {
	normalized, err := proto.NormalizeMinProto(v)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: --min-proto %v\n", err)
		os.Exit(2)
	}
	return normalized
}
