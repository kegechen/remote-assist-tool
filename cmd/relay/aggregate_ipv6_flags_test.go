package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 按 IPv6 /64 归并限流是**默认关闭**的运维开关：默认值写错（比如误开）会让
// 共享同一个 /64 的正常用户互相拖累，属于影响面很大的静默行为变化。
func TestAggregateIPv6LimitsDefaultsOff(t *testing.T) {
	opts, err := parseRelayOptions(nil, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if opts.aggregateIPv6Limits {
		t.Fatal("aggregate-ipv6-limits 默认应为关闭")
	}
}

func TestAggregateIPv6LimitsFlagParses(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"--aggregate-ipv6-limits"}, true},
		{[]string{"--aggregate-ipv6-limits=true"}, true},
		{[]string{"--aggregate-ipv6-limits=false"}, false},
	} {
		opts, err := parseRelayOptions(tc.args, &bytes.Buffer{})
		if err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		if opts.aggregateIPv6Limits != tc.want {
			t.Errorf("%v: 期望 %v，实际 %v", tc.args, tc.want, opts.aggregateIPv6Limits)
		}
	}
}

// 只有显式开启时才转成命令行参数：nil（没写）与 false 都不传，
// 保证默认配置重写后不出现该旗标，回滚到旧 relay 也能启动。
func TestAggregateIPv6LimitsServiceArgs(t *testing.T) {
	base := windowsServiceConfig{ListenAddr: ":8443", AuditLog: "", CertsDir: ""}

	hasFlag := func(cfg windowsServiceConfig) bool {
		for _, a := range cfg.relayArgs() {
			if a == "--aggregate-ipv6-limits" || strings.HasPrefix(a, "--aggregate-ipv6-limits=") {
				return true
			}
		}
		return false
	}

	if hasFlag(base) {
		t.Error("未设置时不应传 --aggregate-ipv6-limits")
	}
	off := false
	base.AggregateIPv6Limits = &off
	if hasFlag(base) {
		t.Error("显式 false 不应传 --aggregate-ipv6-limits")
	}
	on := true
	base.AggregateIPv6Limits = &on
	if !hasFlag(base) {
		t.Error("显式 true 应传 --aggregate-ipv6-limits")
	}
}

// 回滚兼容：旧配置（没有 aggregate_ipv6_limits）能被加载；默认配置重写后不含该字段，
// 旧版 relay 的严格解析（DisallowUnknownFields）仍能读。
func TestAggregateIPv6LimitsRollbackCompat(t *testing.T) {
	dir := t.TempDir()

	oldPath := filepath.Join(dir, "old.json")
	old := `{"listen":":8443","ttl":"30m","length":10,"audit":"` +
		strings.ReplaceAll(filepath.Join(dir, "audit.jsonl"), `\`, `\\`) + `","certs_dir":"` +
		strings.ReplaceAll(filepath.Join(dir, "certs"), `\`, `\\`) + `","trust_source_ip":true}`
	if err := os.WriteFile(oldPath, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadWindowsServiceConfig(oldPath, windowsServiceConfig{})
	if err != nil {
		t.Fatalf("旧配置应能加载: %v", err)
	}
	if loaded.AggregateIPv6Limits != nil {
		t.Fatalf("旧配置不应带 aggregate_ipv6_limits: %+v", loaded)
	}

	rewritten := filepath.Join(dir, "rewritten.json")
	if err := writeWindowsServiceConfig(rewritten, loaded, true); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(rewritten)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "aggregate_ipv6_limits") {
		t.Fatalf("重写后的默认配置不应出现 aggregate_ipv6_limits: %s", data)
	}
}
