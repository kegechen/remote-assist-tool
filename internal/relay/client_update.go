package relay

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/update"
	"github.com/remote-assist/tool/pkg/relayext"
)

const (
	clientUpdateFileName = "client-update.json"

	defaultClientUpdateIntervalSec = 600 // 10 分钟
	minClientUpdateIntervalSec     = 60
	maxClientUpdateIntervalSec     = 86400

	clientUpdatePerSourceTimeout = 8 * time.Second
	clientUpdateTotalTimeout     = 30 * time.Second
	clientUpdateMaxBodyBytes     = 256 << 10 // 256 KiB
	clientUpdateMaxRedirects     = 5
	clientUpdateMaxSources       = 8

	// DefaultClientUpdateDownloadURL 默认客户端下载链接模板（使用镜像站，国内直连可用）。
	DefaultClientUpdateDownloadURL = "https://gh.ifly.qzz.io/remote-assist-tool/download/{version}/remote-assist-cli-{os}-{arch}{ext}"
	// DefaultClientUpdateReleasePage 默认 Release 页面模板。
	DefaultClientUpdateReleasePage = update.DefaultReleasePage
	// defaultClientUpdateGitHubRepo 官方 GitHub 仓库基址（用于补全裸代理域名）。
	defaultClientUpdateGitHubRepo = "https://github.com/kegechen/remote-assist-tool"
)

// DefaultClientUpdateSources 默认上游校验源：仅直连官方 GitHub 仓库拉取版本与 SHA256SUMS，
// 避免默认信任公网第三方 TLS 终结代理或与下载源同源的镜像（防供应链篡改）；
// 确需自定义内网镜像时可通过配置显式指定。
var DefaultClientUpdateSources = []string{
	"https://github.com/kegechen/remote-assist-tool",
}

// requiredClientUpdateAssets 正式发版必须齐全的 5 个 CLI 平台产物及其平台键（已移除 windows/arm64）。
var requiredClientUpdateAssets = map[string]string{
	"remote-assist-cli-windows-amd64.exe": "windows/amd64",
	"remote-assist-cli-linux-amd64":       "linux/amd64",
	"remote-assist-cli-linux-arm64":       "linux/arm64",
	"remote-assist-cli-darwin-amd64":      "darwin/amd64",
	"remote-assist-cli-darwin-arm64":      "darwin/arm64",
}

var (
	// ErrClientUpdateInvalid 表示客户端更新配置参数不合法（对应 HTTP 400）。
	ErrClientUpdateInvalid = errors.New("invalid client update config")
	// ErrClientUpdateNotManageable 表示未配置 --state-dir，无法持久化管理客户端更新配置（对应 HTTP 400/503）。
	ErrClientUpdateNotManageable = errors.New("client update management requires --state-dir")
	// ErrClientUpdateFetchFailed 表示从上游源拉取版本或校验和失败（对应 HTTP 502）。
	ErrClientUpdateFetchFailed = errors.New("failed to fetch client release info")
)

var (
	releaseTagInURLRE  = regexp.MustCompile(`/releases/tag/(v\d+\.\d+\.\d+)(?:[/?#"'<\s]|$)`)
	downloadVerInURLRE = regexp.MustCompile(`/download/(v\d+\.\d+\.\d+)/`)
)

// clientUpdateDiskState 是 state_dir/client-update.json 的持久化格式。
type clientUpdateDiskState struct {
	Managed         bool                        `json:"managed"`
	Config          relayext.ClientUpdateConfig `json:"config"`
	ResolvedVersion string                      `json:"resolved_version,omitempty"`
	ResolvedSHA256  map[string]string           `json:"resolved_sha256,omitempty"`
	Sync            relayext.ClientUpdateSyncState `json:"sync"`
}

// clientUpdateManager 管理客户端更新公告的自动拉取、持久化与动态切换。
type clientUpdateManager struct {
	srv        *Server
	statePath  string // 空 = 无 state-dir（只读不可写）
	httpClient *http.Client
	allowHTTP  bool // 仅测试注入：允许 httptest 的 http:// 源
	clock      func() time.Time

	// syncSem 容量 1 的信号量，串行化联网拉取 + 落盘并支持 ctx.Done() 中止等待，
	// 防止并发同步或慢拉取阻塞突破 extapi 45s 写超时。
	syncSem chan struct{}

	mu              sync.Mutex
	managed         bool
	cfg             relayext.ClientUpdateConfig
	resolvedVersion string
	resolvedSHA256  map[string]string
	syncState       relayext.ClientUpdateSyncState
	notifyCh        chan struct{}
}

func newClientUpdateManager(srv *Server, cfg *Config) *clientUpdateManager {
	statePath := ""
	var httpClient *http.Client
	allowHTTP := false
	if cfg != nil {
		if strings.TrimSpace(cfg.StateDir) != "" {
			statePath = filepath.Join(cfg.StateDir, clientUpdateFileName)
		}
		httpClient = cfg.clientUpdateHTTPClient
		allowHTTP = cfg.clientUpdateAllowHTTP
	}
	if httpClient == nil {
		httpClient = newSafeClientUpdateHTTPClient(allowHTTP)
	}
	m := &clientUpdateManager{
		srv:        srv,
		statePath:  statePath,
		httpClient: httpClient,
		allowHTTP:  allowHTTP,
		clock:      time.Now,
		syncSem:    make(chan struct{}, 1),
		notifyCh:   make(chan struct{}, 1),
		cfg: relayext.ClientUpdateConfig{
			Mode:        relayext.ClientUpdateModeAuto,
			DownloadURL: DefaultClientUpdateDownloadURL,
			ReleasePage: DefaultClientUpdateReleasePage,
			IntervalSec: defaultClientUpdateIntervalSec,
		},
	}

	// 1. 优先恢复 state_dir/client-update.json 中已持久化的看板/动态配置。
	if statePath != "" {
		if disk, err := loadClientUpdateDiskState(statePath); err == nil {
			m.managed = disk.Managed
			m.cfg = m.normalizeStoredClientUpdateConfig(disk.Config)
			m.resolvedVersion = disk.ResolvedVersion
			m.resolvedSHA256 = filterRequiredSHA256(disk.ResolvedSHA256)
			m.syncState = disk.Sync
			m.syncState.InProgress = false
			if m.managed {
				srv.updateInfoValue.Store(m.buildEffectiveLocked())
			}
			return m
		} else if !errors.Is(err, os.ErrNotExist) {
			log.Printf("client update state load failed (%s): %v", statePath, err)
		}
	}

	// 2. 没有持久化文件时，若启动参数显式开启了自动同步，则按启动参数接管。
	if cfg != nil && cfg.ClientUpdateSync {
		intervalSec := int(cfg.ClientUpdateInterval / time.Second)
		if intervalSec < minClientUpdateIntervalSec {
			intervalSec = defaultClientUpdateIntervalSec
		}
		if intervalSec > maxClientUpdateIntervalSec {
			intervalSec = maxClientUpdateIntervalSec
		}
		dlURL := strings.TrimSpace(cfg.Update.DownloadURL)
		if dlURL == "" || !update.SafeURL(dlURL) {
			dlURL = DefaultClientUpdateDownloadURL
		}
		relPage := strings.TrimSpace(cfg.Update.ReleasePage)
		if relPage == "" || !update.SafeURL(relPage) {
			relPage = DefaultClientUpdateReleasePage
		}
		var validSources []string
		for _, raw := range cfg.ClientUpdateSources {
			s := strings.TrimSpace(raw)
			if s == "" {
				continue
			}
			if err := m.checkSourceURL(s); err != nil {
				log.Printf("ignoring invalid client update source %q: %v", s, err)
				continue
			}
			validSources = append(validSources, strings.TrimRight(s, "/"))
			if len(validSources) >= clientUpdateMaxSources {
				break
			}
		}
		m.managed = true
		m.cfg = relayext.ClientUpdateConfig{
			Enabled:     true,
			AutoUpdate:  cfg.ClientUpdateAuto,
			Mode:        relayext.ClientUpdateModeAuto,
			DownloadURL: dlURL,
			ReleasePage: relPage,
			Sources:     validSources,
			IntervalSec: intervalSec,
		}
	}
	return m
}

// blockedSSRFPrefixes 覆盖 Go netip.Addr 默认未判为 Private/Loopback 的特殊保留与内网段：
// 包含 CGNAT 100.64.0.0/10（Tailscale 内网与阿里云元数据 100.100.100.200）、0.0.0.0/8、
// NAT64 64:ff9b::/96 等，杜绝绕过 SSRF 防护探测内网/管理面。
var blockedSSRFPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("fec0::/10"),
}

// isBlockedSSRFIP 拒绝回环、私网、CGNAT/Tailnet、链路本地（含云元数据）、组播、保留段与未指定地址。
func isBlockedSSRFIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	if !addr.IsValid() ||
		addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		addr.IsInterfaceLocalMulticast() {
		return true
	}
	for _, p := range blockedSSRFPrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

func newSafeClientUpdateHTTPClient(allowPrivate bool) *http.Client {
	dialer := &net.Dialer{
		Timeout:   8 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	dialCtx := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if allowPrivate {
			return dialer.DialContext(ctx, network, addr)
		}
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("invalid address: %w", err)
		}
		if ip := net.ParseIP(host); ip != nil {
			if isBlockedSSRFIP(ip) {
				return nil, fmt.Errorf("blocked non-public address %s", ip.String())
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		}
		ips, err := net.DefaultResolver.LookupIP(ctx, "ip", host)
		if err != nil || len(ips) == 0 {
			return nil, fmt.Errorf("resolve host failed: %w", err)
		}
		var lastErr error
		for _, ip := range ips {
			if isBlockedSSRFIP(ip) {
				return nil, fmt.Errorf("blocked non-public resolved address for host")
			}
		}
		for _, ip := range ips {
			conn, derr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if derr == nil {
				return conn, nil
			}
			lastErr = derr
		}
		return nil, lastErr
	}
	return &http.Client{
		Transport: &http.Transport{
			// 强制直连（不走环境变量代理），确保 DialContext 始终校验真实目标域名解析后的公网 IP，
			// 避免代理位于 127.0.0.1 被误拦或经公网 CONNECT 代理绕过 SSRF 检查。
			Proxy:                 nil,
			DialContext:           dialCtx,
			TLSHandshakeTimeout:   8 * time.Second,
			ResponseHeaderTimeout: 10 * time.Second,
			IdleConnTimeout:       30 * time.Second,
		},
	}
}

// ValidateClientUpdateSource 供 CLI 与 Windows 服务配置校验自定义更新源 URL。
func ValidateClientUpdateSource(raw string) error {
	return checkClientUpdateSourceURL(raw, false)
}

func (m *clientUpdateManager) normalizeStoredClientUpdateConfig(c relayext.ClientUpdateConfig) relayext.ClientUpdateConfig {
	if c.Mode != relayext.ClientUpdateModeAuto && c.Mode != relayext.ClientUpdateModePinned {
		c.Mode = relayext.ClientUpdateModeAuto
	}
	if strings.TrimSpace(c.DownloadURL) == "" || !update.SafeURL(strings.TrimSpace(c.DownloadURL)) {
		c.DownloadURL = DefaultClientUpdateDownloadURL
	}
	if strings.TrimSpace(c.ReleasePage) == "" || !update.SafeURL(strings.TrimSpace(c.ReleasePage)) {
		c.ReleasePage = DefaultClientUpdateReleasePage
	}
	if c.IntervalSec < minClientUpdateIntervalSec || c.IntervalSec > maxClientUpdateIntervalSec {
		c.IntervalSec = defaultClientUpdateIntervalSec
	}
	if len(c.Sources) > 0 {
		cleaned := make([]string, 0, len(c.Sources))
		for _, raw := range c.Sources {
			s := strings.TrimSpace(raw)
			if s == "" {
				continue
			}
			if err := m.checkSourceURL(s); err != nil {
				log.Printf("dropping invalid stored client update source %q: %v", s, err)
				continue
			}
			cleaned = append(cleaned, strings.TrimRight(s, "/"))
			if len(cleaned) >= clientUpdateMaxSources {
				break
			}
		}
		c.Sources = cleaned
	}
	return c
}

func loadClientUpdateDiskState(path string) (clientUpdateDiskState, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return clientUpdateDiskState{}, err
	}
	var disk clientUpdateDiskState
	if err := json.Unmarshal(data, &disk); err != nil {
		return clientUpdateDiskState{}, err
	}
	return disk, nil
}

func saveClientUpdateDiskState(path string, disk clientUpdateDiskState) error {
	if path == "" {
		return ErrClientUpdateNotManageable
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(disk, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	f, err := os.CreateTemp(dir, ".client-update-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func (m *clientUpdateManager) isManaged() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.managed
}

func (m *clientUpdateManager) canManage() (bool, string) {
	if m == nil || m.statePath == "" {
		return false, "未配置 --state-dir，无法持久化保存客户端下发配置"
	}
	return true, ""
}

func (m *clientUpdateManager) notifyLoop() {
	select {
	case m.notifyCh <- struct{}{}:
	default:
	}
}

// buildEffectiveLocked 根据当前动态策略与缓存校验和构造 proto.UpdateInfo。调用方需持有 m.mu。
func (m *clientUpdateManager) buildEffectiveLocked() proto.UpdateInfo {
	if !m.managed || !m.cfg.Enabled {
		return proto.UpdateInfo{}
	}
	ver := m.resolvedVersion
	if m.cfg.Mode == relayext.ClientUpdateModePinned {
		if norm, ok := update.NormalizeRelease(m.cfg.PinnedVersion); ok {
			ver = norm
		}
	}
	if ver == "" {
		return proto.UpdateInfo{}
	}
	dlTemplate := strings.TrimSpace(m.cfg.DownloadURL)
	if dlTemplate == "" {
		dlTemplate = DefaultClientUpdateDownloadURL
	}
	relTemplate := strings.TrimSpace(m.cfg.ReleasePage)
	if relTemplate == "" {
		relTemplate = DefaultClientUpdateReleasePage
	}
	// 将模板中的 {version} 展开为确定版本号，与 update-info-file 语义保持一致。
	dlURL := strings.ReplaceAll(dlTemplate, "{version}", ver)
	relURL := strings.ReplaceAll(relTemplate, "{version}", ver)

	info := proto.UpdateInfo{
		LatestVersion: ver,
		DownloadURL:   dlURL,
		ReleasePage:   relURL,
	}
	if m.cfg.AutoUpdate && m.resolvedVersion == ver && hasAllRequiredSHA256(m.resolvedSHA256) {
		info.AutoUpdate = true
		info.SHA256ByPlatform = copyStringMap(m.resolvedSHA256)
	}
	return normalizeUpdateInfo(info)
}

func (m *clientUpdateManager) status() relayext.ClientUpdateStatus {
	can, reason := m.canManage()
	eff := m.srv.updateInfo()

	m.mu.Lock()
	managed := m.managed
	cfg := m.cfg
	cfg.Sources = append([]string(nil), m.cfg.Sources...)
	syncState := m.syncState
	m.mu.Unlock()

	platforms := make([]string, 0, len(eff.SHA256ByPlatform))
	for k := range eff.SHA256ByPlatform {
		platforms = append(platforms, k)
	}
	sort.Strings(platforms)

	return relayext.ClientUpdateStatus{
		Managed:            managed,
		CanManage:          can,
		CannotManageReason: reason,
		Config:             cfg,
		Effective: relayext.ClientUpdateEffective{
			LatestVersion: eff.LatestVersion,
			DownloadURL:   eff.DownloadURL,
			ReleasePage:   eff.ReleasePage,
			AutoUpdate:    eff.AutoUpdate,
			Platforms:     platforms,
		},
		Sync:               syncState,
		DefaultSources:     append([]string(nil), DefaultClientUpdateSources...),
		DefaultDownloadURL: DefaultClientUpdateDownloadURL,
		DefaultReleasePage: DefaultClientUpdateReleasePage,
	}
}

// validateConfig 校验并归一化提交的策略配置。
func (m *clientUpdateManager) validateConfig(in relayext.ClientUpdateConfig) (relayext.ClientUpdateConfig, error) {
	out := in
	out.Mode = strings.ToLower(strings.TrimSpace(out.Mode))
	if out.Mode == "" {
		out.Mode = relayext.ClientUpdateModeAuto
	}
	if out.Mode != relayext.ClientUpdateModeAuto && out.Mode != relayext.ClientUpdateModePinned {
		return out, fmt.Errorf("%w: mode must be auto or pinned", ErrClientUpdateInvalid)
	}

	out.PinnedVersion = strings.TrimSpace(out.PinnedVersion)
	if out.Mode == relayext.ClientUpdateModePinned && out.Enabled {
		norm, ok := update.NormalizeRelease(out.PinnedVersion)
		if !ok {
			return out, fmt.Errorf("%w: pinned_version must be a release version like v1.8.1", ErrClientUpdateInvalid)
		}
		out.PinnedVersion = norm
	} else if out.PinnedVersion != "" {
		norm, ok := update.NormalizeRelease(out.PinnedVersion)
		if !ok {
			return out, fmt.Errorf("%w: pinned_version must be a release version like v1.8.1", ErrClientUpdateInvalid)
		}
		out.PinnedVersion = norm
	}

	out.DownloadURL = strings.TrimSpace(out.DownloadURL)
	if out.DownloadURL == "" {
		out.DownloadURL = DefaultClientUpdateDownloadURL
	}
	if !update.SafeURL(out.DownloadURL) {
		return out, fmt.Errorf("%w: download_url must be an https URL without spaces or control characters", ErrClientUpdateInvalid)
	}

	out.ReleasePage = strings.TrimSpace(out.ReleasePage)
	if out.ReleasePage == "" {
		out.ReleasePage = DefaultClientUpdateReleasePage
	}
	if !update.SafeURL(out.ReleasePage) {
		return out, fmt.Errorf("%w: release_page must be an https URL without spaces or control characters", ErrClientUpdateInvalid)
	}

	if out.IntervalSec == 0 {
		out.IntervalSec = defaultClientUpdateIntervalSec
	}
	if out.IntervalSec < minClientUpdateIntervalSec || out.IntervalSec > maxClientUpdateIntervalSec {
		return out, fmt.Errorf("%w: interval_sec must be between %d and %d", ErrClientUpdateInvalid, minClientUpdateIntervalSec, maxClientUpdateIntervalSec)
	}

	if len(out.Sources) > clientUpdateMaxSources {
		return out, fmt.Errorf("%w: at most %d sources are allowed", ErrClientUpdateInvalid, clientUpdateMaxSources)
	}
	cleanedSources := make([]string, 0, len(out.Sources))
	for _, raw := range out.Sources {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if err := m.checkSourceURL(s); err != nil {
			return out, fmt.Errorf("%w: source %q: %v", ErrClientUpdateInvalid, s, err)
		}
		cleanedSources = append(cleanedSources, strings.TrimRight(s, "/"))
	}
	out.Sources = cleanedSources
	return out, nil
}

func (m *clientUpdateManager) checkSourceURL(raw string) error {
	return checkClientUpdateSourceURL(raw, m.allowHTTP)
}

func checkClientUpdateSourceURL(raw string, allowHTTP bool) error {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return errors.New("invalid URL")
	}
	if u.User != nil {
		return errors.New("userinfo is not allowed in URL")
	}
	if u.Scheme != "https" && !(allowHTTP && u.Scheme == "http") {
		return errors.New("must use https")
	}
	for _, r := range raw {
		if r <= 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return errors.New("contains whitespace or control characters")
		}
	}
	if !allowHTTP {
		host := strings.TrimRight(strings.ToLower(u.Hostname()), ".")
		if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") {
			return errors.New("private or local host is not allowed")
		}
		if ip := net.ParseIP(host); ip != nil && isBlockedSSRFIP(ip) {
			return errors.New("non-public IP address is not allowed")
		}
	}
	return nil
}

func (m *clientUpdateManager) acquireSync(ctx context.Context) error {
	select {
	case m.syncSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *clientUpdateManager) releaseSync() {
	<-m.syncSem
}

// setConfig 应用新的客户端下发策略。需要新版本校验和时会立即联网拉取；拉取或落盘失败不破坏旧生效状态。
func (m *clientUpdateManager) setConfig(ctx context.Context, req relayext.ClientUpdateRequest) (relayext.ClientUpdateStatus, error) {
	if ok, _ := m.canManage(); !ok {
		return relayext.ClientUpdateStatus{}, ErrClientUpdateNotManageable
	}
	cfg, err := m.validateConfig(req.ClientUpdateConfig)
	if err != nil {
		return relayext.ClientUpdateStatus{}, err
	}

	if err := m.acquireSync(ctx); err != nil {
		return relayext.ClientUpdateStatus{}, fmt.Errorf("%w: %v", ErrClientUpdateFetchFailed, err)
	}
	defer m.releaseSync()

	m.mu.Lock()
	prevManaged := m.managed
	prevEnabled := m.cfg.Enabled
	prevMode := m.cfg.Mode
	curVer := m.resolvedVersion
	curSHA := copyStringMap(m.resolvedSHA256)
	curSync := m.syncState
	m.mu.Unlock()

	resolvedVer := curVer
	resolvedSHA := curSHA
	nextSync := curSync

	needFetch := false
	targetVer := ""
	if cfg.Enabled {
		if cfg.Mode == relayext.ClientUpdateModePinned {
			targetVer = cfg.PinnedVersion
			if resolvedVer != targetVer || !hasAllRequiredSHA256(resolvedSHA) {
				needFetch = true
			}
		} else {
			// auto 模式：首次接管、从关闭/锁定切回自动、还没有已校验版本、或需要 auto_update 但缺 5 平台校验和时立即拉取一次。
			if !prevManaged || !prevEnabled || prevMode != relayext.ClientUpdateModeAuto ||
				resolvedVer == "" || (cfg.AutoUpdate && !hasAllRequiredSHA256(resolvedSHA)) {
				needFetch = true
			}
		}
	}

	if needFetch {
		m.setInProgress(true)
		ver, sums, usedSrc, fetchErr := m.fetchRelease(ctx, cfg.Sources, targetVer)
		nowMS := m.clock().UnixMilli()
		m.setInProgress(false)
		if fetchErr != nil {
			m.mu.Lock()
			m.syncState.LastSyncAtMS = nowMS
			m.syncState.LastError = fetchErr.Error()
			m.mu.Unlock()
			return relayext.ClientUpdateStatus{}, fmt.Errorf("%w: %v", ErrClientUpdateFetchFailed, fetchErr)
		}
		resolvedVer = ver
		resolvedSHA = sums
		nextSync.LastSyncAtMS = nowMS
		nextSync.LastSuccessAtMS = nowMS
		nextSync.LastSource = usedSrc
		nextSync.LastVersion = ver
		nextSync.LastError = ""
		nextSync.InProgress = false
	}

	disk := clientUpdateDiskState{
		Managed:         true,
		Config:          cfg,
		ResolvedVersion: resolvedVer,
		ResolvedSHA256:  resolvedSHA,
		Sync:            nextSync,
	}
	if err := saveClientUpdateDiskState(m.statePath, disk); err != nil {
		return relayext.ClientUpdateStatus{}, fmt.Errorf("save client update state: %w", err)
	}

	m.mu.Lock()
	m.managed = true
	m.cfg = cfg
	m.resolvedVersion = resolvedVer
	m.resolvedSHA256 = copyStringMap(resolvedSHA)
	m.syncState = nextSync
	eff := m.buildEffectiveLocked()
	m.mu.Unlock()

	m.srv.updateInfoValue.Store(eff)
	m.notifyLoop()
	log.Printf("client update config updated (actor=%q, enabled=%v, mode=%s, auto_update=%v, effective=%q)",
		req.Actor, cfg.Enabled, cfg.Mode, eff.AutoUpdate, eff.LatestVersion)
	return m.status(), nil
}

// syncNow 立即从上游拉取一次最新版本（auto 模式）或锁定版本（pinned 模式）并更新生效公告。
func (m *clientUpdateManager) syncNow(ctx context.Context, actor string, persist bool) (relayext.ClientUpdateStatus, error) {
	if err := m.acquireSync(ctx); err != nil {
		return m.status(), fmt.Errorf("%w: %v", ErrClientUpdateFetchFailed, err)
	}
	defer m.releaseSync()

	m.mu.Lock()
	managed := m.managed
	cfg := m.cfg
	cfg.Sources = append([]string(nil), m.cfg.Sources...)
	prevVer := m.resolvedVersion
	m.mu.Unlock()

	if !managed {
		// 未接管时（例如看板直接点「立即检查」），按 auto 模式查询但不强行接管静态配置。
		return m.status(), fmt.Errorf("%w: 尚未启用动态下发策略，请先保存配置", ErrClientUpdateInvalid)
	}
	targetVer := ""
	if cfg.Mode == relayext.ClientUpdateModePinned {
		targetVer = cfg.PinnedVersion
		if targetVer == "" {
			return m.status(), fmt.Errorf("%w: pinned_version is empty", ErrClientUpdateInvalid)
		}
	}

	m.setInProgress(true)
	ver, sums, usedSrc, fetchErr := m.fetchRelease(ctx, cfg.Sources, targetVer)
	nowMS := m.clock().UnixMilli()
	m.setInProgress(false)
	if fetchErr != nil {
		m.mu.Lock()
		m.syncState.LastSyncAtMS = nowMS
		m.syncState.LastError = fetchErr.Error()
		m.mu.Unlock()
		return m.status(), fmt.Errorf("%w: %v", ErrClientUpdateFetchFailed, fetchErr)
	}

	// auto 模式下防止某个缓存过期的镜像源导致版本倒退。
	if cfg.Mode == relayext.ClientUpdateModeAuto && prevVer != "" && update.Newer(prevVer, ver) {
		msg := fmt.Sprintf("上游源 %s 返回旧版本 %s（低于当前已生效 %s），已忽略", usedSrc, ver, prevVer)
		m.mu.Lock()
		m.syncState.LastSyncAtMS = nowMS
		m.syncState.LastError = msg
		m.mu.Unlock()
		return m.status(), fmt.Errorf("%w: %s", ErrClientUpdateFetchFailed, msg)
	}

	m.mu.Lock()
	nextSync := m.syncState
	nextSync.LastSyncAtMS = nowMS
	nextSync.LastSuccessAtMS = nowMS
	nextSync.LastSource = usedSrc
	nextSync.LastVersion = ver
	nextSync.LastError = ""
	nextSync.InProgress = false
	cfgSnapshot := m.cfg
	m.mu.Unlock()

	if persist && m.statePath != "" {
		disk := clientUpdateDiskState{
			Managed:         true,
			Config:          cfgSnapshot,
			ResolvedVersion: ver,
			ResolvedSHA256:  sums,
			Sync:            nextSync,
		}
		if err := saveClientUpdateDiskState(m.statePath, disk); err != nil {
			log.Printf("client update state save failed: %v", err)
		}
	}

	m.mu.Lock()
	m.resolvedVersion = ver
	m.resolvedSHA256 = copyStringMap(sums)
	m.syncState = nextSync
	eff := m.buildEffectiveLocked()
	m.mu.Unlock()

	m.srv.updateInfoValue.Store(eff)
	if ver != prevVer {
		log.Printf("client update synced: %s -> %s (source=%s, actor=%q, auto_update=%v)", prevVer, ver, usedSrc, actor, eff.AutoUpdate)
	}
	return m.status(), nil
}

func (m *clientUpdateManager) setInProgress(v bool) {
	m.mu.Lock()
	m.syncState.InProgress = v
	m.mu.Unlock()
}

// loop 后台定时拉取循环：仅在 managed && enabled && mode==auto 时按间隔自动拉取最新版本。
func (m *clientUpdateManager) loop(ctx context.Context) {
	if m == nil {
		return
	}
	// 启动时若已开启自动同步且尚无已校验版本，立刻拉一次。
	m.mu.Lock()
	initialSync := m.managed && m.cfg.Enabled && m.cfg.Mode == relayext.ClientUpdateModeAuto
	m.mu.Unlock()
	if initialSync {
		if _, err := m.syncNow(ctx, "startup", true); err != nil {
			log.Printf("client update initial sync failed: %v", err)
		}
	}

	for {
		m.mu.Lock()
		active := m.managed && m.cfg.Enabled && m.cfg.Mode == relayext.ClientUpdateModeAuto
		interval := time.Duration(m.cfg.IntervalSec) * time.Second
		if interval < time.Duration(minClientUpdateIntervalSec)*time.Second {
			interval = time.Duration(defaultClientUpdateIntervalSec) * time.Second
		}
		m.mu.Unlock()

		if !active {
			select {
			case <-ctx.Done():
				return
			case <-m.notifyCh:
				continue
			}
		}

		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-m.notifyCh:
			timer.Stop()
			continue
		case <-timer.C:
			if _, err := m.syncNow(ctx, "auto", true); err != nil {
				log.Printf("client update auto sync failed: %v", err)
			}
		}
	}
}

// fetchRelease 按顺序尝试上游源链，获取目标版本（targetVer 为空时自动取最新正式版）及全部 5 平台 SHA256SUMS。
func (m *clientUpdateManager) fetchRelease(ctx context.Context, customSources []string, targetVer string) (ver string, sums map[string]string, usedSource string, err error) {
	sources := customSources
	if len(sources) == 0 {
		sources = DefaultClientUpdateSources
	}
	totalCtx, cancel := context.WithTimeout(ctx, clientUpdateTotalTimeout)
	defer cancel()

	var errs []string
	for _, rawSrc := range sources {
		if totalCtx.Err() != nil {
			errs = append(errs, "total timeout reached")
			break
		}
		src := strings.TrimRight(strings.TrimSpace(rawSrc), "/")
		if src == "" {
			continue
		}
		v, s, ferr := m.fetchFromOneSource(totalCtx, src, targetVer)
		if ferr == nil {
			return v, s, src, nil
		}
		errs = append(errs, fmt.Sprintf("%s: %v", src, ferr))
	}
	if len(errs) == 0 {
		return "", nil, "", errors.New("no upstream sources configured")
	}
	return "", nil, "", errors.New(strings.Join(errs, "; "))
}

// fetchFromOneSource 从单个上游源获取版本与完整的 5 平台校验和。
// 自动区分：
//   - Listing 源（路径以 /download 结尾，如 https://gh.ifly.qzz.io/remote-assist-tool/download）：
//     查 <src>/latest 列表拿到最高版本，再拉 <src>/<ver>/SHA256SUMS；
//   - GitHub / 代理前缀源（如 https://github.com/kegechen/remote-assist-tool、
//     https://gh-proxy.org/https://github.com/kegechen/remote-assist-tool 或裸域名 https://gh-proxy.org）：
//     查 <repoBase>/releases/latest 拿到最新 tag，再拉 <repoBase>/releases/download/<ver>/SHA256SUMS。
func (m *clientUpdateManager) fetchFromOneSource(ctx context.Context, src, targetVer string) (string, map[string]string, error) {
	srcCtx, cancel := context.WithTimeout(ctx, clientUpdatePerSourceTimeout)
	defer cancel()

	if isListingSource(src) {
		ver := targetVer
		if ver == "" {
			body, err := m.httpGetSmall(srcCtx, src+"/latest", true)
			if err != nil {
				return "", nil, fmt.Errorf("fetch /latest: %w", err)
			}
			v, err := parseLatestVersionFromListing(body)
			if err != nil {
				return "", nil, err
			}
			ver = v
		}
		sumsBody, err := m.httpGetSmall(srcCtx, src+"/"+ver+"/SHA256SUMS", true)
		if err != nil {
			return "", nil, fmt.Errorf("fetch %s SHA256SUMS: %w", ver, err)
		}
		sums, err := parseRequiredSHA256SUMS(sumsBody)
		if err != nil {
			return "", nil, err
		}
		return ver, sums, nil
	}

	repoBase := normalizeGitHubRepoSource(src)
	ver := targetVer
	if ver == "" {
		v, err := m.fetchLatestTagFromGitHubStyle(srcCtx, repoBase)
		if err != nil {
			return "", nil, err
		}
		ver = v
	}
	sumsBody, err := m.httpGetSmall(srcCtx, repoBase+"/releases/download/"+ver+"/SHA256SUMS", true)
	if err != nil {
		return "", nil, fmt.Errorf("fetch %s SHA256SUMS: %w", ver, err)
	}
	sums, err := parseRequiredSHA256SUMS(sumsBody)
	if err != nil {
		return "", nil, err
	}
	return ver, sums, nil
}

func isListingSource(src string) bool {
	u, err := url.Parse(src)
	if err != nil {
		return false
	}
	p := strings.TrimRight(u.Path, "/")
	return strings.HasSuffix(p, "/download") && !strings.EqualFold(u.Hostname(), "github.com")
}

// normalizeGitHubRepoSource 把裸代理域名（如 https://gh-proxy.org）补全为仓库前缀。
func normalizeGitHubRepoSource(src string) string {
	src = strings.TrimRight(src, "/")
	u, err := url.Parse(src)
	if err != nil {
		return src
	}
	if u.Path == "" || u.Path == "/" {
		if !strings.EqualFold(u.Hostname(), "github.com") {
			return src + "/" + defaultClientUpdateGitHubRepo
		}
		return defaultClientUpdateGitHubRepo
	}
	return src
}

func (m *clientUpdateManager) fetchLatestTagFromGitHubStyle(ctx context.Context, repoBase string) (string, error) {
	latestURL := repoBase + "/releases/latest"
	if err := m.checkSourceURL(latestURL); err != nil {
		return "", err
	}
	var foundTag string
	client := *m.httpClient
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := m.checkSourceURL(req.URL.String()); err != nil {
			return err
		}
		if tag := extractTagFromURL(req.URL.String()); tag != "" {
			foundTag = tag
			return http.ErrUseLastResponse
		}
		if len(via) >= clientUpdateMaxRedirects {
			return errors.New("too many redirects")
		}
		return nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, latestURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "remote-assist-relay")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if foundTag != "" {
		return foundTag, nil
	}
	if loc := resp.Header.Get("Location"); loc != "" {
		if tag := extractTagFromURL(loc); tag != "" {
			return tag, nil
		}
	}
	if tag := extractTagFromURL(resp.Request.URL.String()); tag != "" {
		return tag, nil
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d from %s", resp.StatusCode, latestURL)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, clientUpdateMaxBodyBytes))
	if err != nil {
		return "", err
	}
	if tag := extractTagFromURL(string(body)); tag != "" {
		return tag, nil
	}
	return "", errors.New("no release tag found in /releases/latest response")
}

func extractTagFromURL(s string) string {
	matches := releaseTagInURLRE.FindAllStringSubmatch(s, -1)
	var best string
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		norm, ok := update.NormalizeRelease(m[1])
		if !ok {
			continue
		}
		if best == "" || update.Newer(norm, best) {
			best = norm
		}
	}
	return best
}

func (m *clientUpdateManager) httpGetSmall(ctx context.Context, rawURL string, followRedirects bool) (string, error) {
	if err := m.checkSourceURL(rawURL); err != nil {
		return "", err
	}
	client := *m.httpClient
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !followRedirects {
			return http.ErrUseLastResponse
		}
		if err := m.checkSourceURL(req.URL.String()); err != nil {
			return err
		}
		if len(via) >= clientUpdateMaxRedirects {
			return errors.New("too many redirects")
		}
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "remote-assist-relay")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, clientUpdateMaxBodyBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > clientUpdateMaxBodyBytes {
		return "", errors.New("response too large")
	}
	return string(data), nil
}

// parseLatestVersionFromListing 从镜像站 /latest 文本列表提取最高正式版（要求包含 SHA256SUMS 行）。
func parseLatestVersionFromListing(body string) (string, error) {
	var best string
	hasSums := map[string]bool{}
	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 8<<10), clientUpdateMaxBodyBytes)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		m := downloadVerInURLRE.FindStringSubmatch(line)
		if len(m) < 2 {
			continue
		}
		norm, ok := update.NormalizeRelease(m[1])
		if !ok {
			continue
		}
		if strings.HasSuffix(line, "/SHA256SUMS") {
			hasSums[norm] = true
		}
		if best == "" || update.Newer(norm, best) {
			best = norm
		}
	}
	if err := sc.Err(); err != nil {
		return "", fmt.Errorf("scan listing: %w", err)
	}
	if best == "" {
		return "", errors.New("no release version found in listing")
	}
	if !hasSums[best] {
		return "", fmt.Errorf("%s listing has no SHA256SUMS yet", best)
	}
	return best, nil
}

// parseRequiredSHA256SUMS 解析 SHA256SUMS 并校验全部 5 个正式发布平台齐全、无冲突。
func parseRequiredSHA256SUMS(body string) (map[string]string, error) {
	out := make(map[string]string, len(requiredClientUpdateAssets))
	sc := bufio.NewScanner(strings.NewReader(body))
	sc.Buffer(make([]byte, 8<<10), clientUpdateMaxBodyBytes)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		sum := strings.ToLower(strings.TrimSpace(fields[0]))
		name := strings.TrimPrefix(strings.TrimPrefix(fields[1], "*"), "./")
		name = filepath.Base(name)
		plat, wanted := requiredClientUpdateAssets[name]
		if !wanted {
			continue
		}
		if !isHexSHA256(sum) {
			return nil, fmt.Errorf("invalid sha256 for %s", name)
		}
		if prev, dup := out[plat]; dup && prev != sum {
			return nil, fmt.Errorf("conflicting sha256 entries for %s", plat)
		}
		out[plat] = sum
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("scan SHA256SUMS: %w", err)
	}
	if len(out) != len(requiredClientUpdateAssets) {
		var missing []string
		for _, plat := range requiredClientUpdateAssets {
			if _, ok := out[plat]; !ok {
				missing = append(missing, plat)
			}
		}
		sort.Strings(missing)
		return nil, fmt.Errorf("SHA256SUMS missing platforms: %s", strings.Join(missing, ", "))
	}
	return out, nil
}

func filterRequiredSHA256(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]string, len(requiredClientUpdateAssets))
	for _, plat := range requiredClientUpdateAssets {
		if sum := strings.ToLower(strings.TrimSpace(src[plat])); isHexSHA256(sum) {
			dst[plat] = sum
		}
	}
	if len(dst) == 0 {
		return nil
	}
	return dst
}

func hasAllRequiredSHA256(sums map[string]string) bool {
	if len(sums) < len(requiredClientUpdateAssets) {
		return false
	}
	for _, plat := range requiredClientUpdateAssets {
		if !isHexSHA256(sums[plat]) {
			return false
		}
	}
	return true
}

func copyStringMap(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// ---- 暴露给 extapi 的 Server 方法 ----

// ClientUpdateStatus 返回当前客户端版本下发策略、生效公告与同步状态。
func (s *Server) ClientUpdateStatus() relayext.ClientUpdateStatus {
	return s.clientUpdate.status()
}

// CanManageClientUpdate 报告本 relay 是否具备持久化修改客户端下发配置的能力（需配置 --state-dir）。
func (s *Server) CanManageClientUpdate() bool {
	ok, _ := s.clientUpdate.canManage()
	return ok
}

// SetClientUpdate 更新客户端版本下发策略并立即生效。
func (s *Server) SetClientUpdate(ctx context.Context, req relayext.ClientUpdateRequest) (relayext.ClientUpdateStatus, error) {
	return s.clientUpdate.setConfig(ctx, req)
}

// SyncClientUpdate 立即从上游拉取一次版本与校验和并更新生效公告。
func (s *Server) SyncClientUpdate(ctx context.Context, actor string) (relayext.ClientUpdateStatus, error) {
	return s.clientUpdate.syncNow(ctx, actor, true)
}
