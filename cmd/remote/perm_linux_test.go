//go:build linux

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestServiceUserCanReplaceExe：自升级替换 exe 全靠目录项操作（改名、写新文件、删备份），
// 因此判据是**所在目录可写且可搜索**，与 exe 自身的权限位无关——root 装文件、目录归用户
// 是可行的部署方式，不能误判成不可替换。
func TestServiceUserCanReplaceExe(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("权限位判断对 root 一律放行，只读目录也会判为可替换；以非 root 运行才有意义")
	}
	dir := t.TempDir()
	exe := filepath.Join(dir, "remote")
	if err := os.WriteFile(exe, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	uid, gid := os.Getuid(), os.Getgid()

	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 文件只读、目录可写：rename + 写新文件照样能完成。
	if err := os.Chmod(exe, 0o555); err != nil {
		t.Fatal(err)
	}
	if ok, why := serviceUserCanReplaceExe(exe, uid, gid); !ok {
		t.Fatalf("目录可写即应判为可替换（文件权限位不参与判断）: %s", why)
	}

	// 目录不可写：无法建备份、无法把候选放到原路径。
	if err := os.Chmod(exe, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o755) // t.TempDir 清理需要写权限
	if ok, _ := serviceUserCanReplaceExe(exe, uid, gid); ok {
		t.Fatal("只读目录应判为不可替换")
	}
}

// TestServiceUserCanReplaceExeStickyDir：粘滞位目录（1777）owner 取当前用户、别的 uid
// 来探——目录可写但对别人的文件既不能改名也不能删，必须判为不可替换。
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

	if ok, _ := serviceUserCanReplaceExe(exe, os.Getuid(), os.Getgid()); !ok {
		t.Fatal("粘滞位目录里属于自己的文件应可替换")
	}
	if ok, why := serviceUserCanReplaceExe(exe, os.Getuid()+1, os.Getgid()+1); ok {
		t.Fatalf("粘滞位目录里别人的文件应判为不可替换，实际通过: %s", why)
	}
}

// TestServiceUserCanReplaceExeOtherUser：用另一个 uid 模拟「服务用户不是目录属主」，
// 这是 sudo service install 后最常见的组合（root 装在 /usr/local/bin）。
func TestServiceUserCanReplaceExeOtherUser(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "remote")
	if err := os.WriteFile(exe, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if os.Getuid() == 0 {
		t.Skip("以 root 运行，无法用另一个 uid 模拟普通用户")
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 目录 0755、other 无写位：非属主用户不可替换。
	if ok, why := serviceUserCanReplaceExe(exe, os.Getuid()+1, os.Getgid()+1); ok {
		t.Fatalf("非属主且 other 无写位时应判为不可替换，实际通过: %s", why)
	}
}
