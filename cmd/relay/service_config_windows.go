//go:build windows

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/remote-assist/tool/internal/relay"
	"github.com/remote-assist/tool/internal/relay/extapi"
	"github.com/remote-assist/tool/internal/update"
	"github.com/remote-assist/tool/pkg/relayext"
)

const (
	windowsServiceName        = "RemoteAssistRelay"
	windowsServiceDisplayName = "Remote Assist Relay"
	windowsServiceDescription = "Remote Assist relay server"
	windowsEventSource        = windowsServiceName
)

type windowsServicePaths struct {
	installDir    string
	executable    string
	dataDir       string
	configFile    string
	certsDir      string
	auditFile     string
	blocklistFile string
}

type windowsServiceConfig struct {
	ListenAddr string `json:"listen"`
	CertFile   string `json:"cert,omitempty"`
	KeyFile    string `json:"key,omitempty"`
	CodeTTL    string `json:"ttl"`
	CodeLength int    `json:"length"`
	// CodeMaxAge 码的绝对寿命上限（即使 share 一直在线也到期，复用不重置计时）。默认 "24h"；
	// 空串=不传该旗标，沿用 relay 默认值（24h）；"0" 显式关闭上限（泄露的码将一直有效，不推荐）。
	CodeMaxAge string `json:"code_max_age,omitempty"`
	// StateDir 复用令牌签名密钥的落盘目录（--state-dir）。默认放服务数据目录下，使 relay 服务重启（升级/重启机器）
	// 后原 share 仍能取回原协助码；置空则密钥只在内存，重启后所有 share 换新码。
	StateDir string `json:"state_dir,omitempty"`
	// LegacyCodeExpiry 恢复旧的硬 TTL 过期行为（不支持跨重连固定协助码）。
	LegacyCodeExpiry bool   `json:"legacy_code_expiry,omitempty"`
	AuditLog         string `json:"audit"`
	Plain            bool   `json:"plain"`
	CertsDir         string `json:"certs_dir"`
	STUNAddr         string `json:"stun,omitempty"`
	QUICAddr         string `json:"quic_listen,omitempty"`
	TrustSourceIP    bool   `json:"trust_source_ip"`
	// AggregateIPv6Limits 对应 --aggregate-ipv6-limits：按 IPv6 /64 而非单个地址计费。
	// 用指针 + omitempty：没写的配置重写后不出现该字段，旧版 relay（严格解析）仍能读；
	// 写了该字段的配置回滚到旧版本前先删掉（与 min_client_version 同一约定）。
	// nil（没写）与显式 false 都表示关闭，生成命令行时都不传该旗标。
	AggregateIPv6Limits *bool `json:"aggregate_ipv6_limits,omitempty"`
	LimitsFile       string `json:"limits_file,omitempty"`
	NoAuth           bool   `json:"no_auth"`
	LatestVersion    string `json:"latest_version,omitempty"`
	DownloadURL      string `json:"download_url,omitempty"`
	ReleasePage      string `json:"release_page,omitempty"`
	// SHA256 / AutoUpdate 对应 --sha256 / --auto-update：客户端自升级用的校验和与能力位。
	SHA256               string `json:"sha256,omitempty"`
	AutoUpdate           bool   `json:"auto_update,omitempty"`
	UpdateInfoFile       string `json:"update_info_file,omitempty"`
	ClientUpdateSync     bool   `json:"client_update_sync,omitempty"`
	ClientUpdateAuto     bool   `json:"client_update_auto,omitempty"`
	ClientUpdateInterval string `json:"client_update_interval,omitempty"`
	ClientUpdateSources  string `json:"client_update_sources,omitempty"`
	// AdvertiseSTUN 逗号分隔的 host:port，对应 --advertise-stun。
	AdvertiseSTUN string `json:"advertise_stun,omitempty"`
	// BlocklistEnabled / BlocklistDB 对应 --blocklist-enabled / --blocklist-db。旧配置里没有这两项时
	// 沿用默认值（开启、数据目录下的 blocklist.json）；blocklist_db 置空 = 纯内存。
	BlocklistEnabled bool   `json:"blocklist_enabled"`
	BlocklistDB      string `json:"blocklist_db"`
	// DirectoryURL 节点列表地址（https），对应 --directory-url；非空即开启节点模式，要求 state_dir、TLS、码长 12。
	DirectoryURL string `json:"directory_url,omitempty"`
	// DirectoryRefresh 拉取节点列表的间隔（如 "5m"，不小于 1m），对应 --directory-refresh；空串用 relay 默认值。
	DirectoryRefresh string `json:"directory_refresh,omitempty"`
	// MinClientVersion 最低推荐客户端版本（对应 --min-client-version，如 "v1.2.3"）。指针区分三态：
	// nil（配置里没写）= 不传旗标、不限制任何客户端；写发布版号 = 启用低版本治理；写空串或
	// none/off（不分大小写）= 显式关闭（也不传旗标，语义与不写相同，便于覆盖导入的配置）。
	// 不设内置默认版本：必须由运维显式指定才生效。omitempty：不写的配置重写后不出现该字段，
	// 旧版 relay（严格解析）仍能读；写了该字段的配置回滚到旧版本前先删掉。
	MinClientVersion *string `json:"min_client_version,omitempty"`
	// OutdatedRelayLimit / OutdatedCooldown 对应 --outdated-relay-limit / --outdated-cooldown，
	// 只在启用 min_client_version 时才传给 relay：limit 必须为正（空串 = relay 默认 30m）；
	// cooldown 可为 "0"（只断开、不限制重连；空串 = relay 默认 5m），不能为负。写了就校验
	// （与 ext_* 一致），没启用时不生效但原样保留在配置里。
	OutdatedRelayLimit string `json:"outdated_relay_limit,omitempty"`
	OutdatedCooldown   string `json:"outdated_cooldown,omitempty"`
	// 扩展接口，对应 --ext-listen / --ext-key-file / --ext-buffer-mb / --ext-spill-mb：ext_listen 非空才
	// 开启，其余字段只在开启时转成参数。全部 omitempty，默认值函数一个都不预填：没开扩展接口的配置
	// 重写后不出现任何 ext_* 字段，旧版 relay（严格解析）仍能读。两个上限用 *int 区分「没写」（nil，
	// 生成命令行时补默认值）与「写了」（原样保留，含 0 = 不落盘），重写配置不会把 0 变回默认值。
	ExtListen   string `json:"ext_listen,omitempty"`
	ExtKeyFile  string `json:"ext_key_file,omitempty"`
	ExtBufferMB *int   `json:"ext_buffer_mb,omitempty"`
	ExtSpillMB  *int   `json:"ext_spill_mb,omitempty"`
	// 应急浏览器 Web/WSS 入口，对应 --web / --web-listen / --web-plain / --web-dir / --web-origins。
	// 全部 omitempty，未启用时不出现在默认配置中，保持与旧版 relay.exe 的严格 JSON 解析兼容。
	Web        bool   `json:"web,omitempty"`
	WebListen  string `json:"web_listen,omitempty"`
	WebPlain   bool   `json:"web_plain,omitempty"`
	WebDir     string `json:"web_dir,omitempty"`
	WebOrigins string `json:"web_origins,omitempty"`
}

func defaultWindowsServicePaths() (windowsServicePaths, error) {
	programFiles := os.Getenv("ProgramFiles")
	if programFiles == "" {
		return windowsServicePaths{}, errors.New("ProgramFiles environment variable is empty")
	}
	programData := os.Getenv("ProgramData")
	if programData == "" {
		return windowsServicePaths{}, errors.New("ProgramData environment variable is empty")
	}
	installDir := filepath.Join(programFiles, "RemoteAssistRelay")
	dataDir := filepath.Join(programData, "RemoteAssistRelay")
	return windowsServicePaths{
		installDir:    installDir,
		executable:    filepath.Join(installDir, "relay.exe"),
		dataDir:       dataDir,
		configFile:    filepath.Join(dataDir, "config.json"),
		certsDir:      filepath.Join(dataDir, "certs"),
		auditFile:     filepath.Join(dataDir, "logs", "audit.jsonl"),
		blocklistFile: filepath.Join(dataDir, "blocklist.json"),
	}, nil
}

func defaultWindowsServiceConfig(paths windowsServicePaths) windowsServiceConfig {
	updateInfoFile := ""
	if paths.dataDir != "" {
		updateInfoFile = filepath.Join(paths.dataDir, "update-info.json")
	} else if paths.configFile != "" {
		updateInfoFile = filepath.Join(filepath.Dir(paths.configFile), "update-info.json")
	}
	return windowsServiceConfig{
		ListenAddr:       relayext.DefaultListenAddr,
		Plain:            relayext.DefaultPlain,
		STUNAddr:         relayext.DefaultSTUNAddr,
		QUICAddr:         relayext.DefaultQUICAddr,
		CodeTTL:          "30m",
		CodeLength:       12,
		CodeMaxAge:       "24h",
		StateDir:         stateDirFor(paths),
		AuditLog:         paths.auditFile,
		CertsDir:         paths.certsDir,
		TrustSourceIP:    true,
		UpdateInfoFile:   updateInfoFile,
		BlocklistEnabled: true,
		BlocklistDB:      paths.blocklistFile,
	}
}

// normalizeMinClientVersion 归一化 min_client_version 的取值：去空白；none/off（不分大小写）
// 与空串都归一为空串（=显式关闭）；其余原样返回（待 IsRelease 校验）。nil 表示配置里没写。
func normalizeMinClientVersion(p *string) string {
	if p == nil {
		return ""
	}
	v := strings.ToLower(strings.TrimSpace(*p))
	if v == "none" || v == "off" {
		return ""
	}
	return v
}

// stateDirFor 服务默认的状态目录（复用令牌密钥落盘处）：数据目录下的 state 子目录。
func stateDirFor(paths windowsServicePaths) string {
	switch {
	case paths.dataDir != "":
		return filepath.Join(paths.dataDir, "state")
	case paths.configFile != "":
		return filepath.Join(filepath.Dir(paths.configFile), "state")
	}
	return ""
}

func loadWindowsServiceConfig(path string, defaults windowsServiceConfig) (windowsServiceConfig, error) {
	file, err := os.Open(path)
	if err != nil {
		return windowsServiceConfig{}, err
	}
	defer file.Close()

	cfg := defaults
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cfg); err != nil {
		return windowsServiceConfig{}, fmt.Errorf("decode %s: %w", path, err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("multiple JSON values")
		}
		return windowsServiceConfig{}, fmt.Errorf("decode %s: %w", path, err)
	}
	if err := cfg.validate(); err != nil {
		return windowsServiceConfig{}, fmt.Errorf("validate %s: %w", path, err)
	}
	return cfg, nil
}

func (cfg windowsServiceConfig) validate() error {
	if cfg.ListenAddr == "" {
		return errors.New("listen must not be empty")
	}
	ttl, err := time.ParseDuration(cfg.CodeTTL)
	if err != nil || ttl <= 0 {
		return fmt.Errorf("ttl must be a positive duration: %q", cfg.CodeTTL)
	}
	if cfg.CodeLength <= 0 {
		return errors.New("length must be positive")
	}
	if cfg.CodeMaxAge != "" {
		if d, err := time.ParseDuration(cfg.CodeMaxAge); err != nil || d < 0 {
			return fmt.Errorf("code_max_age must be a non-negative duration: %q", cfg.CodeMaxAge)
		}
	}
	if (cfg.CertFile == "") != (cfg.KeyFile == "") {
		return errors.New("cert and key must be specified together")
	}
	if cfg.Plain && cfg.QUICAddr != "" {
		return errors.New("quic_listen requires TLS; it cannot be combined with plain")
	}
	if !cfg.Plain && cfg.CertFile == "" && cfg.CertsDir == "" {
		return errors.New("certs_dir must be a non-empty absolute path when TLS certificates are generated automatically")
	}
	if cfg.LatestVersion != "" && !strings.EqualFold(cfg.LatestVersion, "none") && !update.IsRelease(cfg.LatestVersion) {
		return fmt.Errorf("latest_version must be a release version or none: %q", cfg.LatestVersion)
	}
	for name, value := range map[string]string{"download_url": cfg.DownloadURL, "release_page": cfg.ReleasePage} {
		if value != "" && !update.SafeURL(value) {
			return fmt.Errorf("%s must be an https URL without spaces or control characters", name)
		}
	}
	sha := strings.ToLower(strings.TrimSpace(cfg.SHA256))
	if sha != "" && !isHexSHA256(sha) {
		return fmt.Errorf("sha256 must be 64 hex characters: %q", cfg.SHA256)
	}
	if cfg.AutoUpdate && sha == "" {
		return errors.New("auto_update requires sha256")
	}
	if cfg.ClientUpdateInterval != "" {
		if d, err := time.ParseDuration(cfg.ClientUpdateInterval); err != nil || d < time.Minute || d > 24*time.Hour {
			return fmt.Errorf("client_update_interval must be between 1m and 24h: %q", cfg.ClientUpdateInterval)
		}
	}
	if sources := splitList(cfg.ClientUpdateSources); len(sources) > 0 {
		if len(sources) > 8 {
			return errors.New("client_update_sources supports at most 8 sources")
		}
		for _, src := range sources {
			if err := relay.ValidateClientUpdateSource(src); err != nil {
				return fmt.Errorf("client_update_sources %q: %w", src, err)
			}
		}
	}
	// latest_version 为 none / 空时自升级字段不会随公告下发：与命令行同一个口径，
	// 只告警不拒启（validate 失败会让服务起不来，代价远大于自升级不生效）。
	// 告警在 relay 启动日志里打印，见 updateAnnouncementWarnings。
	if err := relay.ValidateAdvertiseSTUN(splitList(cfg.AdvertiseSTUN)); err != nil {
		return fmt.Errorf("advertise_stun: %w", err)
	}
	var directoryRefresh time.Duration
	if cfg.DirectoryRefresh != "" {
		if directoryRefresh, err = time.ParseDuration(cfg.DirectoryRefresh); err != nil {
			return fmt.Errorf("directory_refresh must be a duration: %q", cfg.DirectoryRefresh)
		}
	}
	if err := relay.ValidateNodeMode(&relay.Config{
		DirectoryURL:     cfg.DirectoryURL,
		DirectoryRefresh: directoryRefresh,
		StateDir:         cfg.StateDir,
		UseTLS:           !cfg.Plain,
		NoAuth:           cfg.NoAuth,
		CodeLength:       cfg.CodeLength,
	}); err != nil {
		return fmt.Errorf("directory_url: %w", err)
	}
	if err := cfg.validateMinClientVersion(); err != nil {
		return err
	}
	if err := cfg.validateExt(); err != nil {
		return err
	}
	if cfg.WebListen != "" {
		if _, port, err := net.SplitHostPort(cfg.WebListen); err != nil || port == "" {
			return fmt.Errorf("web_listen: invalid host:port %q", cfg.WebListen)
		}
	}
	if _, err := relay.ValidateWebOrigins(splitList(cfg.WebOrigins)); err != nil {
		return fmt.Errorf("web_origins: %w", err)
	}
	paths := map[string]string{
		"cert":             cfg.CertFile,
		"key":              cfg.KeyFile,
		"audit":            cfg.AuditLog,
		"certs_dir":        cfg.CertsDir,
		"limits_file":      cfg.LimitsFile,
		"state_dir":        cfg.StateDir,
		"update_info_file": cfg.UpdateInfoFile,
		"blocklist_db":     cfg.BlocklistDB,
		"ext_key_file":     cfg.ExtKeyFile,
		"web_dir":          cfg.WebDir,
	}
	for name, path := range paths {
		if path != "" && !filepath.IsAbs(path) {
			return fmt.Errorf("%s must be an absolute path: %s", name, path)
		}
	}
	return nil
}

// validateMinClientVersion 与 relay 的 --min-client-version / --outdated-* 校验一致：
// 版本必须是发布版号（空串 / none / off = 显式关闭，跳过）；两个时长写了就校验（limit 必须为正、
// cooldown 不能为负，与 ext_* 的「写了就校验」一致），非法值在安装/加载时就报错，而不是推迟到
// 将来启用时才暴露。时长只在启用 min_client_version 时才传给 relay。
func (cfg windowsServiceConfig) validateMinClientVersion() error {
	ver := normalizeMinClientVersion(cfg.MinClientVersion)
	if ver != "" && !update.IsRelease(ver) {
		return fmt.Errorf("min_client_version: %q must be a release version like v1.3.0 (or empty/none to disable)", ver)
	}
	if cfg.OutdatedRelayLimit != "" {
		if d, err := time.ParseDuration(cfg.OutdatedRelayLimit); err != nil || d <= 0 {
			return fmt.Errorf("outdated_relay_limit must be a positive duration: %q", cfg.OutdatedRelayLimit)
		}
	}
	if cfg.OutdatedCooldown != "" {
		if d, err := time.ParseDuration(cfg.OutdatedCooldown); err != nil || d < 0 {
			return fmt.Errorf("outdated_cooldown must be a non-negative duration (0 disables the cooldown): %q", cfg.OutdatedCooldown)
		}
	}
	return nil
}

// validateExt 与 relay 的 --ext-* 校验一致：监听地址格式错、端口不在 1–65535、上限越界是配置
// 错误；主机不是 loopback IP 字面量不算错误（relay 运行时不开启扩展接口、记日志）。
func (cfg windowsServiceConfig) validateExt() error {
	if cfg.ExtListen != "" {
		if err := extapi.CheckListen(cfg.ExtListen); err != nil && !errors.Is(err, extapi.ErrListenNotLoopback) {
			return fmt.Errorf("ext_listen: %w", err)
		}
	}
	if cfg.ExtBufferMB != nil {
		if err := extapi.CheckBufferMB(*cfg.ExtBufferMB); err != nil {
			return fmt.Errorf("ext_buffer_mb: %w", err)
		}
	}
	if cfg.ExtSpillMB != nil {
		if err := extapi.CheckSpillMB(*cfg.ExtSpillMB); err != nil {
			return fmt.Errorf("ext_spill_mb: %w", err)
		}
	}
	return nil
}

// intOr 返回 *p，p 为 nil 时返回 def。
func intOr(p *int, def int) int {
	if p == nil {
		return def
	}
	return *p
}

func (cfg windowsServiceConfig) relayArgs() []string {
	args := []string{
		"--listen", cfg.ListenAddr,
		"--ttl", cfg.CodeTTL,
		"--length", strconv.Itoa(cfg.CodeLength),
		"--audit", cfg.AuditLog,
		"--certs-dir", cfg.CertsDir,
		"--trust-source-ip=" + strconv.FormatBool(cfg.TrustSourceIP),
		"--blocklist-enabled=" + strconv.FormatBool(cfg.BlocklistEnabled),
		"--blocklist-db", cfg.BlocklistDB,
	}
	// 仅在显式开启时才传：nil（没写）与 false 都保持 relay 默认（关闭），
	// 也让重写后的默认配置不出现该旗标。
	if cfg.AggregateIPv6Limits != nil && *cfg.AggregateIPv6Limits {
		args = append(args, "--aggregate-ipv6-limits")
	}
	if cfg.CertFile != "" {
		args = append(args, "--cert", cfg.CertFile, "--key", cfg.KeyFile)
	}
	if cfg.CodeMaxAge != "" {
		args = append(args, "--code-max-age", cfg.CodeMaxAge)
	}
	if cfg.StateDir != "" {
		args = append(args, "--state-dir", cfg.StateDir)
	}
	if cfg.LegacyCodeExpiry {
		args = append(args, "--legacy-code-expiry")
	}
	if cfg.Plain {
		args = append(args, "--plain")
	}
	if cfg.STUNAddr != "" {
		args = append(args, "--stun", cfg.STUNAddr)
	}
	if cfg.QUICAddr != "" {
		args = append(args, "--quic-listen", cfg.QUICAddr)
	}
	if cfg.LimitsFile != "" {
		args = append(args, "--limits-file", cfg.LimitsFile)
	}
	if cfg.NoAuth {
		args = append(args, "--no-auth")
	}
	if cfg.LatestVersion != "" {
		args = append(args, "--latest-version", cfg.LatestVersion)
	}
	if cfg.DownloadURL != "" {
		args = append(args, "--download-url", cfg.DownloadURL)
	}
	if cfg.ReleasePage != "" {
		args = append(args, "--release-page", cfg.ReleasePage)
	}
	if sha := strings.ToLower(strings.TrimSpace(cfg.SHA256)); sha != "" {
		args = append(args, "--sha256", sha)
	}
	if cfg.AutoUpdate {
		args = append(args, "--auto-update")
	}
	if cfg.UpdateInfoFile != "" {
		args = append(args, "--update-info-file", cfg.UpdateInfoFile)
	}
	if cfg.ClientUpdateSync {
		args = append(args, "--client-update-sync")
	}
	if cfg.ClientUpdateAuto {
		args = append(args, "--client-update-auto")
	}
	if cfg.ClientUpdateInterval != "" {
		args = append(args, "--client-update-interval", cfg.ClientUpdateInterval)
	}
	if cfg.ClientUpdateSources != "" {
		args = append(args, "--client-update-sources", cfg.ClientUpdateSources)
	}
	if cfg.AdvertiseSTUN != "" {
		args = append(args, "--advertise-stun", cfg.AdvertiseSTUN)
	}
	if cfg.DirectoryURL != "" {
		args = append(args, "--directory-url", cfg.DirectoryURL)
	}
	if cfg.DirectoryRefresh != "" {
		args = append(args, "--directory-refresh", cfg.DirectoryRefresh)
	}
	if ver := normalizeMinClientVersion(cfg.MinClientVersion); ver != "" {
		args = append(args, "--min-client-version", ver)
		if cfg.OutdatedRelayLimit != "" {
			args = append(args, "--outdated-relay-limit", cfg.OutdatedRelayLimit)
		}
		if cfg.OutdatedCooldown != "" {
			args = append(args, "--outdated-cooldown", cfg.OutdatedCooldown)
		}
	}
	if cfg.ExtListen != "" {
		args = append(args, "--ext-listen", cfg.ExtListen,
			"--ext-buffer-mb", strconv.Itoa(intOr(cfg.ExtBufferMB, extapi.DefaultBufferMB)),
			"--ext-spill-mb", strconv.Itoa(intOr(cfg.ExtSpillMB, extapi.DefaultSpillMB)))
		if cfg.ExtKeyFile != "" {
			args = append(args, "--ext-key-file", cfg.ExtKeyFile)
		}
	}
	if cfg.Web {
		args = append(args, "--web")
	}
	if cfg.WebListen != "" {
		args = append(args, "--web-listen", cfg.WebListen)
	}
	if cfg.WebPlain {
		args = append(args, "--web-plain")
	}
	if cfg.WebDir != "" {
		args = append(args, "--web-dir", cfg.WebDir)
	}
	if cfg.WebOrigins != "" {
		args = append(args, "--web-origins", cfg.WebOrigins)
	}
	return args
}

func ensureWindowsServiceConfig(paths windowsServicePaths, source string) error {
	if err := os.MkdirAll(filepath.Dir(paths.auditFile), 0750); err != nil {
		return fmt.Errorf("create log directory: %w", err)
	}
	if err := os.MkdirAll(paths.certsDir, 0750); err != nil {
		return fmt.Errorf("create cert directory: %w", err)
	}

	defaults := defaultWindowsServiceConfig(paths)
	if source != "" {
		cfg, err := loadWindowsServiceConfig(source, defaults)
		if err != nil {
			return err
		}
		return writeWindowsServiceConfig(paths.configFile, cfg, true)
	}
	if _, err := os.Stat(paths.configFile); err == nil {
		_, err = loadWindowsServiceConfig(paths.configFile, defaults)
		return err
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return writeWindowsServiceConfig(paths.configFile, defaults, false)
}

func writeWindowsServiceConfig(path string, cfg windowsServiceConfig, replace bool) error {
	if err := cfg.validate(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
		return err
	}
	if !replace {
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0640)
		if err != nil {
			return err
		}
		if _, err = file.Write(data); err == nil {
			err = file.Sync()
		}
		if closeErr := file.Close(); err == nil {
			err = closeErr
		}
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), ".config-*.tmp")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if _, err = temp.Write(data); err == nil {
		err = temp.Sync()
	}
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return replaceFileWindows(tempPath, path)
}
