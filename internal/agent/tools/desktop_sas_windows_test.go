//go:build windows

package tools

import (
	"errors"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// tokenOwnsPrivilege 独立通过 GetTokenInformation(TokenPrivileges) 查询当前进程令牌是否真实持有指定特权。
func tokenOwnsPrivilege(t *testing.T, name string) bool {
	t.Helper()
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &tok); err != nil {
		t.Fatalf("OpenProcessToken: %v", err)
	}
	defer tok.Close()
	want, err := tokenLUID(tok, name)
	if err != nil {
		t.Fatalf("tokenLUID(%s): %v", name, err)
	}
	var need uint32
	_ = windows.GetTokenInformation(tok, windows.TokenPrivileges, nil, 0, &need)
	if need == 0 {
		return false
	}
	buf := make([]byte, need)
	if err := windows.GetTokenInformation(tok, windows.TokenPrivileges, &buf[0], need, &need); err != nil {
		t.Fatalf("GetTokenInformation(TokenPrivileges): %v", err)
	}
	tp := (*windows.Tokenprivileges)(unsafe.Pointer(&buf[0]))
	privs := unsafe.Slice(&tp.Privileges[0], tp.PrivilegeCount)
	for _, p := range privs {
		if p.Luid == want {
			return true
		}
	}
	return false
}

// TestEnableTcbPrivilegeNotFalsePositive 锁定普通权限进程（令牌中实际不含 SeTcbPrivilege）调用
// enableTcbPrivilege() 必须返回 false；若未来漏检 ERROR_NOT_ALL_ASSIGNED 导致假阳性，本测试必然失败。
func TestEnableTcbPrivilegeNotFalsePositive(t *testing.T) {
	if tokenOwnsPrivilege(t, "SeTcbPrivilege") {
		t.Skip("当前进程令牌确实持有 SeTcbPrivilege（如 LocalSystem），跳过普通权限假阳性校验")
	}
	if present, enabled := tokenHasTcbPrivilege(); present || enabled {
		t.Fatalf("当前进程不持有 SeTcbPrivilege，但 tokenHasTcbPrivilege() 返回 present=%v enabled=%v（假阳性）", present, enabled)
	}
	if setTcbPrivilege(true) {
		t.Fatal("当前进程不持有 SeTcbPrivilege，但 setTcbPrivilege(true) 返回 true（假阳性）")
	}
}

// TestResolveSASCallMatrix 覆盖 Windows SoftwareSASGeneration 位掩码（0/1/2/3）× 权限矩阵，
// 防止将 Services(1) 与 Ease-of-Access(2) 颠倒或放行无 uiAccess 的普通前台进程。
func TestResolveSASCallMatrix(t *testing.T) {
	cases := []struct {
		name      string
		policy    uint64
		policyErr error
		hasTcb    bool
		hasUI     bool
		wantUser  uintptr
		wantErr   bool
	}{
		{"LocalSystem+policy0(禁止)", 0, nil, true, false, 0, true},
		{"LocalSystem+policy1(仅服务)", 1, nil, true, false, 0, false},
		{"LocalSystem+policy2(仅辅助功能)", 2, nil, true, false, 0, true},
		{"LocalSystem+policy3(全部允许)", 3, nil, true, false, 0, false},
		{"LocalSystem+策略读取失败兜底放行", 0, errors.New("denied"), true, false, 0, false},
		{"普通进程+policy3(无uiAccess必须拦截)", 3, nil, false, false, 0, true},
		{"普通进程+policy1(必须拦截)", 1, nil, false, false, 0, true},
		{"uiAccess应用+policy1(仅服务禁止应用)", 1, nil, false, true, 0, true},
		{"uiAccess应用+policy2(允许应用)", 2, nil, false, true, 1, false},
		{"uiAccess应用+policy3(允许应用)", 3, nil, false, true, 1, false},
	}
	for _, tc := range cases {
		got, err := resolveSASCall(tc.policy, tc.policyErr, tc.hasTcb, tc.hasUI)
		if (err != nil) != tc.wantErr {
			t.Fatalf("%s: err=%v, wantErr=%v", tc.name, err, tc.wantErr)
		}
		if err == nil && got != tc.wantUser {
			t.Fatalf("%s: asUser=%d, want %d", tc.name, got, tc.wantUser)
		}
	}
}

func TestSASThrottle(t *testing.T) {
	prev := sasLastSentNs.Swap(0)
	t.Cleanup(func() { sasLastSentNs.Store(prev) })

	base := time.Now()
	if sasShouldThrottle(base) {
		t.Fatal("首次调用不应被节流")
	}
	if !sasShouldThrottle(base.Add(100 * time.Millisecond)) {
		t.Fatal("500ms 内的重复调用应被节流")
	}
	if sasShouldThrottle(base.Add(sasMinInterval)) {
		t.Fatal("超过 500ms 后应放行")
	}
}
