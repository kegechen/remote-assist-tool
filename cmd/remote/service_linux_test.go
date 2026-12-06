//go:build linux

package main

import (
	"os"
	"strings"
	"testing"
)

func TestPermissionHint(t *testing.T) {
	permissionOutputs := []string{
		"Failed to stop remote-assist.service: Access denied",
		"Failed to start x.service: Permission denied.",
		"Failed to start x.service: Interactive authentication required.",
		"Failed to start x.service: Not authorized.",
		"权限不足", "权限不够", "需要认证",
	}
	for _, out := range permissionOutputs {
		got := permissionHint("stop", out)
		if os.Geteuid() == 0 {
			if got != "" {
				t.Fatalf("permissionHint(%q) as root = %q, want empty", out, got)
			}
			continue
		}
		if !strings.Contains(got, "sudo remote service stop") {
			t.Errorf("permissionHint(%q) = %q, want a sudo hint", out, got)
		}
	}

	// 非权限原因不该建议 sudo：照做也解决不了。
	for _, out := range []string{
		"Failed to start x.service: Unit x.service not found.",
		"Job for x.service failed because the control process exited with error code.",
		"",
	} {
		if got := permissionHint("start", out); got != "" {
			t.Errorf("permissionHint(%q) = %q, want empty", out, got)
		}
	}
}
