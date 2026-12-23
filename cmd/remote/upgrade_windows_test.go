//go:build windows

package main

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if os.Getenv("REMOTE_ASSIST_TEST_OLD_PROCESS") == "1" {
		for {
			time.Sleep(time.Hour)
		}
	}
	if marker := os.Getenv("REMOTE_ASSIST_TEST_GRACEFUL_MARKER"); marker != "" {
		stop := startGracefulExitListener(false, func() {
			_ = os.WriteFile(marker, []byte("graceful"), 0o600)
			os.Exit(0)
		})
		defer stop()
		if ready := os.Getenv("REMOTE_ASSIST_TEST_GRACEFUL_READY"); ready != "" {
			_ = os.WriteFile(ready, []byte("ready"), 0o600)
		}
		for {
			time.Sleep(time.Hour)
		}
	}
	if os.Getenv("REMOTE_ASSIST_TEST_NEW_PROCESS") == "1" {
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestWindowsUpgradeRenameRollbackAndCommit(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "remote-assist.exe")
	copyFileForUpgradeTest(t, os.Args[0], target)

	old := exec.Command(target)
	old.Env = append(os.Environ(), "REMOTE_ASSIST_TEST_OLD_PROCESS=1")
	if err := old.Start(); err != nil {
		t.Fatal(err)
	}
	oldWaited := false
	defer func() {
		if !oldWaited {
			_ = old.Process.Kill()
			_, _ = old.Process.Wait()
		}
	}()

	previous, hadPrevious := os.LookupEnv("REMOTE_ASSIST_TEST_NEW_PROCESS")
	if err := os.Setenv("REMOTE_ASSIST_TEST_NEW_PROCESS", "1"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if hadPrevious {
			_ = os.Setenv("REMOTE_ASSIST_TEST_NEW_PROCESS", previous)
		} else {
			_ = os.Unsetenv("REMOTE_ASSIST_TEST_NEW_PROCESS")
		}
	}()

	runStage := func(suffix string) (backup, pidFile string) {
		upgradeDir := filepath.Join(dir, "upgrade-"+suffix)
		backup = target + ".old-" + suffix
		pidFile = filepath.Join(upgradeDir, "new.pid")
		err := runUpgradeStage([]string{
			"--old-pid", strconv.Itoa(old.Process.Pid),
			"--home", filepath.Join(upgradeDir, "home"),
			"--code-file", filepath.Join(upgradeDir, "code.json"),
			"--pid-file", pidFile,
			"--log-file", filepath.Join(upgradeDir, "new.log"),
			"--server", "127.0.0.1:1",
			"--target", target,
			"--backup", backup,
			"--cwd", dir,
			"--", target,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(target); err != nil {
			t.Fatalf("candidate was not installed at original path: %v", err)
		}
		if _, err := os.Stat(backup); err != nil {
			t.Fatalf("running old executable was not renamed: %v", err)
		}
		return backup, pidFile
	}

	backup, pidFile := runStage("rollback")
	if err := runUpgradeFinalize([]string{
		"--action", "rollback", "--old-pid", strconv.Itoa(old.Process.Pid),
		"--pid-file", pidFile, "--target", target, "--backup", backup,
		"--failed", target + ".failed",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(backup); !os.IsNotExist(err) {
		t.Fatalf("rollback left backup behind: %v", err)
	}

	backup, _ = runStage("commit")
	if err := runUpgradeFinalize([]string{
		"--action", "commit", "--old-pid", strconv.Itoa(old.Process.Pid), "--backup", backup,
	}); err != nil {
		t.Fatal(err)
	}
	_, _ = old.Process.Wait()
	oldWaited = true
	if _, err := os.Stat(backup); !os.IsNotExist(err) {
		t.Fatalf("commit left backup behind: %v", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("commit removed installed candidate: %v", err)
	}
}

// TestWindowsRollbackRestoresBackupWhenTargetMissing 原路径为空时（stage 改名原 exe 后被杀、
// 或候选刚放上就被 Defender 隔离）回滚也必须把备份放回原名，而不是因"移开候选"失败而放弃。
func TestWindowsRollbackRestoresBackupWhenTargetMissing(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "remote-assist.exe")
	backup := target + ".old-test"
	if err := os.WriteFile(backup, []byte("old executable"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := runUpgradeFinalize([]string{
		"--action", "rollback", "--old-pid", "0", "--new-pid", "0",
		"--target", target, "--backup", backup, "--failed", target + ".failed-test",
	})
	if err != nil {
		t.Fatalf("原路径为空时回滚失败: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "old executable" {
		t.Fatalf("备份没有放回原名: %q, %v", got, err)
	}
	if _, err := os.Stat(backup); !os.IsNotExist(err) {
		t.Fatalf("回滚后备份仍在: %v", err)
	}
}

// TestWindowsGracefulExitCommitAndPendingCleanup 验证：
// 1. commit / stop-pid 优先发命名事件让旧进程优雅退出（写下 marker 并以退出码 0 退场）；
// 2. commit 带 --cleanup-dir 时一并清理 .remote-assist-upgrade-* 暂存目录；
// 3. startPendingOldCleanup 在旧进程退出后立即删除旧 exe 备份并清空环境变量。
func TestWindowsGracefulExitCommitAndPendingCleanup(t *testing.T) {
	dir := t.TempDir()
	oldExe := filepath.Join(dir, "remote-assist.exe.old-graceful")
	copyFileForUpgradeTest(t, os.Args[0], oldExe)
	marker := filepath.Join(dir, "graceful.marker")
	ready := filepath.Join(dir, "graceful.ready")

	old := exec.Command(oldExe)
	old.Env = append(os.Environ(),
		"REMOTE_ASSIST_TEST_GRACEFUL_MARKER="+marker,
		"REMOTE_ASSIST_TEST_GRACEFUL_READY="+ready,
	)
	if err := old.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if old.ProcessState == nil {
			_ = old.Process.Kill()
			_, _ = old.Process.Wait()
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("测试子进程未能及时就绪")
		}
		time.Sleep(20 * time.Millisecond)
	}

	stageDir := filepath.Join(dir, ".remote-assist-upgrade-abcdef")
	if err := os.MkdirAll(filepath.Join(stageDir, "home"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stageDir, "remote-assist-new.exe"), []byte("cand"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := runUpgradeFinalize([]string{
		"--action", "commit",
		"--old-pid", strconv.Itoa(old.Process.Pid),
		"--backup", oldExe,
		"--cleanup-dir", stageDir,
	}); err != nil {
		t.Fatalf("commit 失败: %v", err)
	}
	if err := old.Wait(); err != nil {
		t.Fatalf("旧进程应优雅退出（退出码 0），实际: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("未触发优雅退出回调: %v", err)
	}
	if _, err := os.Stat(oldExe); !os.IsNotExist(err) {
		t.Fatalf("旧 exe 备份未被删除: %v", err)
	}
	if _, err := os.Stat(stageDir); !os.IsNotExist(err) {
		t.Fatalf("升级暂存目录未被清理: %v", err)
	}

	// 再验证 startPendingOldCleanup 在旧进程退出后自动秒删备份并清空环境变量。
	oldExe2 := filepath.Join(dir, "remote-assist.exe.selfupdate-old-2")
	copyFileForUpgradeTest(t, os.Args[0], oldExe2)
	ready2 := filepath.Join(dir, "graceful2.ready")
	marker2 := filepath.Join(dir, "graceful2.marker")
	old2 := exec.Command(oldExe2)
	old2.Env = append(os.Environ(),
		"REMOTE_ASSIST_TEST_GRACEFUL_MARKER="+marker2,
		"REMOTE_ASSIST_TEST_GRACEFUL_READY="+ready2,
	)
	if err := old2.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if old2.ProcessState == nil {
			_ = old2.Process.Kill()
			_, _ = old2.Process.Wait()
		}
	}()
	deadline = time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(ready2); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("测试子进程 2 未能及时就绪")
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Setenv(envCleanupOldPID, strconv.Itoa(old2.Process.Pid))
	t.Setenv(envCleanupOldPath, oldExe2)
	startPendingOldCleanup(filepath.Join(dir, "remote-assist.exe"))
	if os.Getenv(envCleanupOldPID) != "" || os.Getenv(envCleanupOldPath) != "" {
		t.Fatal("startPendingOldCleanup 应立即清除内部环境变量避免子进程继承")
	}
	// 用 stop-pid 优雅通知 old2 退出，随后后台清理协程应立即删除 oldExe2。
	if err := runUpgradeFinalize([]string{"--action", "stop-pid", "--pid", strconv.Itoa(old2.Process.Pid)}); err != nil {
		t.Fatalf("stop-pid 失败: %v", err)
	}
	_ = old2.Wait()
	deadline = time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(oldExe2); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("旧进程退出后 startPendingOldCleanup 未能删除 %s", oldExe2)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func copyFileForUpgradeTest(t *testing.T, source, target string) {
	t.Helper()
	in, err := os.Open(source)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.Create(target)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
}
