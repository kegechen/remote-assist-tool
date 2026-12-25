package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/remote-assist/tool/pkg/relayext"
)

func fullSHA256SUMS(prefix byte) string {
	hex := func(b byte) string { return strings.Repeat(fmt.Sprintf("%x", b), 64)[:64] }
	return strings.Join([]string{
		hex(prefix+0) + "  remote-assist-cli-windows-amd64.exe",
		hex(prefix+1) + "  remote-assist-cli-linux-amd64",
		hex(prefix+2) + "  remote-assist-cli-linux-arm64",
		hex(prefix+3) + "  remote-assist-cli-darwin-amd64",
		hex(prefix+4) + "  remote-assist-cli-darwin-arm64",
		hex(prefix+5) + "  remote-assist-webui-windows-amd64.exe",
	}, "\n") + "\n"
}

func TestClientUpdateFallbackAndPersistence(t *testing.T) {
	// 第 1 个源（listing 源）返回 503 模拟镜像故障；
	// 第 2 个源（GitHub 风格重定向源）返回 v1.8.1 与完整 5 平台 SHA256SUMS（不含已移除的 windows/arm64）。
	badListing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "mirror unavailable", http.StatusServiceUnavailable)
	}))
	defer badListing.Close()

	goodGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/https://github.com/kegechen/remote-assist-tool/releases/latest":
			http.Redirect(w, r, "/https://github.com/kegechen/remote-assist-tool/releases/tag/v1.8.1", http.StatusFound)
		case "/https://github.com/kegechen/remote-assist-tool/releases/download/v1.8.1/SHA256SUMS":
			_, _ = w.Write([]byte(fullSHA256SUMS(1)))
		case "/https://github.com/kegechen/remote-assist-tool/releases/download/v1.8.0/SHA256SUMS":
			_, _ = w.Write([]byte(fullSHA256SUMS(8)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer goodGH.Close()

	stateDir := t.TempDir()
	srv, err := NewServer(&Config{
		ListenAddr:             "127.0.0.1:0",
		CodeTTL:                time.Minute,
		StateDir:               stateDir,
		clientUpdateAllowHTTP:  true,
		clientUpdateHTTPClient: goodGH.Client(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	// 1. 保存为 auto + auto_update=true，源链先失败后自动回退到第 2 个源并生效。
	st, err := srv.SetClientUpdate(context.Background(), relayext.ClientUpdateRequest{
		ClientUpdateConfig: relayext.ClientUpdateConfig{
			Enabled:     true,
			AutoUpdate:  true,
			Mode:        relayext.ClientUpdateModeAuto,
			DownloadURL: "https://gh.ifly.qzz.io/remote-assist-tool/download/{version}/remote-assist-cli-{os}-{arch}{ext}",
			Sources:     []string{badListing.URL + "/remote-assist-tool/download", goodGH.URL},
			IntervalSec: 300,
		},
		Actor: "admin",
	})
	if err != nil {
		t.Fatalf("SetClientUpdate auto: %v", err)
	}
	if !st.Managed || st.Effective.LatestVersion != "v1.8.1" || !st.Effective.AutoUpdate || len(st.Effective.Platforms) != 5 {
		t.Fatalf("unexpected effective status: %+v", st)
	}
	if st.Sync.LastSource != goodGH.URL {
		t.Fatalf("expected fallback source %s, got %s", goodGH.URL, st.Sync.LastSource)
	}
	if got := srv.updateInfo(); got.LatestVersion != "v1.8.1" || !got.AutoUpdate || len(got.SHA256ByPlatform) != 5 {
		t.Fatalf("server updateInfo not updated: %+v", got)
	}

	// 2. 切换为 pinned v1.8.0（允许运维显式回退版本），并关掉 auto_update（仅提示）。
	st, err = srv.SetClientUpdate(context.Background(), relayext.ClientUpdateRequest{
		ClientUpdateConfig: relayext.ClientUpdateConfig{
			Enabled:       true,
			AutoUpdate:    false,
			Mode:          relayext.ClientUpdateModePinned,
			PinnedVersion: "1.8.0",
			DownloadURL:   "https://gh.ifly.qzz.io/remote-assist-tool/download/{version}/remote-assist-cli-{os}-{arch}{ext}",
			Sources:       []string{goodGH.URL},
			IntervalSec:   300,
		},
		Actor: "admin",
	})
	if err != nil {
		t.Fatalf("SetClientUpdate pinned: %v", err)
	}
	if st.Effective.LatestVersion != "v1.8.0" || st.Effective.AutoUpdate {
		t.Fatalf("expected pinned v1.8.0 hint-only, got %+v", st.Effective)
	}

	// 3. 模拟 relay 重启：用同一 stateDir 新建 Server，应自动恢复持久化策略与公告。
	srv2, err := NewServer(&Config{
		ListenAddr:             "127.0.0.1:0",
		CodeTTL:                time.Minute,
		StateDir:               stateDir,
		clientUpdateAllowHTTP:  true,
		clientUpdateHTTPClient: goodGH.Client(),
	})
	if err != nil {
		t.Fatalf("NewServer restart: %v", err)
	}
	st2 := srv2.ClientUpdateStatus()
	if !st2.Managed || st2.Config.Mode != relayext.ClientUpdateModePinned || st2.Effective.LatestVersion != "v1.8.0" {
		t.Fatalf("state not restored after restart: %+v", st2)
	}

	// 3b. 从 pinned v1.8.0 切回 auto：应立即拉取最新 v1.8.1，而不是停留在 v1.8.0 等定时周期。
	stBack, err := srv2.SetClientUpdate(context.Background(), relayext.ClientUpdateRequest{
		ClientUpdateConfig: relayext.ClientUpdateConfig{
			Enabled:     true,
			AutoUpdate:  true,
			Mode:        relayext.ClientUpdateModeAuto,
			DownloadURL: "https://gh.ifly.qzz.io/remote-assist-tool/download/{version}/remote-assist-cli-{os}-{arch}{ext}",
			Sources:     []string{goodGH.URL},
			IntervalSec: 300,
		},
		Actor: "admin",
	})
	if err != nil {
		t.Fatalf("SetClientUpdate pinned->auto: %v", err)
	}
	if stBack.Effective.LatestVersion != "v1.8.1" || !stBack.Effective.AutoUpdate {
		t.Fatalf("switching pinned->auto should immediately fetch v1.8.1, got %+v", stBack.Effective)
	}

	// 3c. 拒绝带 userinfo 的上游源 URL。
	if _, err := srv2.SetClientUpdate(context.Background(), relayext.ClientUpdateRequest{
		ClientUpdateConfig: relayext.ClientUpdateConfig{
			Enabled: true,
			Mode:    relayext.ClientUpdateModeAuto,
			Sources: []string{"https://user:pass@example.com/repo"},
		},
	}); !errors.Is(err, ErrClientUpdateInvalid) {
		t.Fatalf("userinfo URL should be rejected with ErrClientUpdateInvalid, got %v", err)
	}

	// 4. 关闭下发：无需联网，立即清空对外公告。
	st3, err := srv2.SetClientUpdate(context.Background(), relayext.ClientUpdateRequest{
		ClientUpdateConfig: relayext.ClientUpdateConfig{
			Enabled: false,
			Mode:    relayext.ClientUpdateModeAuto,
		},
		Actor: "admin",
	})
	if err != nil {
		t.Fatalf("SetClientUpdate disable: %v", err)
	}
	if st3.Effective.LatestVersion != "" || st3.Effective.AutoUpdate {
		t.Fatalf("expected empty effective after disable, got %+v", st3.Effective)
	}
}

func TestClientUpdateListingSourceAndMissingPlatformRejected(t *testing.T) {
	listing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/remote-assist-tool/download/latest":
			fmt.Fprintln(w, "https://gh.ifly.qzz.io/remote-assist-tool/download/v1.9.0/remote-assist-cli-windows-amd64.exe")
			fmt.Fprintln(w, "https://gh.ifly.qzz.io/remote-assist-tool/download/v1.9.0/SHA256SUMS")
		case "/remote-assist-tool/download/v1.9.0/SHA256SUMS":
			// 故意少 1 个平台（只给 4 个），必须拒绝生效。
			lines := strings.Split(strings.TrimSpace(fullSHA256SUMS(2)), "\n")
			fmt.Fprintln(w, strings.Join(lines[1:], "\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer listing.Close()

	srv, err := NewServer(&Config{
		ListenAddr:             "127.0.0.1:0",
		CodeTTL:                time.Minute,
		StateDir:               t.TempDir(),
		clientUpdateAllowHTTP:  true,
		clientUpdateHTTPClient: listing.Client(),
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	_, err = srv.SetClientUpdate(context.Background(), relayext.ClientUpdateRequest{
		ClientUpdateConfig: relayext.ClientUpdateConfig{
			Enabled:    true,
			AutoUpdate: true,
			Mode:       relayext.ClientUpdateModeAuto,
			Sources:    []string{listing.URL + "/remote-assist-tool/download"},
		},
	})
	if !errors.Is(err, ErrClientUpdateFetchFailed) || !strings.Contains(err.Error(), "missing platforms") {
		t.Fatalf("expected ErrClientUpdateFetchFailed with missing platforms, got %v", err)
	}
	if got := srv.updateInfo(); got.LatestVersion != "" {
		t.Fatalf("failed fetch must not publish partial announcement, got %+v", got)
	}
}

func TestClientUpdateSSRFAndValidationAndNilConfig(t *testing.T) {
	// 1. ValidateClientUpdateSource 必须拒绝明文 http、回环/私网/云元数据与 localhost。
	for _, bad := range []string{
		"http://github.com/kegechen/remote-assist-tool",
		"https://127.0.0.1/repo",
		"https://0.0.0.1/repo",
		"https://100.64.0.1/repo",
		"https://100.100.100.200/latest/meta-data",
		"https://169.254.169.254/latest/meta-data",
		"https://10.0.0.1/repo",
		"https://192.168.1.1/repo",
		"https://localhost/repo",
		"https://localhost./repo",
		"https://[::1]/repo",
		"https://[64:ff9b::127.0.0.1]/repo",
	} {
		if err := ValidateClientUpdateSource(bad); err == nil {
			t.Errorf("ValidateClientUpdateSource(%q) 应被拒绝", bad)
		}
	}
	if err := ValidateClientUpdateSource("https://github.com/kegechen/remote-assist-tool"); err != nil {
		t.Fatalf("合法公网 HTTPS 源不应被拒绝: %v", err)
	}

	// 2. newClientUpdateManager(srv, nil) 不得因 cfg==nil panic。
	m := newClientUpdateManager(&Server{}, nil)
	if m == nil {
		t.Fatal("newClientUpdateManager(srv, nil) 返回 nil")
	}

	// 3. 信号量并发获取响应 ctx 取消，避免慢拉取卡死 HTTP 请求。
	m.syncSem <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := m.acquireSync(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("acquireSync 应响应 ctx 超时，实际 %v", err)
	}
	<-m.syncSem
}

func TestClientUpdateLegacyDiskStateDropsWindowsARM64(t *testing.T) {
	// 旧版 client-update.json 可能持久化了 6 个平台（含已移除的 windows/arm64）。
	// 升级后重启应过滤多余平台，同时保持 5 平台完整、AutoUpdate 持续生效。
	stateDir := t.TempDir()
	hex := func(c string) string { return strings.Repeat(c, 64) }
	legacy := clientUpdateDiskState{
		Managed: true,
		Config: relayext.ClientUpdateConfig{
			Enabled:     true,
			AutoUpdate:  true,
			Mode:        relayext.ClientUpdateModeAuto,
			DownloadURL: DefaultClientUpdateDownloadURL,
			ReleasePage: DefaultClientUpdateReleasePage,
			IntervalSec: 300,
		},
		ResolvedVersion: "v2.0.3",
		ResolvedSHA256: map[string]string{
			"windows/amd64": hex("a"),
			"windows/arm64": hex("b"),
			"linux/amd64":   hex("c"),
			"linux/arm64":   hex("d"),
			"darwin/amd64":  hex("e"),
			"darwin/arm64":  hex("f"),
		},
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatalf("marshal legacy state: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, clientUpdateFileName), raw, 0o600); err != nil {
		t.Fatalf("write legacy state: %v", err)
	}

	srv, err := NewServer(&Config{
		ListenAddr: "127.0.0.1:0",
		CodeTTL:    time.Minute,
		StateDir:   stateDir,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	got := srv.updateInfo()
	if got.LatestVersion != "v2.0.3" || !got.AutoUpdate || len(got.SHA256ByPlatform) != 5 {
		t.Fatalf("legacy 6-platform disk state should remain active with 5 platforms, got %+v", got)
	}
	if _, exists := got.SHA256ByPlatform["windows/arm64"]; exists {
		t.Fatalf("stale windows/arm64 entry should be stripped on load: %+v", got.SHA256ByPlatform)
	}
}

func TestClientUpdateInvalidDiskStateFailsClosedAndLegacySumsCompatible(t *testing.T) {
	hex := func(c string) string { return strings.Repeat(c, 64) }

	// 1. 磁盘上恰好有 5 个键但包含已移除的 windows/arm64（实缺 darwin/arm64），
	// 或某必选平台校验和非法时，加载必须安全降级为 AutoUpdate=false 且不下发部分校验和。
	cases := []struct {
		name string
		sums map[string]string
	}{
		{
			name: "missing_required_with_stale_windows_arm64",
			sums: map[string]string{
				"windows/amd64": hex("a"),
				"windows/arm64": hex("b"),
				"linux/amd64":   hex("c"),
				"linux/arm64":   hex("d"),
				"darwin/amd64":  hex("e"),
			},
		},
		{
			name: "invalid_hex_checksum",
			sums: map[string]string{
				"windows/amd64": "not-a-valid-sha256",
				"linux/amd64":   hex("c"),
				"linux/arm64":   hex("d"),
				"darwin/amd64":  hex("e"),
				"darwin/arm64":  hex("f"),
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			disk := clientUpdateDiskState{
				Managed: true,
				Config: relayext.ClientUpdateConfig{
					Enabled:     true,
					AutoUpdate:  true,
					Mode:        relayext.ClientUpdateModeAuto,
					DownloadURL: DefaultClientUpdateDownloadURL,
					ReleasePage: DefaultClientUpdateReleasePage,
					IntervalSec: 300,
				},
				ResolvedVersion: "v2.0.3",
				ResolvedSHA256:  tc.sums,
			}
			raw, err := json.Marshal(disk)
			if err != nil {
				t.Fatalf("marshal disk state: %v", err)
			}
			if err := os.WriteFile(filepath.Join(stateDir, clientUpdateFileName), raw, 0o600); err != nil {
				t.Fatalf("write disk state: %v", err)
			}
			srv, err := NewServer(&Config{
				ListenAddr: "127.0.0.1:0",
				CodeTTL:    time.Minute,
				StateDir:   stateDir,
			})
			if err != nil {
				t.Fatalf("NewServer: %v", err)
			}
			got := srv.updateInfo()
			if got.AutoUpdate || len(got.SHA256ByPlatform) != 0 {
				t.Fatalf("invalid/incomplete disk state must fail closed, got %+v", got)
			}
		})
	}

	// 2. 兼容锁定旧版 6 平台 Release（SHA256SUMS 仍含 windows/arm64）：应忽略多余平台并成功返回 5 平台。
	legacySums := fullSHA256SUMS(1) + hex("9") + "  remote-assist-cli-windows-arm64.exe\n"
	parsed, err := parseRequiredSHA256SUMS(legacySums)
	if err != nil {
		t.Fatalf("parseRequiredSHA256SUMS should ignore legacy windows/arm64 entry: %v", err)
	}
	if len(parsed) != 5 {
		t.Fatalf("expected 5 platforms, got %d: %+v", len(parsed), parsed)
	}
	if _, exists := parsed["windows/arm64"]; exists {
		t.Fatalf("parsed sums must not include windows/arm64: %+v", parsed)
	}

	// 3. 主仓移出 webui 后，SHA256SUMS 仅含 5 个常规 CLI 平台 + 1 个 legacy CLI（不含 webui / windows/arm64）：
	// 应精确解析出 5 个常规平台校验和，且忽略 legacy 行，不影响自动更新下发。
	cliOnlySums := strings.Join([]string{
		hex("1") + "  remote-assist-cli-windows-amd64.exe",
		hex("2") + "  remote-assist-cli-linux-amd64",
		hex("3") + "  remote-assist-cli-linux-arm64",
		hex("4") + "  remote-assist-cli-darwin-amd64",
		hex("5") + "  remote-assist-cli-darwin-arm64",
		hex("e") + "  remote-assist-cli-windows-amd64-legacy.exe",
	}, "\n") + "\n"
	parsedCLIOnly, err := parseRequiredSHA256SUMS(cliOnlySums)
	if err != nil {
		t.Fatalf("parseRequiredSHA256SUMS should accept cli-only 6-asset SHA256SUMS: %v", err)
	}
	if len(parsedCLIOnly) != 5 || !hasAllRequiredSHA256(parsedCLIOnly) {
		t.Fatalf("expected 5 valid platforms from cli-only SHA256SUMS, got %+v", parsedCLIOnly)
	}
}
