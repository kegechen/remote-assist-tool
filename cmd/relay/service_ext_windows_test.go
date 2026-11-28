//go:build windows

package main

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// extServicePaths 在临时目录下构造服务路径（不碰真实的 ProgramFiles / ProgramData）。
func extServicePaths(t *testing.T) (windowsServicePaths, string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("ProgramFiles", filepath.Join(root, "Program Files"))
	t.Setenv("ProgramData", filepath.Join(root, "ProgramData"))
	paths, err := defaultWindowsServicePaths()
	if err != nil {
		t.Fatal(err)
	}
	return paths, root
}

func readConfigText(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func writeSource(t *testing.T, root, name, content string) string {
	t.Helper()
	p := filepath.Join(root, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// 默认配置不开扩展接口：默认值函数不预填 ext_* 字段，写出的 config.json 与转出的命令行里
// 都没有扩展接口的任何内容。
func TestWindowsServiceConfigExtDefaultsOmitted(t *testing.T) {
	paths, _ := extServicePaths(t)
	cfg := defaultWindowsServiceConfig(paths)
	if cfg.ExtListen != "" || cfg.ExtKeyFile != "" || cfg.ExtBufferMB != nil || cfg.ExtSpillMB != nil {
		t.Fatalf("默认值函数不应预填 ext_* 字段：%+v", cfg)
	}
	if err := ensureWindowsServiceConfig(paths, ""); err != nil {
		t.Fatal(err)
	}
	if text := readConfigText(t, paths.configFile); strings.Contains(text, "ext_") {
		t.Fatalf("默认 config.json 不应出现 ext_* 字段：\n%s", text)
	}
	if a := strings.Join(cfg.relayArgs(), " "); strings.Contains(a, "--ext-") {
		t.Fatalf("默认命令行不应带 --ext-*：%s", a)
	}
}

// 重写配置（service install --config）后：写了 0 的 ext_spill_mb 仍是 0、没写的 ext_buffer_mb
// 仍然没有；再重写一次结果不变。
func TestWindowsServiceConfigExtRewriteKeepsExplicitAndAbsent(t *testing.T) {
	paths, root := extServicePaths(t)
	src := writeSource(t, root, "src.json", `{"listen":":8443","ttl":"30m","length":12,"trust_source_ip":true,"ext_listen":"127.0.0.1:18444","ext_spill_mb":0}`)
	for round, source := range []string{src, paths.configFile} {
		if err := ensureWindowsServiceConfig(paths, source); err != nil {
			t.Fatalf("第 %d 次重写：%v", round+1, err)
		}
		text := readConfigText(t, paths.configFile)
		if !strings.Contains(text, `"ext_spill_mb": 0`) || strings.Contains(text, "ext_buffer_mb") || strings.Contains(text, "ext_key_file") {
			t.Fatalf("第 %d 次重写后 config.json：\n%s", round+1, text)
		}
		cfg, err := loadWindowsServiceConfig(paths.configFile, defaultWindowsServiceConfig(paths))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.ExtListen != "127.0.0.1:18444" || cfg.ExtSpillMB == nil || *cfg.ExtSpillMB != 0 || cfg.ExtBufferMB != nil {
			t.Fatalf("第 %d 次重写后：listen=%q spill=%v buffer=%v", round+1, cfg.ExtListen, cfg.ExtSpillMB, cfg.ExtBufferMB)
		}
	}
}

// 没开扩展接口的旧配置重写后不出现任何 ext_* 字段（保证回滚到旧版 relay 时仍能被严格解析）。
func TestWindowsServiceConfigWithoutExtRewritesWithoutExtFields(t *testing.T) {
	paths, root := extServicePaths(t)
	src := writeSource(t, root, "legacy.json", `{"listen":":8443","ttl":"30m","length":12,"trust_source_ip":true}`)
	for round, source := range []string{src, paths.configFile} {
		if err := ensureWindowsServiceConfig(paths, source); err != nil {
			t.Fatal(err)
		}
		if text := readConfigText(t, paths.configFile); strings.Contains(text, "ext_") {
			t.Fatalf("第 %d 次重写后不应出现 ext_* 字段：\n%s", round+1, text)
		}
	}
}

func intPtr(v int) *int { return &v }

// 配置了 ext_listen 时才转出 --ext-*；没写的上限在生成命令行时补默认值，写了的原样传（含 0），
// relay 能解析转出来的参数。
func TestWindowsServiceConfigExtRelayArgs(t *testing.T) {
	t.Setenv("REMOTE_RELAY_LIMITS_FILE", "")
	paths, _ := extServicePaths(t)

	cfg := defaultWindowsServiceConfig(paths)
	cfg.ExtKeyFile, cfg.ExtBufferMB, cfg.ExtSpillMB = `C:\keys\ext-api.key`, intPtr(16), intPtr(0)
	if a := strings.Join(cfg.relayArgs(), " "); strings.Contains(a, "--ext-") {
		t.Fatalf("没有 ext_listen 时不应带 --ext-*：%s", a)
	}

	cfg = defaultWindowsServiceConfig(paths)
	cfg.ExtListen = "127.0.0.1:18444"
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	args := cfg.relayArgs()
	for _, want := range [][]string{{"--ext-listen", "127.0.0.1:18444"}, {"--ext-buffer-mb", "8"}, {"--ext-spill-mb", "256"}} {
		i := slices.Index(args, want[0])
		if i < 0 || i+1 >= len(args) || args[i+1] != want[1] {
			t.Fatalf("命令行缺少 %s %s：%q", want[0], want[1], args)
		}
	}
	if slices.Contains(args, "--ext-key-file") {
		t.Fatalf("没写 ext_key_file 时不应传 --ext-key-file（relay 取 <state-dir>/ext-api.key）：%q", args)
	}
	opts, err := parseRelayOptions(args, io.Discard)
	if err != nil {
		t.Fatalf("服务配置转出的参数 relay 解析不了：%v", err)
	}
	if opts.extListen != "127.0.0.1:18444" || opts.extKeyFile != "" || opts.extBufferMB != 8 || opts.extSpillMB != 256 || opts.stateDir != cfg.StateDir {
		t.Fatalf("解析结果：%+v", opts)
	}
	hc, ok := extHostConfig(opts)
	if !ok || hc.KeyFile != filepath.Join(cfg.StateDir, "ext-api.key") || hc.Events.StateDir != cfg.StateDir {
		t.Fatalf("服务默认配置下密钥文件与事件日志应在状态目录里：ok=%v %+v", ok, hc)
	}

	cfg.ExtKeyFile, cfg.ExtBufferMB, cfg.ExtSpillMB = `C:\keys\ext-api.key`, intPtr(1), intPtr(0)
	opts, err = parseRelayOptions(cfg.relayArgs(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if opts.extKeyFile != cfg.ExtKeyFile || opts.extBufferMB != 1 || opts.extSpillMB != 0 {
		t.Fatalf("显式值应原样传给 relay：%+v", opts)
	}
}

// ext_* 的格式与范围错误是配置错误；主机不是 loopback 字面量不算错误（relay 运行时不开启、记日志）。
func TestWindowsServiceConfigExtValidate(t *testing.T) {
	paths, _ := extServicePaths(t)
	bad := []struct {
		name string
		mod  func(*windowsServiceConfig)
	}{
		{"端口 0", func(c *windowsServiceConfig) { c.ExtListen = "127.0.0.1:0" }},
		{"缺端口", func(c *windowsServiceConfig) { c.ExtListen = "127.0.0.1" }},
		{"缓冲 0", func(c *windowsServiceConfig) { c.ExtListen, c.ExtBufferMB = "127.0.0.1:18444", intPtr(0) }},
		{"缓冲 257", func(c *windowsServiceConfig) { c.ExtBufferMB = intPtr(257) }},
		{"落盘 1", func(c *windowsServiceConfig) { c.ExtSpillMB = intPtr(1) }},
		{"落盘 65537", func(c *windowsServiceConfig) { c.ExtSpillMB = intPtr(65537) }},
		{"密钥文件相对路径", func(c *windowsServiceConfig) { c.ExtListen, c.ExtKeyFile = "127.0.0.1:18444", "ext-api.key" }},
	}
	for _, tc := range bad {
		cfg := defaultWindowsServiceConfig(paths)
		tc.mod(&cfg)
		if err := cfg.validate(); err == nil {
			t.Errorf("%s：validate 应报错", tc.name)
		}
	}
	good := []func(*windowsServiceConfig){
		func(c *windowsServiceConfig) { c.ExtListen = "192.0.2.1:18444" },
		func(c *windowsServiceConfig) { c.ExtListen = "localhost:18444" },
		func(c *windowsServiceConfig) {
			c.ExtListen, c.ExtKeyFile, c.ExtBufferMB, c.ExtSpillMB = "[::1]:18444", `C:\keys\ext-api.key`, intPtr(256), intPtr(65536)
		},
	}
	for i, mod := range good {
		cfg := defaultWindowsServiceConfig(paths)
		mod(&cfg)
		if err := cfg.validate(); err != nil {
			t.Errorf("第 %d 组应通过：%v", i+1, err)
		}
	}
}
