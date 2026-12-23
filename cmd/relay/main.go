package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/remote-assist/tool/internal/crypto"
	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/relay"
	"github.com/remote-assist/tool/internal/relay/blocklist"
	"github.com/remote-assist/tool/internal/relay/extapi"
	"github.com/remote-assist/tool/internal/update"
	"github.com/remote-assist/tool/internal/version"
	"github.com/remote-assist/tool/pkg/relayext"
)

// defaultCodeMaxAge 协助码绝对寿命默认上限：固定码在 share 在线期间不按 TTL 过期，没有上限时
// 泄露的码就永久有效；24h 覆盖一整个工作日的长时协助，又把泄露窗口收敛到一天。--code-max-age 0 可显式关闭。
const defaultCodeMaxAge = 24 * time.Hour

type relayOptions struct {
	listenAddr          string
	certFile            string
	keyFile             string
	codeTTL             time.Duration
	codeMaxAge          time.Duration
	stateDir            string
	legacyExpiry        bool
	codeLength          int
	auditLog            string
	plain               bool
	genCerts            bool
	certsDir            string
	stunAddr            string
	quicAddr            string
	trustSourceIP       bool
	aggregateIPv6Limits bool
	limitsFile          string
	printLimits         bool
	noAuth              bool
	showVersion         bool
	latestVersion       string
	downloadURL         string
	releasePage         string
	updateSHA256         string
	autoUpdate           bool
	updateInfoFile       string
	clientUpdateSync     bool
	clientUpdateAuto     bool
	clientUpdateInterval time.Duration
	clientUpdateSources  []string
	minClientVersion    string
	outdatedRelayLimit  time.Duration
	outdatedCooldown    time.Duration
	outdatedCooldownSet bool
	advertiseSTUN       []string

	blocklistEnabled      bool
	blocklistDB           string
	blocklistThreshold    int
	blocklistWindow       time.Duration
	blocklistBanBase      time.Duration
	blocklistBanMax       time.Duration
	blocklistOffenseDecay time.Duration
	blocklistUnbanGrace   time.Duration
	blocklistMaxTracked   int
	blocklistAllowSpec    string         // --blocklist-allow 原文
	blocklistAllow        []netip.Prefix // 解析后的放行范围，空 = 不放行任何地址
	// 节点模式（--directory-url），见 relay.Config.DirectoryURL。
	directoryURL     string
	directoryRefresh time.Duration

	// 扩展接口（--ext-*），见 extHostConfig。
	extListen   string
	extKeyFile  string
	extBufferMB int
	extSpillMB  int

	// 纯浏览器应急 Web / WSS 入口（--web*），默认关闭。
	enableWeb         bool
	webListen         string
	webPlain          bool
	webAssetsDir      string
	webAllowedOrigins []string
}

func main() {
	if handled, exitCode := dispatchPlatform(os.Args[1:], os.Stdin, os.Stdout, os.Stderr); handled {
		os.Exit(exitCode)
	}

	args := os.Args[1:]
	if handled, exitCode := dispatchSubcommand(args, os.Stdout, os.Stderr); handled {
		os.Exit(exitCode)
	}
	if len(args) > 0 && args[0] == "run" {
		args = args[1:]
	}
	prepareInteractiveConsole()
	os.Exit(runForegroundRelay(args, os.Stdout, os.Stderr))
}

func runForegroundRelay(args []string, stdout, stderr io.Writer) int {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	hooks := relayHooks{
		// 只有扩展接口打开时关停才会变慢，也只有这时才允许再按一次 Ctrl+C 强制退出；没打开
		// 时与以前相同：后续信号被忽略，关停与退出前的保存照常走完。cancel 与 NotifyContext
		// 的取消函数等价（幂等），正常退出路径 defer cancel() 再次调用无副作用。
		onExtInstalled: func(h *extapi.Host) {
			allowForceExitAfterFirstStop(ctx, cancel, func() bool { return h.Sink() != nil })
		},
	}

	if err := runRelayWithHooks(ctx, args, stdout, stderr, hooks); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(stderr, "relay: %v\n", err)
		return 1
	}
	return 0
}

// forceExitHint 是允许强制退出时，收到首个停止信号后打印的提示。
const forceExitHint = "Shutting down; press Ctrl+C again to force exit (unsaved blocklist changes may be lost)"

// allowForceExitAfterFirstStop 在第一个停止信号送达（ctx 取消）后，若 slowShutdown 报告关停
// 会变慢（扩展接口已打开：要排空连接、收尾事件日志，最长约 20 秒），就打印一行提示并调用
// stop 恢复系统默认的信号处置：NotifyContext 的 stop 会注销信号转发，此后再有 Ctrl+C /
// SIGTERM 按默认处置立即终止进程，前台用户有一条立即退出的通道。代价与强杀相同——跳过
// 退出前的名单保存，事件日志下次启动按崩溃恢复。
//
// slowShutdown 报告 false 时什么也不做：关停与以前一样很快完成，后续信号照旧被忽略，不会
// 打断退出前的保存。
func allowForceExitAfterFirstStop(ctx context.Context, stop func(), slowShutdown func() bool) {
	go func() {
		<-ctx.Done()
		if !slowShutdown() {
			return
		}
		log.Print(forceExitHint)
		stop()
	}()
}

// relayHooks 是 runRelayWithHooks 的可选回调，均可为 nil。
type relayHooks struct {
	// onReady 在 relay 开始接受连接时调用（见 relay.Server.StartWithContextReady）。
	onReady func()
	// onExtInstalled 在扩展接口装配成功后、relay 启动之前调用一次；装配失败或没有开启时不调用。
	onExtInstalled func(h *extapi.Host)
}

func runRelay(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	return runRelayWithReady(ctx, args, stdout, stderr, nil)
}

func runRelayWithReady(ctx context.Context, args []string, stdout, stderr io.Writer, onReady func()) error {
	return runRelayWithHooks(ctx, args, stdout, stderr, relayHooks{onReady: onReady})
}

func runRelayWithHooks(ctx context.Context, args []string, stdout, stderr io.Writer, hooks relayHooks) error {
	opts, err := parseRelayOptions(args, stderr)
	if err != nil {
		return err
	}
	if opts.showVersion {
		fmt.Fprintf(stdout, "relay-server %s\n", version.Info())
		fmt.Fprintf(stdout, "capabilities: %s\n", extCapabilityMarker)
		return nil
	}
	if opts.printLimits {
		fmt.Fprintln(stdout, relay.DefaultLimits().JSON())
		return nil
	}
	if opts.genCerts {
		return generateCerts(opts.certsDir, stdout)
	}

	limits := relay.DefaultLimits()
	if opts.limitsFile != "" {
		limits, err = relay.LoadLimitsFile(opts.limitsFile)
		if err != nil {
			return fmt.Errorf("invalid limits file %s: %w", opts.limitsFile, err)
		}
	}

	updateInfo, err := resolveUpdateInfo(opts)
	if err != nil {
		return err
	}
	// 自升级字段写了却不会下发：只告警不拒启。这类配置错误最坏的结果是「客户端收不到
	// 自升级」，为它让整台 relay 起不来、所有客户端都连不上，代价完全不成比例。
	for _, warn := range updateAnnouncementWarnings(opts) {
		log.Printf("WARNING: %s", warn)
	}

	bl, devBl, blRecords := openBlocklist(opts)
	if blRecords != nil {
		// 先注册、后执行：两本名单都关闭（最后一次写盘）之后才关记录。
		defer func() {
			if err := blRecords.Close(); err != nil {
				log.Printf("blocklist records close failed: %v", err)
			}
		}()
	}
	if bl != nil {
		defer func() {
			if err := bl.Close(); err != nil {
				log.Printf("blocklist close failed: %v", err)
			}
		}()
	}
	if devBl != nil {
		defer func() {
			if err := devBl.Close(); err != nil {
				log.Printf("device blocklist close failed: %v", err)
			}
		}()
	}
	cfg := newRelayConfig(opts, limits, updateInfo)
	cfg.Blocklist, cfg.DeviceBlocklist = bl, devBl

	if opts.noAuth {
		log.Printf("WARNING: NO-AUTH mode enabled. Any device that can reach this relay can connect and fully control the share side. Use ONLY on a fully trusted private LAN.")
	}
	if err := configureTLS(cfg, opts); err != nil {
		return err
	}

	server, err := relay.NewServer(cfg)
	if err != nil {
		return fmt.Errorf("create server: %w", err)
	}

	log.Printf("Relay server version: %s", version.Info())
	if cfg.Update.LatestVersion != "" {
		log.Printf("Update notice: latest client version %s, download %s", cfg.Update.LatestVersion, cfg.Update.DownloadURL)
	} else {
		log.Printf("Update notice: disabled")
	}
	if cfg.MinClientVersion != "" {
		// 打印实际生效的值：零值在 Server 里回落到默认 30m/5m，直接打印 0s 会误导运维。
		limit := cfg.OutdatedRelayLimit
		if limit <= 0 {
			limit = relay.DefaultOutdatedRelayLimit
		}
		cooldown := cfg.OutdatedCooldown
		if !cfg.OutdatedCooldownSet {
			cooldown = relay.DefaultOutdatedCooldown
		}
		log.Printf("Outdated client policy: min=%s relay-limit=%s cooldown=%s (P2P direct unrestricted)",
			cfg.MinClientVersion, limit, cooldown)
	}
	if opts.plain {
		log.Printf("WARNING: Running in plain mode (INSECURE - for development only)")
	}
	if hc, ok := extHostConfig(opts); ok {
		if h, err := extapi.Install(server, hc); err != nil {
			log.Printf("WARNING: extension API disabled: %v", err)
		} else {
			log.Printf("Extension API enabled on %s (key file: %s)", hc.Listen, hc.KeyFile)
			if hooks.onExtInstalled != nil {
				hooks.onExtInstalled(h)
			}
		}
	}
	if err := server.StartWithContextReady(ctx, hooks.onReady); err != nil {
		return fmt.Errorf("server: %w", err)
	}
	return nil
}

// newRelayConfig 把解析好的参数转成 relay.Config（TLS 证书路径可能随后由 configureTLS 补上）。
func newRelayConfig(opts relayOptions, limits relay.Limits, updateInfo proto.UpdateInfo) *relay.Config {
	return &relay.Config{
		ListenAddr:            opts.listenAddr,
		TLSCertFile:           opts.certFile,
		TLSKeyFile:            opts.keyFile,
		CodeTTL:               opts.codeTTL,
		CodeMaxAge:            opts.codeMaxAge,
		StateDir:              opts.stateDir,
		LegacyCodeExpiry:      opts.legacyExpiry,
		CodeLength:            opts.codeLength,
		AuditLogFile:          opts.auditLog,
		UseTLS:                !opts.plain,
		STUNListenAddr:        opts.stunAddr,
		QUICListenAddr:        opts.quicAddr,
		NoAuth:                opts.noAuth,
		DisableSourceIPLimits: !opts.trustSourceIP,
		AggregateIPv6Limits:   opts.aggregateIPv6Limits,
		Limits:                limits,
		Update:                updateInfo,
		UpdateInfoFile:        opts.updateInfoFile,
		ClientUpdateSync:      opts.clientUpdateSync,
		ClientUpdateAuto:      opts.clientUpdateAuto,
		ClientUpdateInterval:  opts.clientUpdateInterval,
		ClientUpdateSources:   opts.clientUpdateSources,
		MinClientVersion:      opts.minClientVersion,
		OutdatedRelayLimit:    opts.outdatedRelayLimit,
		OutdatedCooldown:      opts.outdatedCooldown,
		OutdatedCooldownSet:   opts.outdatedCooldownSet,
		AdvertiseSTUN:         opts.advertiseSTUN,
		DirectoryURL:          opts.directoryURL,
		DirectoryRefresh:      opts.directoryRefresh,
		EnableWeb:             opts.enableWeb,
		WebListenAddr:         opts.webListen,
		WebPlain:              opts.webPlain,
		WebAssetsDir:          opts.webAssetsDir,
		WebAllowedOrigins:     opts.webAllowedOrigins,
	}
}

func parseRelayOptions(args []string, stderr io.Writer) (relayOptions, error) {
	opts := relayOptions{
		listenAddr:         relayext.DefaultListenAddr,
		codeTTL:            30 * time.Minute,
		codeMaxAge:         defaultCodeMaxAge,
		codeLength:         12,
		auditLog:           "audit.log",
		certsDir:           "./certs",
		trustSourceIP:      true,
		limitsFile:         strings.TrimSpace(os.Getenv("REMOTE_RELAY_LIMITS_FILE")),
		downloadURL:        update.DefaultDownloadURL,
		releasePage:        update.DefaultReleasePage,
		outdatedRelayLimit: relay.DefaultOutdatedRelayLimit,
		outdatedCooldown:   relay.DefaultOutdatedCooldown,
		directoryRefresh:   relay.DefaultDirectoryRefresh,
		extBufferMB:        extapi.DefaultBufferMB,
		extSpillMB:         extapi.DefaultSpillMB,
	}
	bd := blocklist.DefaultConfig()
	opts.blocklistEnabled = true
	opts.blocklistThreshold = bd.Threshold
	opts.blocklistWindow = bd.Window
	opts.blocklistBanBase = bd.BanBase
	opts.blocklistBanMax = bd.BanMax
	opts.blocklistOffenseDecay = bd.OffenseDecay
	opts.blocklistUnbanGrace = bd.UnbanGrace
	opts.blocklistMaxTracked = bd.MaxTracked

	fs := flag.NewFlagSet("relay", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.listenAddr, "listen", opts.listenAddr, "Listen address")
	fs.StringVar(&opts.certFile, "cert", "", "TLS certificate file")
	fs.StringVar(&opts.keyFile, "key", "", "TLS key file")
	fs.DurationVar(&opts.codeTTL, "ttl", opts.codeTTL, "Assist code TTL: how long a code is kept after its share goes offline (with --legacy-code-expiry: hard lifetime from issue)")
	fs.DurationVar(&opts.codeMaxAge, "code-max-age", opts.codeMaxAge, "Absolute max lifetime of an assist code, counted from first issue and NOT reset by reuse, even while its share stays online (0 = unlimited: a leaked code then stays valid as long as its share runs)")
	fs.StringVar(&opts.stateDir, "state-dir", "", "Directory to persist the code-reuse signing key (file reuse-secret, mode 0600). Without it the key lives in memory only: after a relay restart every share gets a NEW assist code (nobody can reclaim an old code). With it, a restarted relay lets the original share reclaim its code via its reuse token")
	fs.BoolVar(&opts.legacyExpiry, "legacy-code-expiry", false, "Restore the old hard --ttl expiry; disables fixed codes across share/help reconnects")
	fs.IntVar(&opts.codeLength, "length", opts.codeLength, "Assist code length")
	fs.StringVar(&opts.auditLog, "audit", opts.auditLog, "Audit log file")
	fs.BoolVar(&opts.plain, "plain", relayext.DefaultPlain, "Use plain TCP (insecure, for dev only)")
	fs.BoolVar(&opts.genCerts, "gen-certs", false, "Generate self-signed certs and exit")
	fs.StringVar(&opts.certsDir, "certs-dir", opts.certsDir, "Directory for generated certs")
	fs.StringVar(&opts.stunAddr, "stun", relayext.DefaultSTUNAddr, "STUN server listen address (empty to disable, e.g. ':3478' to enable)")
	fs.StringVar(&opts.quicAddr, "quic-listen", relayext.DefaultQUICAddr, "Also accept clients over QUIC/UDP on this address (empty to disable, e.g. ':8443'); requires TLS. New clients fall back to it when TCP to the relay is blocked")
	fs.BoolVar(&opts.trustSourceIP, "trust-source-ip", opts.trustSourceIP, "Trust direct peer IP for per-IP limits; set false behind an SNAT load balancer")
	fs.BoolVar(&opts.aggregateIPv6Limits, "aggregate-ipv6-limits", opts.aggregateIPv6Limits, "Count per-IP limits (connections, join/create/heartbeat rate, concurrent sessions) per IPv6 /64 instead of per address, so rotating addresses inside one /64 cannot bypass them. Off by default: unrelated users sharing a /64 (a campus, a carrier cell) will share one budget")
	fs.StringVar(&opts.limitsFile, "limits-file", opts.limitsFile, "JSON rate-limit config file (or REMOTE_RELAY_LIMITS_FILE)")
	fs.BoolVar(&opts.printLimits, "print-default-limits", false, "Print default rate-limit JSON and exit")
	fs.BoolVar(&opts.noAuth, "no-auth", false, "Use fixed code (no assist code exchange needed). DANGER: trusted private LANs only")
	fs.BoolVar(&opts.showVersion, "version", false, "Show version information")
	fs.StringVar(&opts.latestVersion, "latest-version", "", "Latest client version announced to clients for upgrade hints (empty: this relay's own version; \"none\": disable)")
	fs.StringVar(&opts.downloadURL, "download-url", opts.downloadURL, "Client download URL template (https) for upgrade hints; {version}/{os}/{arch}/{ext} are expanded per client platform")
	fs.StringVar(&opts.releasePage, "release-page", opts.releasePage, "Fallback download page (https; {version} expanded) when a client's platform is unknown or has no released asset")
	fs.StringVar(&opts.updateSHA256, "sha256", "", "SHA-256 of the published client binary for self-update (hex; required for clients to autoupdate)")
	fs.BoolVar(&opts.autoUpdate, "auto-update", false, "Announce that clients may self-update: sends sha256 and an autoupdate flag so clients with --self-update enabled can download and switch on their own (default off)")
	fs.StringVar(&opts.updateInfoFile, "update-info-file", "", "JSON upgrade announcement file to reload without restarting the relay")
	fs.BoolVar(&opts.clientUpdateSync, "client-update-sync", false, "Automatically fetch the latest released client version and 6-platform SHA256SUMS from upstream sources")
	fs.BoolVar(&opts.clientUpdateAuto, "client-update-auto", false, "With --client-update-sync, also announce auto_update=true once all 6 platform checksums are verified")
	fs.DurationVar(&opts.clientUpdateInterval, "client-update-interval", 10*time.Minute, "How often --client-update-sync polls upstream sources (1m-24h)")
	clientUpdateSourcesRaw := fs.String("client-update-sources", "", "Comma-separated https upstream sources for --client-update-sync (empty: built-in mirror fallback chain)")
	fs.StringVar(&opts.minClientVersion, "min-client-version", "", "Minimum recommended client version (e.g. v1.3.0; empty: disabled). Older clients get a deprecation notice on startup and are capped on relayed sessions (P2P direct is unrestricted)")
	fs.DurationVar(&opts.outdatedRelayLimit, "outdated-relay-limit", opts.outdatedRelayLimit, "Max single relayed session duration for clients older than --min-client-version")
	fs.DurationVar(&opts.outdatedCooldown, "outdated-cooldown", opts.outdatedCooldown, "Cooldown before an outdated client can start another relayed session after hitting --outdated-relay-limit")
	advertiseSTUN := fs.String("advertise-stun", "", "Comma-separated STUN servers (host:port, at most 4) sent to new clients for public-address discovery; use when this host's --stun port is unreachable from outside")
	fs.BoolVar(&opts.blocklistEnabled, "blocklist-enabled", opts.blocklistEnabled, "Enable the built-in IP blocklist (auto-ban on abnormal behavior; forced off with --trust-source-ip=false)")
	fs.StringVar(&opts.blocklistDB, "blocklist-db", "", "Blocklist JSON file (default ~/.remote_assist_relay_default_blocklist.json; empty = memory only)")
	fs.IntVar(&opts.blocklistThreshold, "blocklist-threshold", opts.blocklistThreshold, "Violation points within the window that trigger an auto-ban")
	fs.DurationVar(&opts.blocklistWindow, "blocklist-window", opts.blocklistWindow, "Sliding window for violation points")
	fs.DurationVar(&opts.blocklistBanBase, "blocklist-ban-base", opts.blocklistBanBase, "First auto-ban duration (doubles on repeat offenses)")
	fs.DurationVar(&opts.blocklistBanMax, "blocklist-ban-max", opts.blocklistBanMax, "Maximum auto-ban duration")
	fs.DurationVar(&opts.blocklistOffenseDecay, "blocklist-offense-decay", opts.blocklistOffenseDecay, "Reset the repeat-offense count after this long without a new auto-ban")
	fs.DurationVar(&opts.blocklistUnbanGrace, "blocklist-unban-grace", opts.blocklistUnbanGrace, "After a manual unban, suppress auto-ban for this long")
	fs.IntVar(&opts.blocklistMaxTracked, "blocklist-max-tracked", opts.blocklistMaxTracked, "Maximum number of tracked IPs kept in memory")
	fs.StringVar(&opts.blocklistAllowSpec, "blocklist-allow", "", "Comma-separated IPs or CIDRs that are never auto-banned, rejected or manually banned (e.g. your office NAT); bans already on file inside the range are lifted at startup")
	fs.StringVar(&opts.directoryURL, "directory-url", "", "Node mode: https URL of the signed relay node directory. The relay finds itself in it by its TLS certificate fingerprint, issues codes starting with its node prefix, enforces its node status and forwards the directory to new clients. Requires --state-dir and TLS (empty: disabled)")
	fs.DurationVar(&opts.directoryRefresh, "directory-refresh", opts.directoryRefresh, "Node mode: how often to fetch --directory-url (at least 1m)")
	fs.StringVar(&opts.extListen, "ext-listen", "", "Extension API for local tools: listen address, a loopback IP literal with a port such as 127.0.0.1:18444 (empty: disabled; any other host keeps it disabled and logs why)")
	fs.StringVar(&opts.extKeyFile, "ext-key-file", "", "Extension API shared key file, generated on first start if missing (default <state-dir>/"+extapi.DefaultKeyFileName+"; without --state-dir the extension API stays disabled unless this is given)")
	fs.IntVar(&opts.extBufferMB, "ext-buffer-mb", opts.extBufferMB, fmt.Sprintf("Extension API: in-memory event buffer limit in MiB (%d-%d)", extapi.MinBufferMB, extapi.MaxBufferMB))
	fs.IntVar(&opts.extSpillMB, "ext-spill-mb", opts.extSpillMB, fmt.Sprintf("Extension API: on-disk event limit in MiB under <state-dir>/ext-events (0 = memory only, otherwise %d-%d; without --state-dir events stay in memory)", extapi.MinSpillMB, extapi.MaxSpillMB))
	fs.BoolVar(&opts.enableWeb, "web", false, "Enable emergency browser WebUI & WebSocket (/ws) on the main --listen port")
	fs.StringVar(&opts.webListen, "web-listen", "", "Listen address for dedicated emergency browser WebUI & WebSocket (/ws), e.g. ':8444' or '127.0.0.1:8080' (empty: disabled)")
	fs.BoolVar(&opts.webPlain, "web-plain", false, "Serve --web-listen over plain HTTP/WS (use behind a TLS-terminating reverse proxy)")
	fs.StringVar(&opts.webAssetsDir, "web-dir", "", "Optional directory for emergency Web WASM assets (remote_help.wasm / remote_help.wasm.gz / wasm_exec.js); falls back to bundled assets and bin/")
	webOriginsRaw := fs.String("web-origins", "", "Comma-separated allowed browser Origin URLs for cross-origin /ws connections (e.g. 'https://remote.pages.dev'); empty enforces strict same-origin")
	fs.Usage = func() {
		fmt.Fprintf(stderr, "Remote Assist Relay Server %s\n\n", version.Info())
		fmt.Fprintf(stderr, "Usage:\n  %s run [options]\n  %s [options]\n  %s node-request [options]   (generate a node enrollment request; see node-request -h)\n\nOptions:\n", os.Args[0], os.Args[0], os.Args[0])
		fs.PrintDefaults()
		fmt.Fprintln(stderr)
	}
	if err := fs.Parse(args); err != nil {
		return relayOptions{}, err
	}
	blocklistDBSet := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "blocklist-db":
			blocklistDBSet = true
		case "outdated-cooldown":
			opts.outdatedCooldownSet = true
		}
	})
	if !blocklistDBSet {
		opts.blocklistDB = defaultBlocklistDB(defaultBlocklistInstance)
	}
	if fs.NArg() != 0 {
		return relayOptions{}, fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}
	if opts.codeTTL <= 0 {
		return relayOptions{}, fmt.Errorf("ttl must be positive")
	}
	if opts.codeMaxAge < 0 {
		return relayOptions{}, fmt.Errorf("code-max-age must not be negative")
	}
	opts.minClientVersion = strings.TrimSpace(opts.minClientVersion)
	if opts.minClientVersion != "" {
		if !update.IsRelease(opts.minClientVersion) {
			return relayOptions{}, fmt.Errorf("min-client-version %q must be a release version like v1.3.0", opts.minClientVersion)
		}
		if opts.outdatedRelayLimit <= 0 {
			return relayOptions{}, fmt.Errorf("outdated-relay-limit must be positive")
		}
		if opts.outdatedCooldown < 0 {
			return relayOptions{}, fmt.Errorf("outdated-cooldown must not be negative (use 0 to disable the cooldown)")
		}
	}
	opts.advertiseSTUN = splitList(*advertiseSTUN)
	opts.clientUpdateSources = splitList(*clientUpdateSourcesRaw)
	if len(opts.clientUpdateSources) > 8 {
		return relayOptions{}, fmt.Errorf("--client-update-sources supports at most 8 sources")
	}
	for _, src := range opts.clientUpdateSources {
		if err := relay.ValidateClientUpdateSource(src); err != nil {
			return relayOptions{}, fmt.Errorf("--client-update-sources %q: %w", src, err)
		}
	}
	if opts.clientUpdateSync && (opts.clientUpdateInterval < time.Minute || opts.clientUpdateInterval > 24*time.Hour) {
		return relayOptions{}, fmt.Errorf("--client-update-interval must be between 1m and 24h")
	}
	if err := relay.ValidateAdvertiseSTUN(opts.advertiseSTUN); err != nil {
		return relayOptions{}, fmt.Errorf("--advertise-stun: %w", err)
	}
	if opts.plain && opts.quicAddr != "" {
		return relayOptions{}, fmt.Errorf("--quic-listen requires TLS; it cannot be combined with --plain")
	}
	if opts.codeLength <= 0 {
		return relayOptions{}, fmt.Errorf("length must be positive")
	}
	if (opts.certFile == "") != (opts.keyFile == "") {
		return relayOptions{}, fmt.Errorf("cert and key must be specified together")
	}
	if err := validateBlocklistOptions(opts); err != nil {
		return relayOptions{}, err
	}
	// 放行名单写错要立刻失败，即使黑名单被关闭：之后再打开时才发现配置有误更糟。
	allow, err := blocklist.ParseStaticAllow(opts.blocklistAllowSpec)
	if err != nil {
		return relayOptions{}, err
	}
	opts.blocklistAllow = allow
	if err := relay.ValidateNodeMode(&relay.Config{
		DirectoryURL:     opts.directoryURL,
		DirectoryRefresh: opts.directoryRefresh,
		StateDir:         opts.stateDir,
		UseTLS:           !opts.plain,
		NoAuth:           opts.noAuth,
		CodeLength:       opts.codeLength,
	}); err != nil {
		return relayOptions{}, fmt.Errorf("--directory-url: %w", err)
	}
	if err := validateExtOptions(opts); err != nil {
		return relayOptions{}, err
	}
	if opts.webListen != "" {
		if _, port, err := net.SplitHostPort(opts.webListen); err != nil || port == "" {
			return relayOptions{}, fmt.Errorf("--web-listen: invalid host:port %q", opts.webListen)
		}
	}
	if rawOrigins := splitList(*webOriginsRaw); len(rawOrigins) > 0 {
		validated, err := relay.ValidateWebOrigins(rawOrigins)
		if err != nil {
			return relayOptions{}, fmt.Errorf("--web-origins: %w", err)
		}
		opts.webAllowedOrigins = validated
	}
	return opts, nil
}

// validateExtOptions 校验 --ext-*。监听地址格式错、端口不在 1–65535，缓冲或落盘上限越界，都是
// 配置错误：启动时报错退出（不论是否开启扩展接口）。监听地址格式正确但主机不是 loopback IP
// 字面量不算错误：运行时不开启扩展接口、记日志，relay 照常服务（见 extHostConfig）。
func validateExtOptions(opts relayOptions) error {
	if opts.extListen != "" {
		if err := extapi.CheckListen(opts.extListen); err != nil && !errors.Is(err, extapi.ErrListenNotLoopback) {
			return fmt.Errorf("--ext-listen: %w", err)
		}
	}
	if err := extapi.CheckBufferMB(opts.extBufferMB); err != nil {
		return fmt.Errorf("--ext-buffer-mb: %w", err)
	}
	if err := extapi.CheckSpillMB(opts.extSpillMB); err != nil {
		return fmt.Errorf("--ext-spill-mb: %w", err)
	}
	return nil
}

// extHostConfig 由 --ext-* 推导扩展接口宿主的配置；第二个返回值为 false 表示不开启（原因已
// 记日志）。不开启的情形：--ext-listen 为空（默认）；主机不是 loopback IP 字面量；既没有
// --state-dir 又没显式给 --ext-key-file（密钥文件无处可放）。
//
// 密钥文件默认 <state-dir>/ext-api.key；事件日志放在 <state-dir>/ext-events，没有 --state-dir
// 时只用内存。ListenInfo / NodeMode 取当前的监听参数与节点模式，原样出现在 /v1/info（仅供显示）。
func extHostConfig(opts relayOptions) (extapi.HostConfig, bool) {
	if opts.extListen == "" {
		return extapi.HostConfig{}, false
	}
	if err := extapi.CheckListen(opts.extListen); err != nil {
		log.Printf("WARNING: extension API disabled: %v", err)
		return extapi.HostConfig{}, false
	}
	keyFile := opts.extKeyFile
	if keyFile == "" {
		if opts.stateDir == "" {
			log.Printf("WARNING: extension API disabled: no place for its key file, set --state-dir (key file <state-dir>/%s) or --ext-key-file", extapi.DefaultKeyFileName)
			return extapi.HostConfig{}, false
		}
		keyFile = filepath.Join(opts.stateDir, extapi.DefaultKeyFileName)
	}
	events := extapi.Config{
		StateDir:    opts.stateDir,
		BufferBytes: int64(opts.extBufferMB) << 20,
		SpillBytes:  int64(opts.extSpillMB) << 20,
	}
	if opts.stateDir == "" {
		events.SpillBytes = 0
		log.Printf("Extension API: no --state-dir, events are kept in memory only")
	}
	listen := relayext.ListenInfo{
		TCP:   opts.listenAddr,
		TLS:   !opts.plain,
		QUIC:  opts.quicAddr,
		STUN:  opts.stunAddr,
		Plain: opts.plain,
	}
	return extapi.HostConfig{
		Listen:     opts.extListen,
		KeyFile:    keyFile,
		Events:     events,
		ListenInfo: listen,
		NodeMode:   opts.directoryURL != "",
	}, true
}

// resolveUpdateInfo 决定下发的新版本提示。未显式指定时用 relay 自身版本——relay 与客户端
// 同仓同 tag 发布，relay 升级即代表有新客户端；自身不是正式 tag（dev、git describe
// 带提交后缀、预发布、纯 commit 哈希）时不下发。显式给出的非法值直接报错，不静默关闭。
// 只是软提示：客户端版本不低于它就什么都不显示，不会拒绝任何连接。
func resolveUpdateInfo(opts relayOptions) (proto.UpdateInfo, error) {
	latest := strings.TrimSpace(opts.latestVersion)
	sha := strings.ToLower(strings.TrimSpace(opts.updateSHA256))
	// 校验和格式先验：写错了就是写错了，与这轮是否公告版本无关。它不像「不公告」那样
	// 只是自升级不生效——一个非法校验和留在配置里，等哪天公告版本时才会突然暴露。
	if sha != "" && !isHexSHA256(sha) {
		return proto.UpdateInfo{}, fmt.Errorf("sha256 %q must be 64 hex characters", sha)
	}
	switch {
	case strings.EqualFold(latest, "none"):
		return proto.UpdateInfo{}, nil
	case latest == "":
		if !update.IsRelease(version.Version) {
			return proto.UpdateInfo{}, nil
		}
		latest = version.Version
	case !update.IsRelease(latest):
		return proto.UpdateInfo{}, fmt.Errorf("latest-version %q must be a release version like v1.2.3 (or \"none\")", latest)
	}
	info := proto.UpdateInfo{
		LatestVersion: latest,
		DownloadURL:   strings.TrimSpace(opts.downloadURL),
		ReleasePage:   strings.TrimSpace(opts.releasePage),
	}
	info.LatestVersion = update.NormalizeDefaultURLVersion(info.LatestVersion, info.DownloadURL, info.ReleasePage)
	for name, u := range map[string]string{"download-url": info.DownloadURL, "release-page": info.ReleasePage} {
		if !update.SafeURL(u) {
			return proto.UpdateInfo{}, fmt.Errorf("%s %q must be an https URL without spaces or control characters", name, u)
		}
	}
	if sha != "" {
		info.SHA256 = sha
	}
	// 只有同时给出校验和才声明允许自升级：没有校验和的自动下载不可接受（可能是错的包）。
	// 显式 --auto-update 却没给 sha256 属于配置错误，直接报错而不是静默关闭。
	if opts.autoUpdate {
		if sha == "" {
			return proto.UpdateInfo{}, fmt.Errorf("--auto-update requires --sha256")
		}
		info.AutoUpdate = true
	}
	return info, nil
}

// updateAnnouncementWarnings 报告「自升级字段写了却不会下发」的配置组合。这些情况不拒启：
// relay 起不来等于所有客户端都连不上，而这类配置错误最坏只影响自升级，告警一条就够。
// 每一项都写清楚「为什么不生效」和「怎么改」，运维看启动日志即可定位。
func updateAnnouncementWarnings(opts relayOptions) []string {
	sha := strings.TrimSpace(opts.updateSHA256)
	if !opts.autoUpdate && sha == "" {
		return nil
	}
	var fields []string
	if opts.autoUpdate {
		fields = append(fields, "--auto-update")
	}
	if sha != "" {
		fields = append(fields, "--sha256")
	}
	what := strings.Join(fields, " / ")
	latest := strings.TrimSpace(opts.latestVersion)
	// 热更新文件能整份改写公告：启动参数这里不公告，不代表文件也不公告。
	fileNote := ""
	if strings.TrimSpace(opts.updateInfoFile) != "" {
		fileNote = "（若 --update-info-file 里给了完整公告，以文件为准，本条可忽略）"
	}

	if strings.EqualFold(latest, "none") {
		return []string{what + " 不会随启动参数下发：--latest-version none 表示不公告任何版本，客户端也就不会自升级。要开启自升级，请去掉 --latest-version none 或改成正式版本号（如 v1.6.0）" + fileNote}
	}
	if latest == "" && !update.IsRelease(version.Version) {
		return []string{fmt.Sprintf("%s 不会随启动参数下发：本 relay 构建版本 %q 不是正式发布 tag，未指定 --latest-version 时不公告任何版本。要开启自升级，请显式给 --latest-version vX.Y.Z%s", what, version.Version, fileNote)}
	}
	return nil
}

// isHexSHA256 校验 64 位十六进制校验和。
func isHexSHA256(s string) bool {
	if len(s) != 64 {
		return false
	}
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

// minBlocklistMaxTracked --blocklist-max-tracked 的下限。
const minBlocklistMaxTracked = 64

func validateBlocklistOptions(opts relayOptions) error {
	if opts.blocklistThreshold < 1 {
		return fmt.Errorf("blocklist-threshold must be at least 1")
	}
	// 跟踪上限过小会让扫描器的分值在达到阈值前就被淘汰。
	if opts.blocklistMaxTracked < minBlocklistMaxTracked {
		return fmt.Errorf("blocklist-max-tracked must be at least %d", minBlocklistMaxTracked)
	}
	// 上限保证持久化文件在加载上限之内（见 blocklist.MaxTrackedLimit）。
	if opts.blocklistMaxTracked > blocklist.MaxTrackedLimit {
		return fmt.Errorf("blocklist-max-tracked must be at most %d", blocklist.MaxTrackedLimit)
	}
	// 时长至少 1 分钟：更短的窗口/封禁没有实际意义，多半是单位写错。
	for name, d := range map[string]time.Duration{
		"blocklist-window":        opts.blocklistWindow,
		"blocklist-ban-base":      opts.blocklistBanBase,
		"blocklist-ban-max":       opts.blocklistBanMax,
		"blocklist-offense-decay": opts.blocklistOffenseDecay,
		"blocklist-unban-grace":   opts.blocklistUnbanGrace,
	} {
		if d < time.Minute {
			return fmt.Errorf("%s must be at least 1m", name)
		}
	}
	if opts.blocklistBanMax < opts.blocklistBanBase {
		return fmt.Errorf("blocklist-ban-max must not be shorter than blocklist-ban-base")
	}
	return nil
}

// defaultBlocklistInstance 默认黑名单文件名里的实例名。同一台机器跑多个 relay 时，
// 用 --blocklist-db 给每个实例指定不同的文件。
const defaultBlocklistInstance = "default"

// defaultBlocklistDB 放在用户主目录下、按实例名区分，避免多实例共用一个文件。
func defaultBlocklistDB(instance string) string {
	name := ".remote_assist_relay_" + instance + "_blocklist.json"
	home, err := os.UserHomeDir()
	if err != nil {
		return name
	}
	return filepath.Join(home, name)
}

func blocklistConfigFromOptions(opts relayOptions) blocklist.Config {
	return blocklist.Config{
		Path:         opts.blocklistDB,
		Threshold:    opts.blocklistThreshold,
		Window:       opts.blocklistWindow,
		BanBase:      opts.blocklistBanBase,
		BanMax:       opts.blocklistBanMax,
		OffenseDecay: opts.blocklistOffenseDecay,
		UnbanGrace:   opts.blocklistUnbanGrace,
		MaxTracked:   opts.blocklistMaxTracked,
		StaticAllow:  opts.blocklistAllow,
		Now:          time.Now,
	}
}

// openBlocklist 按配置创建 IP 黑名单、设备黑名单及两者共用的封禁记录（文件都由 --blocklist-db 派生：
// blocklist.json → blocklist-devices.json、blocklist-records.json，不新增标志）。停用时都返回 nil。
// 持久化打开失败不阻止 relay 启动：对应的名单以纯内存模式运行，原文件保持不动；记录同理，且不影响名单本体。
func openBlocklist(opts relayOptions) (ip, dev *blocklist.List, recs *blocklist.Records) {
	if !opts.blocklistEnabled {
		log.Printf("IP blocklist disabled by --blocklist-enabled=false")
		return nil, nil, nil
	}
	if !opts.trustSourceIP {
		log.Printf("WARNING: IP blocklist disabled: source IP is not trusted (--trust-source-ip=false)")
		return nil, nil, nil
	}
	// 先加载记录，再加载名单（Open 里对账）。
	recPath := blocklist.SiblingPath(opts.blocklistDB, "records")
	recs, err := blocklist.OpenRecords(blocklist.RecordsConfig{Path: recPath, Now: time.Now})
	if err != nil {
		log.Printf("ERROR: blocklist records unavailable (%v); ban records are kept in memory only and the file is left untouched", err)
	}
	cfg := blocklistConfigFromOptions(opts)
	cfg.Records = recs
	bl, err := blocklist.Open(cfg)
	if err != nil {
		log.Printf("ERROR: blocklist persistence unavailable (%v); running in memory-only mode, bans will not survive restart", err)
	} else if !bl.Persistent() {
		log.Printf("WARNING: blocklist running in memory-only mode (--blocklist-db is empty)")
	} else if recs.Persistent() {
		log.Printf("IP blocklist enabled (file: %s, records: %s)", opts.blocklistDB, recPath)
	} else {
		log.Printf("IP blocklist enabled (file: %s, records: in memory only)", opts.blocklistDB)
	}
	if n := len(opts.blocklistAllow); n > 0 {
		log.Printf("IP blocklist: %d --blocklist-allow entr(ies) are never banned or rejected", n)
	}
	return bl, openDeviceBlocklist(opts, recs), recs
}

// openDeviceBlocklist 设备黑名单：参数与 IP 名单同值，键空间换成设备键。--blocklist-allow 不放进来——它是
// IP/CIDR，relay 在算设备键之前按 IP 名单判断放行来源。
func openDeviceBlocklist(opts relayOptions, recs *blocklist.Records) *blocklist.List {
	cfg := blocklistConfigFromOptions(opts)
	cfg.Path = blocklist.SiblingPath(opts.blocklistDB, "devices")
	cfg.StaticAllow = nil
	cfg.Keyer = blocklist.DeviceKeyer
	cfg.Records = recs
	dev, err := blocklist.Open(cfg)
	switch {
	case err != nil:
		log.Printf("ERROR: device blocklist persistence unavailable (%v); running in memory-only mode, device bans will not survive restart", err)
	case dev.Persistent():
		log.Printf("Device blocklist enabled (file: %s)", cfg.Path)
	default:
		log.Printf("WARNING: device blocklist running in memory-only mode (--blocklist-db is empty)")
	}
	return dev
}

func configureTLS(cfg *relay.Config, opts relayOptions) error {
	if opts.plain || (opts.certFile != "" && opts.keyFile != "") {
		return nil
	}
	defaultCert := filepath.Join(opts.certsDir, "server.crt")
	defaultKey := filepath.Join(opts.certsDir, "server.key")
	if fileExists(defaultCert) && fileExists(defaultKey) {
		cfg.TLSCertFile = defaultCert
		cfg.TLSKeyFile = defaultKey
		return nil
	}

	log.Printf("No TLS certs specified, generating self-signed certs in %s", opts.certsDir)
	if err := os.MkdirAll(opts.certsDir, 0700); err != nil {
		return fmt.Errorf("create certs directory: %w", err)
	}
	if err := crypto.GenerateSelfSignedCert(defaultCert, defaultKey); err != nil {
		return fmt.Errorf("generate self-signed certs: %w", err)
	}
	cfg.TLSCertFile = defaultCert
	cfg.TLSKeyFile = defaultKey
	return nil
}

func generateCerts(certsDir string, stdout io.Writer) error {
	if err := os.MkdirAll(certsDir, 0700); err != nil {
		return fmt.Errorf("create certs directory: %w", err)
	}
	certPath := filepath.Join(certsDir, "server.crt")
	keyPath := filepath.Join(certsDir, "server.key")
	if err := crypto.GenerateSelfSignedCert(certPath, keyPath); err != nil {
		return fmt.Errorf("generate self-signed certs: %w", err)
	}
	fmt.Fprintf(stdout, "Generated certs:\n  Cert: %s\n  Key:  %s\n", certPath, keyPath)
	return nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// splitList 拆分逗号分隔的列表，去掉两侧空白与空项；全空返回 nil。
func splitList(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}
