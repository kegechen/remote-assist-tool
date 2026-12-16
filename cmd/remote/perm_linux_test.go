//go:build linux

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// 这些用例都在本进程里以「假装是别的 uid」的方式调用判定函数，不实际切换身份。
// permissionForUID 对 root 一律放行，所以整组用例在 root 下没有意义，直接跳过。

func TestServiceUserCanReplaceExe(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("权限位判断对 root 一律放行，只读目录也会判为可替换；以非 root 运行才有意义")
	}
	dir := t.TempDir()
	exe := filepath.Join(dir, "remote")
	if err := os.WriteFile(exe, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	uid := os.Getuid()
	gids := []int{os.Getgid()}

	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 文件只读、目录可写可搜索：rename + 写新文件照样能完成，文件权限位不参与判断。
	if err := os.Chmod(exe, 0o555); err != nil {
		t.Fatal(err)
	}
	if ok, why := serviceUserCanReplaceExe(exe, uid, gids); !ok {
		t.Fatalf("目录可写可搜索即应判为可替换: %s", why)
	}

	// 只读目录：建不了备份、也放不下候选。
	if err := os.Chmod(exe, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o755) // t.TempDir 清理需要写权限
	if ok, _ := serviceUserCanReplaceExe(exe, uid, gids); ok {
		t.Fatal("只读目录应判为不可替换")
	}

	// 有写位但缺搜索位（0622）：目录项能改，路径却解析不了，实际操作仍会失败。
	if err := os.Chmod(dir, 0o622); err != nil {
		t.Fatal(err)
	}
	if ok, why := serviceUserCanReplaceExe(exe, uid, gids); ok {
		t.Fatalf("有写无搜索位的目录应判为不可替换: %s", why)
	}
}

// TestServiceUserCanReplaceExeOtherUser：用另一个 uid 模拟「服务用户不是目录属主」，
// 这是 sudo service install 后最常见的组合（root 装在 /usr/local/bin）。
func TestServiceUserCanReplaceExeOtherUser(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("以 root 运行，无法用另一个 uid 模拟普通用户")
	}
	dir := t.TempDir()
	exe := filepath.Join(dir, "remote")
	if err := os.WriteFile(exe, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 目录 0755、other 无写位：非属主用户不可替换。
	if ok, why := serviceUserCanReplaceExe(exe, os.Getuid()+1, []int{os.Getgid() + 1}); ok {
		t.Fatalf("非属主且 other 无写位时应判为不可替换，实际通过: %s", why)
	}
}

// TestServiceUserCanReplaceExeStickyDir：粘滞位目录（1777）里能改名/删除目录项的是
// 文件属主或目录属主；两者都不是时，目录「可写」也不代表能替换。
func TestServiceUserCanReplaceExeStickyDir(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root 不受粘滞位约束")
	}
	dir := t.TempDir()
	exe := filepath.Join(dir, "remote")
	if err := os.WriteFile(exe, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	// 粘滞位在 os.FileMode 里是 os.ModeSticky，不是 0o1000 权限位；只写 0o1777
	// 会被 Perm() 截成 0777，粘滞位根本不会生效。
	if err := os.Chmod(dir, 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o755)

	uid, gids := os.Getuid(), []int{os.Getgid()}
	// 文件属主就是服务用户：可以替换。
	if ok, why := serviceUserCanReplaceExe(exe, uid, gids); !ok {
		t.Fatalf("粘滞位目录里属于自己的文件应可替换: %s", why)
	}
	// 文件和目录都不属于该用户：不可替换。
	if ok, why := serviceUserCanReplaceExe(exe, uid+1, []int{os.Getgid() + 1}); ok {
		t.Fatalf("粘滞位目录里文件与目录都不属于该用户时应判为不可替换，实际通过: %s", why)
	}
}

// TestPermissionForUIDUsesSupplementaryGroups：systemd 设置 User= 时默认 initgroups()，
// 靠附加组拿到的写权限必须算数，否则会把可用的部署误判成不可写。
func TestPermissionForUIDUsesSupplementaryGroups(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root 一律放行")
	}
	dir := t.TempDir()
	uid := os.Getuid()
	foreign := uid + 1 // 属主换成「别人」，这样能否访问就只取决于 group/other 位
	if err := os.Chown(dir, foreign, os.Getgid()); err != nil {
		t.Skipf("无法 chown 目录，跳过附加组用例: %v", err)
	}
	// group 位可写可搜索、other 位全无：只有组命中才放行。
	if err := os.Chmod(dir, 0o070); err != nil {
		t.Fatal(err)
	}
	if err := permissionForUID(dir, uid, []int{os.Getgid()}, 0o2|0o1); err != nil {
		t.Fatalf("附加组命中的写/搜索权限应放行: %v", err)
	}
	if err := permissionForUID(dir, uid, []int{os.Getgid() + 1}, 0o2); err == nil {
		t.Fatal("不在该组时应判为没有写权限")
	}
}

// TestAccessBitsFor：属主优先、其次附加组、最后 other，与 access(2) 顺序一致。
func TestAccessBitsFor(t *testing.T) {
	const mode = 0o604 // owner rw-, group ---, other r--
	if got := accessBitsFor(mode, 1000, 1000, 1000, []int{1000}); got != 0o6 {
		t.Fatalf("属主应命中 owner 位: %o", got)
	}
	if got := accessBitsFor(mode, 2000, 1000, 1000, []int{1000}); got != 0o0 {
		t.Fatalf("附加组应命中 group 位（不得回落 other）: %o", got)
	}
	if got := accessBitsFor(mode, 2000, 2000, 1000, []int{1000}); got != 0o4 {
		t.Fatalf("其他用户应命中 other 位: %o", got)
	}
}
