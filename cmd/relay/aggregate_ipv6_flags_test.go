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
