package main

import (
	"bytes"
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

// Windows 服务配置必须把开关原样转成命令行参数，否则装成服务后开了也不生效。
func TestAggregateIPv6LimitsServiceArgs(t *testing.T) {
	for _, want := range []bool{true, false} {
		cfg := windowsServiceConfig{ListenAddr: ":8443", AggregateIPv6Limits: want}
		found := false
		for _, a := range cfg.relayArgs() {
			if a == "--aggregate-ipv6-limits="+boolWord(want) {
				found = true
			}
		}
		if !found {
			t.Errorf("服务参数缺少 --aggregate-ipv6-limits=%v", want)
		}
	}
}

func boolWord(b bool) string {
	if b {
		return "true"
	}
	return "false"
}
