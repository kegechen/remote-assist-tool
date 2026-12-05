package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/update"
	"github.com/remote-assist/tool/internal/version"
)

func TestResolveUpdateInfo(t *testing.T) {
	orig := version.Version
	t.Cleanup(func() { version.Version = orig })

	resolve := func(args ...string) (string, error) {
		t.Helper()
		opts, err := parseRelayOptions(args, &bytes.Buffer{})
		if err != nil {
			t.Fatal(err)
		}
		info, err := resolveUpdateInfo(opts)
		return info.LatestVersion, err
	}

	// 默认：取 relay 自身版本 + GitHub 模板
	version.Version = "v1.1.0"
	opts, _ := parseRelayOptions(nil, &bytes.Buffer{})
	got, err := resolveUpdateInfo(opts)
	if err != nil || got.LatestVersion != "v1.1.0" || got.DownloadURL != update.DefaultDownloadURL || got.ReleasePage != update.DefaultReleasePage {
		t.Errorf("default: %+v err=%v", got, err)
	}

	// 自身不是正式 tag：静默不下发（含纯数字 commit 哈希、describe 后缀、预发布）
	for _, v := range []string{"dev", "1234567", "v1.1.0-3-gabc123", "v1.2.0-rc1"} {
		version.Version = v
		if latest, err := resolve(); latest != "" || err != nil {
			t.Errorf("relay version %q should not announce: %q err=%v", v, latest, err)
		}
	}

	// 显式指定覆盖自身版本
	version.Version = "v1.1.0"
	if latest, err := resolve("--latest-version", "1.2.0", "--download-url", "https://intranet/{version}/{os}-{arch}{ext}"); latest != "1.2.0" || err != nil {
		t.Errorf("explicit: %q err=%v", latest, err)
	}
	if latest, err := resolve("--latest-version", "1.2.0", "--download-url", "https://intranet/v1.2.0/remote-assist-cli-{os}-{arch}{ext}", "--release-page", "https://intranet/releases/v1.2.0"); latest != "v1.2.0" || err != nil {
		t.Errorf("literal-link explicit: %q err=%v", latest, err)
	}
	if opts, err := parseRelayOptions([]string{"--latest-version", "1.2.0"}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	} else if info, err := resolveUpdateInfo(opts); err != nil || info.LatestVersion != "v1.2.0" {
		t.Errorf("default GitHub fallback should use release tag: %+v err=%v", info, err)
	}

	// none 关闭
	for _, v := range []string{"none", "NONE"} {
		if latest, err := resolve("--latest-version", v); latest != "" || err != nil {
			t.Errorf("%q should disable: %q err=%v", v, latest, err)
		}
	}

	// 显式非法值报错，而不是静默关闭
	for _, args := range [][]string{
		{"--latest-version", "garbage"},
		{"--latest-version", "v1.2"},
		{"--download-url", "http://plain/{os}"},
		{"--release-page", "https://a b"},
	} {
		if _, err := resolve(args...); err == nil {
			t.Errorf("%v should be rejected", args)
		}
	}
}

// TestResolveUpdateInfoAutoUpdate 覆盖自升级相关的 --sha256 / --auto-update 校验：
// 只有在同时给出合法 sha256 时才声明允许自升级，缺校验和必须报错而不是静默关闭。
func TestResolveUpdateInfoAutoUpdate(t *testing.T) {
	sha := strings.Repeat("ab", 32)
	resolve := func(args ...string) (proto.UpdateInfo, error) {
		t.Helper()
		opts, err := parseRelayOptions(args, &bytes.Buffer{})
		if err != nil {
			t.Fatal(err)
		}
		return resolveUpdateInfo(opts)
	}

	// 默认：不自升级、无校验和。
	info, err := resolve("--latest-version", "v1.2.0")
	if err != nil {
		t.Fatal(err)
	}
	if info.AutoUpdate || info.SHA256 != "" {
		t.Errorf("default must not allow auto-update: %+v", info)
	}

	// 显式开启 + 校验和。
	info, err = resolve("--latest-version", "v1.2.0", "--sha256", strings.ToUpper(sha), "--auto-update")
	if err != nil {
		t.Fatal(err)
	}
	if !info.AutoUpdate || info.SHA256 != sha {
		t.Errorf("auto-update should be announced: %+v", info)
	}

	// 只给校验和、不开 auto-update：校验和仍下发（供运维灰度），但不声明允许自升级。
	info, err = resolve("--latest-version", "v1.2.0", "--sha256", sha)
	if err != nil || info.SHA256 != sha || info.AutoUpdate {
		t.Errorf("sha without auto-update: %+v err=%v", info, err)
	}

	// 开了 auto-update 却没校验和 / 校验和非法：报错。
	for _, args := range [][]string{
		{"--latest-version", "v1.2.0", "--auto-update"},
		{"--latest-version", "v1.2.0", "--auto-update", "--sha256", "abc"},
		{"--latest-version", "v1.2.0", "--sha256", strings.Repeat("g", 64)},
	} {
		if _, err := resolve(args...); err == nil {
			t.Errorf("%v should be rejected", args)
		}
	}

	// 打开了自升级却不会下发任何版本（none）：relay 必须照常启动（否则所有客户端都
	// 连不上），只告警说明字段为什么不生效。
	for _, args := range [][]string{
		{"--latest-version", "none", "--sha256", sha},
		{"--latest-version", "none", "--auto-update", "--sha256", sha},
	} {
		opts, err := parseRelayOptions(args, &bytes.Buffer{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := resolveUpdateInfo(opts); err != nil {
			t.Errorf("%v 不应拒启 relay: %v", args, err)
		}
		warns := updateAnnouncementWarnings(opts)
		if len(warns) != 1 || !strings.Contains(warns[0], "--latest-version none") {
			t.Errorf("%v 应有一条说明 none 下不下发的告警，实际 %q", args, warns)
		}
		if !strings.Contains(strings.Join(warns, " "), "不会随启动参数下发") {
			t.Errorf("%v 的告警要说清楚不会生效: %q", args, warns)
		}
	}

	// 正常组合（版本号是正式 tag）：没有告警。
	opts, err := parseRelayOptions([]string{"--latest-version", "v1.2.0", "--sha256", sha, "--auto-update"}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if warns := updateAnnouncementWarnings(opts); len(warns) != 0 {
		t.Errorf("正常配置不应告警: %q", warns)
	}

	// 配了 --update-info-file：热点文件可整份改写公告，告警要说明以文件为准，
	// 否则运维会把「启动参数不公告」误当成自升级一定没开。
	opts, err = parseRelayOptions([]string{
		"--latest-version", "none", "--sha256", sha, "--auto-update",
		"--update-info-file", "/var/lib/relay/update-info.json",
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	warns := updateAnnouncementWarnings(opts)
	if len(warns) != 1 || !strings.Contains(warns[0], "以文件为准") {
		t.Errorf("配了热更新文件时告警应说明以文件为准: %q", warns)
	}

	// 非正式 tag 的 relay、没显式给 --latest-version：同样不下发，只需告警不拒启
	// （出厂开发版装上 --sha256 时最容易踩到这一条）。
	orig := version.Version
	t.Cleanup(func() { version.Version = orig })
	version.Version = "dev"
	opts, err = parseRelayOptions([]string{"--sha256", sha, "--auto-update"}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resolveUpdateInfo(opts); err != nil {
		t.Errorf("开发版 relay 配 --sha256/--auto-update 不应拒启: %v", err)
	}
	devWarns := updateAnnouncementWarnings(opts)
	if len(devWarns) != 1 || !strings.Contains(devWarns[0], "不是正式发布 tag") {
		t.Errorf("开发版应告警说明构建版本不是正式 tag: %q", devWarns)
	}

	// 写错的校验和与「这轮不公告」无关：先判格式，不因为 --latest-version none
	// 提前返回就把非法值留在配置里。
	for _, args := range [][]string{
		{"--latest-version", "none", "--sha256", "abc"},
		{"--sha256", strings.Repeat("g", 64)},
	} {
		opts, err := parseRelayOptions(args, &bytes.Buffer{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := resolveUpdateInfo(opts); err == nil {
			t.Errorf("%v 的非法 sha256 应始终报错", args)
		}
	}
}
