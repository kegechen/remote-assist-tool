//go:build windows

package main

import (
	"testing"

	"golang.org/x/sys/windows"
)

// 这两条用例锁住「按子命令申请最小权限」：status 只需要查询权限，普通用户
// 才能从任意路径、任意账户查询。真实权限拒绝无法在 CI 的任意账户下稳定复现，
// 所以这里直接断言访问位，防止有人改回 SERVICE_ALL_ACCESS / SC_MANAGER_ALL_ACCESS。

func TestServiceAccessLeavesOutAllAccess(t *testing.T) {
	claims := map[string]uint32{
		"status":    svcAccessStatus,
		"start":     svcAccessStart,
		"stop":      svcAccessStop,
		"uninstall": svcAccessDelete,
	}
	for name, access := range claims {
		if access&windows.SERVICE_ALL_ACCESS == windows.SERVICE_ALL_ACCESS {
			t.Errorf("%s access = %#x, must not request SERVICE_ALL_ACCESS", name, access)
		}
	}
	if scmAccessManage&uint32(windows.SC_MANAGER_ALL_ACCESS) == uint32(windows.SC_MANAGER_ALL_ACCESS) {
		t.Errorf("scmAccessManage = %#x, must not request SC_MANAGER_ALL_ACCESS", scmAccessManage)
	}
}

func TestStatusAccessTriesConfigThenFallsBack(t *testing.T) {
	// 先按「状态 + 配置」申请（默认 DACL 下能直接拿到 BinaryPathName），
	// 被拒时用 state-only 降级——两条路都必须存在，缺一条就会回到
	// 「普通用户查不了状态」或「读不到协助码路径」的老问题。
	if svcAccessStatus != uint32(windows.SERVICE_QUERY_STATUS|windows.SERVICE_QUERY_CONFIG) {
		t.Errorf("svcAccessStatus = %#x, want QUERY_STATUS|QUERY_CONFIG", svcAccessStatus)
	}
	if svcAccessStateOnly != uint32(windows.SERVICE_QUERY_STATUS) {
		t.Errorf("svcAccessStateOnly = %#x, want QUERY_STATUS", svcAccessStateOnly)
	}
}

func TestStatusAccessIsReadOnly(t *testing.T) {
	const writeBits = windows.SERVICE_START | windows.SERVICE_STOP | windows.SERVICE_CHANGE_CONFIG |
		windows.SERVICE_PAUSE_CONTINUE | windows.SERVICE_USER_DEFINED_CONTROL | windows.DELETE
	if svcAccessStatus&writeBits != 0 {
		t.Errorf("status access = %#x, must be read-only", svcAccessStatus)
	}
	if scmAccessCreate != uint32(windows.SC_MANAGER_CREATE_SERVICE) {
		t.Errorf("scmAccessCreate = %#x, want SC_MANAGER_CREATE_SERVICE", scmAccessCreate)
	}
	if scmAccessManage != uint32(windows.SC_MANAGER_CONNECT) {
		t.Errorf("scmAccessManage = %#x, want SC_MANAGER_CONNECT", scmAccessManage)
	}
}
