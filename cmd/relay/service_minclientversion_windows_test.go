//go:build windows

package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// min_client_version 三态：没写（nil）= 不传旗标、不限制；写发布版号 = 启用；写空串或
// "none"（不分大小写）= 显式关闭（也不传旗标）。不设内置默认版本。
func TestWindowsServiceConfigMinClientVersionTriState(t *testing.T) {
	base := func() windowsServiceConfig {
		return windowsServiceConfig{
			ListenAddr:    ":8443",
			CodeTTL:       "30m",
			CodeLength:    10,
			AuditLog:      `C:\ProgramData\RemoteAssistRelay\logs\audit.jsonl`,
			CertsDir:      `C:\ProgramData\RemoteAssistRelay\certs`,
			TrustSourceIP: true,
		}
	}

	// 没写：不传 --min-client-version，校验通过。
	cfg := base()
	if err := cfg.validate(); err != nil {
		t.Fatalf("未写 min_client_version 应合法: %v", err)
	}
	if a := strings.Join(cfg.relayArgs(), " "); strings.Contains(a, "min-client-version") {
		t.Fatalf("未写 min_client_version 不应传旗标: %s", a)
	}

	// 写了发布版号：传旗标，校验通过。
	enabled := "v1.2.3"
	cfg = base()
	cfg.MinClientVersion = &enabled
	if err := cfg.validate(); err != nil {
		t.Fatalf("合法的 min_client_version 被拒: %v", err)
	}
	if a := strings.Join(cfg.relayArgs(), " "); !strings.Contains(a, "--min-client-version v1.2.3") {
		t.Fatalf("relayArgs 未传 --min-client-version: %s", a)
	}

	// 空串与 none/off（不分大小写）：显式关闭，不传旗标。
	for _, off := range []string{"", "none", "NONE", "off", " Off "} {
		cfg = base()
		v := off
		cfg.MinClientVersion = &v
		if err := cfg.validate(); err != nil {
			t.Fatalf("显式关闭值 %q 应合法: %v", off, err)
		}
		if a := strings.Join(cfg.relayArgs(), " "); strings.Contains(a, "min-client-version") {
			t.Fatalf("显式关闭值 %q 不应传旗标: %s", off, a)
		}
	}

	// 非法值：校验失败。
	for _, bad := range []string{"1.2", "dev", "v1.2.3.4", "abc"} {
		cfg = base()
		v := bad
		cfg.MinClientVersion = &v
		if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "min_client_version") {
			t.Fatalf("非法值 %q 应被拒，得 %v", bad, err)
		}
	}
}

// outdated_relay_limit / outdated_cooldown：写了就校验（与 ext_* 一致），limit 必须为正，
// cooldown 可为 0（不冷却）但不能为负；只在启用 min_client_version 时才传给 relay。
func TestWindowsServiceConfigOutdatedDurations(t *testing.T) {
	base := func() windowsServiceConfig {
		return windowsServiceConfig{
			ListenAddr:    ":8443",
			CodeTTL:       "30m",
			CodeLength:    10,
			AuditLog:      `C:\ProgramData\RemoteAssistRelay\logs\audit.jsonl`,
			CertsDir:      `C:\ProgramData\RemoteAssistRelay\certs`,
			TrustSourceIP: true,
		}
	}
	enabled := "v1.2.3"

	// 启用时写了合法值：两个旗标都传。
	cfg := base()
	cfg.MinClientVersion = &enabled
	cfg.OutdatedRelayLimit = "45m"
	cfg.OutdatedCooldown = "10m"
	if err := cfg.validate(); err != nil {
		t.Fatalf("合法的时长配置被拒: %v", err)
	}
	a := strings.Join(cfg.relayArgs(), " ")
	if !strings.Contains(a, "--outdated-relay-limit 45m") || !strings.Contains(a, "--outdated-cooldown 10m") {
		t.Fatalf("relayArgs 未传时长旗标: %s", a)
	}

	// 启用但没写时长：不传，relay 用自身默认（30m/5m）。
	cfg = base()
	cfg.MinClientVersion = &enabled
	if a := strings.Join(cfg.relayArgs(), " "); strings.Contains(a, "outdated-relay-limit") || strings.Contains(a, "outdated-cooldown") {
		t.Fatalf("没写时长不应传旗标: %s", a)
	}

	// cooldown 显式 "0"：原样传给 relay（关闭冷却）。
	cfg = base()
	cfg.MinClientVersion = &enabled
	cfg.OutdatedCooldown = "0"
	if a := strings.Join(cfg.relayArgs(), " "); !strings.Contains(a, "--outdated-cooldown 0") {
		t.Fatalf("显式 0 应原样传给 relay: %s", a)
	}

	// 启用时非法值：校验失败。
	cfg = base()
	cfg.MinClientVersion = &enabled
	cfg.OutdatedRelayLimit = "0"
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "outdated_relay_limit") {
		t.Fatalf("limit=0 应被拒，得 %v", err)
	}
	cfg = base()
	cfg.MinClientVersion = &enabled
	cfg.OutdatedCooldown = "-5m"
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "outdated_cooldown") {
		t.Fatalf("cooldown 为负应被拒，得 %v", err)
	}
	cfg = base()
	cfg.MinClientVersion = &enabled
	cfg.OutdatedRelayLimit = "abc"
	if err := cfg.validate(); err == nil {
		t.Fatal("非法时长字符串应被拒")
	}

	// 没启用（没写或显式关闭）时写了非法时长：照样校验失败（写了就校验，与 ext_* 一致，
	// 避免非法值在安装时静默通过、将来启用时才暴露），但 relayArgs 不传旗标。
	cfg = base()
	cfg.OutdatedRelayLimit = "0"
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "outdated_relay_limit") {
		t.Fatalf("未启用时写了非法 limit 也应被拒，得 %v", err)
	}
	off := "none"
	cfg = base()
	cfg.MinClientVersion = &off
	cfg.OutdatedCooldown = "-5m"
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "outdated_cooldown") {
		t.Fatalf("显式关闭时写了非法 cooldown 也应被拒，得 %v", err)
	}
	// 未启用但写了合法时长：校验通过，且不传旗标（配置原样保留，启用后才生效）。
	cfg = base()
	cfg.OutdatedRelayLimit = "45m"
	cfg.OutdatedCooldown = "0"
	if err := cfg.validate(); err != nil {
		t.Fatalf("未启用时写了合法时长应通过: %v", err)
	}
	if a := strings.Join(cfg.relayArgs(), " "); strings.Contains(a, "outdated-") {
		t.Fatalf("未启用时不应传时长旗标: %s", a)
	}
	// 启用 + 只写 cooldown：只传 cooldown，limit 回落 relay 默认 30m。
	cfg = base()
	cfg.MinClientVersion = &enabled
	cfg.OutdatedCooldown = "0"
	if a := strings.Join(cfg.relayArgs(), " "); strings.Contains(a, "outdated-relay-limit") || !strings.Contains(a, "--outdated-cooldown 0") {
		t.Fatalf("只写 cooldown 时不应传 limit: %s", a)
	}
	// 启用 + 版本非法 + limit 合法：报版本错。
	cfg = base()
	bad := "dev"
	cfg.MinClientVersion = &bad
	cfg.OutdatedRelayLimit = "45m"
	if err := cfg.validate(); err == nil || !strings.Contains(err.Error(), "min_client_version") {
		t.Fatalf("版本非法应报版本错，得 %v", err)
	}
}

// 往返：生成的命令行经 relay 自己的 parseRelayOptions 解析后，语义与配置一致。
func TestWindowsServiceConfigOutdatedPolicyRoundTrip(t *testing.T) {
	cfg := windowsServiceConfig{
		ListenAddr:         "127.0.0.1:9443",
		CodeTTL:            "1h",
		CodeLength:         12,
		AuditLog:           `C:\ProgramData\RemoteAssistRelay\logs\audit.jsonl`,
		CertsDir:           `C:\ProgramData\RemoteAssistRelay\certs`,
		TrustSourceIP:      true,
		MinClientVersion:   strPtr("v1.2.3"),
		OutdatedRelayLimit: "45m",
		OutdatedCooldown:   "10m",
	}
	opts, err := parseRelayOptions(cfg.relayArgs(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if opts.minClientVersion != "v1.2.3" || opts.outdatedRelayLimit != 45*time.Minute || opts.outdatedCooldown != 10*time.Minute || !opts.outdatedCooldownSet {
		t.Fatalf("往返不一致: min=%q limit=%v cooldown=%v set=%v",
			opts.minClientVersion, opts.outdatedRelayLimit, opts.outdatedCooldown, opts.outdatedCooldownSet)
	}

	// 没写：解析后 min 为空（= 不限制）。
	cfg.MinClientVersion = nil
	cfg.OutdatedRelayLimit = ""
	cfg.OutdatedCooldown = ""
	opts, err = parseRelayOptions(cfg.relayArgs(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if opts.minClientVersion != "" || opts.outdatedCooldownSet {
		t.Fatalf("未写时不应启用: min=%q set=%v", opts.minClientVersion, opts.outdatedCooldownSet)
	}
}

func strPtr(s string) *string { return &s }

// 需求明确禁止内置默认版本：默认值函数一个都不预填（否则只换二进制的普通升级就会自动启用
// 低版本治理）。这条用例守护该约束，防止日后有人往默认值里加版本号。
func TestWindowsServiceConfigDefaultsHaveNoOutdatedPolicy(t *testing.T) {
	paths := windowsServicePaths{
		dataDir:    `C:\ProgramData\RemoteAssistRelay`,
		configFile: `C:\ProgramData\RemoteAssistRelay\config.json`,
		certsDir:   `C:\ProgramData\RemoteAssistRelay\certs`,
		auditFile:  `C:\ProgramData\RemoteAssistRelay\logs\audit.jsonl`,
	}
	cfg := defaultWindowsServiceConfig(paths)
	if cfg.MinClientVersion != nil || cfg.OutdatedRelayLimit != "" || cfg.OutdatedCooldown != "" {
		t.Fatalf("默认配置不得预填低版本策略字段: %+v", cfg)
	}
	if a := strings.Join(cfg.relayArgs(), " "); strings.Contains(a, "min-client-version") {
		t.Fatalf("默认参数不得带 --min-client-version: %s", a)
	}
}

// JSON 加载往返：三个字段写进 JSON 能被 loadWindowsServiceConfig 读回（tag 拼错会在这里暴露），
// 加载后校验通过、relayArgs 语义正确。
func TestWindowsServiceConfigOutdatedPolicyJSONLoad(t *testing.T) {
	root := t.TempDir()
	audit := strings.ReplaceAll(filepath.Join(root, "audit.jsonl"), `\`, `\\`)
	certs := strings.ReplaceAll(filepath.Join(root, "certs"), `\`, `\\`)
	path := filepath.Join(root, "config.json")
	body := `{"listen":":8443","ttl":"30m","length":10,"audit":"` + audit +
		`","certs_dir":"` + certs + `","trust_source_ip":true,` +
		`"min_client_version":"v1.2.3","outdated_relay_limit":"45m","outdated_cooldown":"0"}`
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadWindowsServiceConfig(path, windowsServiceConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MinClientVersion == nil || *cfg.MinClientVersion != "v1.2.3" ||
		cfg.OutdatedRelayLimit != "45m" || cfg.OutdatedCooldown != "0" {
		t.Fatalf("JSON 加载结果不对: %+v", cfg)
	}
	opts, err := parseRelayOptions(cfg.relayArgs(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if opts.minClientVersion != "v1.2.3" || opts.outdatedRelayLimit != 45*time.Minute ||
		opts.outdatedCooldown != 0 || !opts.outdatedCooldownSet {
		t.Fatalf("加载后命令行语义不对: min=%q limit=%v cooldown=%v set=%v",
			opts.minClientVersion, opts.outdatedRelayLimit, opts.outdatedCooldown, opts.outdatedCooldownSet)
	}
}

// 配置重写：没写三个新字段的配置，service install 重写（writeWindowsServiceConfig）后仍不出现
// 它们（旧版 relay 严格解析仍能读）；写了 min_client_version 的重写后原样保留，时长没写的
// 不会被补出默认值（默认值由 relay 运行时补，不写进配置）。
func TestWindowsServiceConfigOutdatedPolicyRewrite(t *testing.T) {
	root := t.TempDir()
	cfg := windowsServiceConfig{
		ListenAddr:    ":8443",
		CodeTTL:       "30m",
		CodeLength:    10,
		AuditLog:      filepath.Join(root, "audit.jsonl"),
		CertsDir:      filepath.Join(root, "certs"),
		TrustSourceIP: true,
	}
	// 模拟旧配置：从 JSON 读入，没有新字段。
	oldPath := filepath.Join(root, "old.json")
	if err := os.WriteFile(oldPath, []byte(`{"listen":":8443","ttl":"30m","length":10,"audit":"`+
		strings.ReplaceAll(filepath.Join(root, "audit.jsonl"), `\`, `\\`)+`","certs_dir":"`+
		strings.ReplaceAll(filepath.Join(root, "certs"), `\`, `\\`)+`","trust_source_ip":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadWindowsServiceConfig(oldPath, windowsServiceConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if loaded.MinClientVersion != nil || loaded.OutdatedRelayLimit != "" || loaded.OutdatedCooldown != "" {
		t.Fatalf("旧配置不应带新字段: %+v", loaded)
	}
	rewritten := filepath.Join(root, "rewritten.json")
	if err := writeWindowsServiceConfig(rewritten, loaded, true); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(rewritten)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"min_client_version", "outdated_relay_limit", "outdated_cooldown"} {
		if strings.Contains(string(data), field) {
			t.Fatalf("重写后的配置不应出现 %s: %s", field, data)
		}
	}

	// 写了 min_client_version 的配置：重写后原样保留，时长字段不凭空补出。
	cfg.MinClientVersion = strPtr("v1.2.3")
	enabledPath := filepath.Join(root, "enabled.json")
	if err := writeWindowsServiceConfig(enabledPath, cfg, true); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(enabledPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"min_client_version": "v1.2.3"`) {
		t.Fatalf("重写后应保留 min_client_version: %s", data)
	}
	if strings.Contains(string(data), "outdated_relay_limit") || strings.Contains(string(data), "outdated_cooldown") {
		t.Fatalf("没写时长不应被补出: %s", data)
	}

	// 显式关闭值（none / 空串）：字段本身会保留在重写后的配置里（omitempty 只省略 nil），
	// 回滚到旧版 relay 前必须删掉——文档已写明。
	cfg.MinClientVersion = strPtr("none")
	if err := writeWindowsServiceConfig(enabledPath, cfg, true); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(enabledPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"min_client_version": "none"`) {
		t.Fatalf("显式关闭值应保留在配置里（回滚前需手工删除）: %s", data)
	}
	// 重写后的 none 配置：加载仍通过（显式关闭），relayArgs 不传旗标。
	loaded, err = loadWindowsServiceConfig(enabledPath, windowsServiceConfig{})
	if err != nil {
		t.Fatalf("含 none 的配置应能加载: %v", err)
	}
	if a := strings.Join(loaded.relayArgs(), " "); strings.Contains(a, "min-client-version") {
		t.Fatalf("none 不应传旗标: %s", a)
	}
}
