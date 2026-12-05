package main

import (
	"strings"
	"testing"
)

// 服务配置里的 sha256 / auto_update 要真的变成 relay 参数，并对非法组合报错——
// 配置能解析但没传下去，客户端就永远看不到自升级公告。
func TestWindowsServiceConfigSelfUpdateArgs(t *testing.T) {
	base := windowsServiceConfig{
		ListenAddr: ":8443", CodeTTL: "30m", CodeLength: 12,
		CertsDir: `C:\relay\certs`, AuditLog: `C:\relay\audit.log`, Plain: true,
		LatestVersion: "v1.5.0",
	}

	// 默认：不带自升级参数。
	if a := strings.Join(base.relayArgs(), " "); strings.Contains(a, "--sha256") || strings.Contains(a, "--auto-update") {
		t.Fatalf("默认配置不应带自升级参数: %s", a)
	}

	sha := strings.Repeat("ab", 32)
	cfg := base
	cfg.SHA256, cfg.AutoUpdate = strings.ToUpper(sha), true
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	a := strings.Join(cfg.relayArgs(), " ")
	if !strings.Contains(a, "--sha256 "+sha) || !strings.Contains(a, "--auto-update") {
		t.Fatalf("自升级参数未传给 relay（校验和应统一小写）: %s", a)
	}

	// 只有校验和、没开 auto：仍下发校验和（客户端只提示、不下载）。
	cfg = base
	cfg.SHA256 = sha
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	a = strings.Join(cfg.relayArgs(), " ")
	if !strings.Contains(a, "--sha256 "+sha) || strings.Contains(a, "--auto-update") {
		t.Fatalf("只给校验和时不应声明 auto-update: %s", a)
	}

	// 非法校验和 / auto 缺校验和：都必须拒绝。
	cfg = base
	cfg.SHA256 = "nothex"
	if cfg.validate() == nil {
		t.Fatal("非法 sha256 应校验失败")
	}
	cfg = base
	cfg.AutoUpdate = true
	if cfg.validate() == nil {
		t.Fatal("auto_update 缺 sha256 应校验失败")
	}

	// 不会下发任何版本（none / 空）时，自升级字段只告警、不拒启：validate 失败会让
	// 服务根本起不来，而这里的错误最坏只是自升级不生效。
	for _, latest := range []string{"", "none"} {
		cfg = base
		cfg.LatestVersion, cfg.SHA256 = latest, sha
		if err := cfg.validate(); err != nil {
			t.Fatalf("latest_version=%q 时 sha256 不应让服务起不来: %v", latest, err)
		}
		cfg = base
		cfg.LatestVersion, cfg.AutoUpdate = latest, true
		cfg.SHA256 = sha
		if err := cfg.validate(); err != nil {
			t.Fatalf("latest_version=%q 时 auto_update 不应让服务起不来: %v", latest, err)
		}
		// 参数仍照常传给 relay，由 relay 在启动日志里打印告警。
		args := strings.Join(cfg.relayArgs(), " ")
		if !strings.Contains(args, "--auto-update") || !strings.Contains(args, "--sha256") {
			t.Fatalf("latest_version=%q 时自升级参数仍应透传: %s", latest, args)
		}
	}
}
