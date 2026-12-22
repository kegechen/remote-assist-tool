package relay

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/remote-assist/tool/pkg/relayext"
)

func fullSHA256SUMS(prefix byte) string {
	hex := func(b byte) string { return strings.Repeat(fmt.Sprintf("%x", b), 64)[:64] }
	return strings.Join([]string{
		hex(prefix+0) + "  remote-assist-cli-windows-amd64.exe",
		hex(prefix+1) + "  remote-assist-cli-windows-arm64.exe",
		hex(prefix+2) + "  remote-assist-cli-linux-amd64",
		hex(prefix+3) + "  remote-assist-cli-linux-arm64",
		hex(prefix+4) + "  remote-assist-cli-darwin-amd64",
		hex(prefix+5) + "  remote-assist-cli-darwin-arm64",
		hex(prefix+6) + "  remote-assist-webui-windows-amd64.exe",
	}, "\n") + "\n"
}

func TestClientUpdateFallbackAndPersistence(t *testing.T) {
	// 第 1 个源（listing 源）返回 503 模拟镜像故障；
	// 第 2 个源（GitHub 风格重定向源）返回 v1.8.1 与完整 6 平台 SHA256SUMS。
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
	if !st.Managed || st.Effective.LatestVersion != "v1.8.1" || !st.Effective.AutoUpdate || len(st.Effective.Platforms) != 6 {
		t.Fatalf("unexpected effective status: %+v", st)
	}
	if st.Sync.LastSource != goodGH.URL {
		t.Fatalf("expected fallback source %s, got %s", goodGH.URL, st.Sync.LastSource)
	}
	if got := srv.updateInfo(); got.LatestVersion != "v1.8.1" || !got.AutoUpdate || len(got.SHA256ByPlatform) != 6 {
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
			// 故意少 1 个平台（只给 5 个），必须拒绝生效。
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
