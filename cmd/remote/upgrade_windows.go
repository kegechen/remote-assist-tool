//go:build windows

package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

func runUpgradeCommand(name string, args []string) error {
	switch name {
	case "upgrade-stage":
		return runUpgradeStage(args)
	case "upgrade-finalize":
		return runUpgradeFinalize(args)
	default:
		return fmt.Errorf("unknown command %q", name)
	}
}

func runUpgradeStage(args []string) error {
	fs := flag.NewFlagSet("upgrade-stage", flag.ContinueOnError)
	oldPID := fs.Int("old-pid", 0, "old share PID")
	home := fs.String("home", "", "isolated user profile")
	codeFile := fs.String("code-file", "", "new share code file")
	pidFile := fs.String("pid-file", "", "new share PID file")
	logFile := fs.String("log-file", "", "new share log file")
	server := fs.String("server", "", "effective relay server")
	target := fs.String("target", "", "installed executable path")
	backup := fs.String("backup", "", "old executable backup path")
	cwd := fs.String("cwd", "", "old share working directory")
	controller := fs.Bool("controller", false, "start a detached transition share (service upgrade) without touching the installed executable")
	if err := fs.Parse(args); err != nil {
		return err
	}
	// 服务模式升级的过渡 share：只负责在服务停止期间保住 help 通道，不碰已安装的可执行
	// 文件；用候选二进制以独立的 --new-instance 身份运行，服务 share 重启后不会与它撞
	// ClientID，也不等那把服务实例锁（锁仍由服务 share 持有）。
	if *controller {
		return startServiceControllerShare(fs, *oldPID, *codeFile, *pidFile, *logFile, *server)
	}
	if *oldPID <= 1 || *home == "" || *codeFile == "" || *pidFile == "" || *logFile == "" || *target == "" || *backup == "" {
		return errors.New("old-pid, home, code-file, pid-file, log-file, target and backup are required")
	}
	oldArgv := fs.Args()
	if len(oldArgv) == 0 {
		return errors.New("old share argv is required after --")
	}
	shareArgs, err := upgradedShareArgs(oldArgv, *server, *codeFile)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(*home, 0700); err != nil {
		return fmt.Errorf("create isolated user profile: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(*codeFile), 0700); err != nil {
		return fmt.Errorf("create upgrade directory: %w", err)
	}
	if _, err := os.Stat(*backup); err == nil {
		return fmt.Errorf("backup path already exists: %s", *backup)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("check backup path: %w", err)
	}

	source, err := os.Executable()
	if err != nil {
		return err
	}
	adjacent, err := copyExecutableBeside(source, *target)
	if err != nil {
		return err
	}
	keepAdjacent := false
	defer func() {
		if !keepAdjacent {
			_ = os.Remove(adjacent)
		}
	}()

	if err := os.Rename(*target, *backup); err != nil {
		return fmt.Errorf("rename running old executable to backup: %w", err)
	}
	restoreOld := true
	defer func() {
		if restoreOld {
			_ = os.Rename(*backup, *target)
		}
	}()
	if err := os.Rename(adjacent, *target); err != nil {
		return fmt.Errorf("place candidate at original path: %w", err)
	}
	keepAdjacent = true

	logOut, err := os.OpenFile(*logFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		if rollbackErr := rollbackInstalledCandidate(*target, *backup); rollbackErr != nil {
			return fmt.Errorf("open log: %v; restore old executable: %w", err, rollbackErr)
		}
		restoreOld = false
		return fmt.Errorf("open log: %w", err)
	}
	cmd := exec.Command(*target, shareArgs...)
	// 先存原值再改写：隔离只服务于握手期的 ClientID 独立，继任者抢到实例锁后会还原；
	// 同时把暂存目录传给继任者，待 old 退出、升级提交后由继任者解绑 new.log 句柄并删净暂存目录。
	stagedEnv := stashOrigHomeEnv(os.Environ(), "HOME", "USERPROFILE")
	stagedEnv = replaceEnv(stagedEnv, upgradeStageDirEnv, filepath.Dir(*codeFile))
	stagedEnv = replaceEnv(stagedEnv, upgradeWaitOldPIDEnv, strconv.Itoa(*oldPID))
	cmd.Env = replaceEnv(replaceEnv(stagedEnv, "HOME", *home), "USERPROFILE", *home)
	if *cwd != "" {
		cmd.Dir = *cwd
	}
	cmd.Stdin = nil
	cmd.Stdout = logOut
	cmd.Stderr = logOut
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP,
		HideWindow:    true,
	}
	if err := cmd.Start(); err != nil {
		logOut.Close()
		if rollbackErr := rollbackInstalledCandidate(*target, *backup); rollbackErr != nil {
			return fmt.Errorf("start new share: %v; restore old executable: %w", err, rollbackErr)
		}
		restoreOld = false
		return fmt.Errorf("start new share: %w", err)
	}
	if err := writeFileAtomic(*pidFile, []byte(strconv.Itoa(cmd.Process.Pid)+"\n"), 0600); err != nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		logOut.Close()
		if rollbackErr := rollbackInstalledCandidate(*target, *backup); rollbackErr != nil {
			return fmt.Errorf("write pid file: %v; restore old executable: %w", err, rollbackErr)
		}
		restoreOld = false
		return fmt.Errorf("write pid file: %w", err)
	}
	_ = cmd.Process.Release()
	_ = logOut.Close()
	restoreOld = false
	return nil
}

// startServiceControllerShare 服务模式升级的过渡 share：以候选二进制起一个脱离会话的
// 普通 --new-instance share，接管 help 通道；服务重启期间应用层命令由它执行，服务的
// 停止/启动不会切断 help。它不写宿主 code-file、不参与实例锁交接。
//
// 参数里带 old share 的完整命令行（`--` 之后），以便沿用 --root / allow / deny / TLS /
// min-proto 等策略；只重写 server 与 code-file，剥掉 --service-managed / --upgrade-successor。
func startServiceControllerShare(fs *flag.FlagSet, oldPID int, codeFile, pidFile, logFile, server string) error {
	if oldPID <= 1 || codeFile == "" || pidFile == "" || logFile == "" {
		return errors.New("old-pid, code-file, pid-file and log-file are required")
	}
	oldArgv := fs.Args()
	if len(oldArgv) == 0 {
		return errors.New("old share argv is required after --")
	}
	shareArgs, err := upgradedShareArgsWith(oldArgv, server, codeFile, logFile, true)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(codeFile), 0700); err != nil {
		return fmt.Errorf("create upgrade directory: %w", err)
	}
	logOut, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return fmt.Errorf("open log: %w", err)
	}
	source, err := os.Executable()
	if err != nil {
		logOut.Close()
		return err
	}
	cmd := exec.Command(source, shareArgs...)
	cmd.Stdin = nil
	cmd.Stdout = logOut
	cmd.Stderr = logOut
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP,
		HideWindow:    true,
	}
	if err := cmd.Start(); err != nil {
		logOut.Close()
		return fmt.Errorf("start transition share: %w", err)
	}
	pid := cmd.Process.Pid
	if err := writeFileAtomic(pidFile, []byte(strconv.Itoa(pid)+"\n"), 0600); err != nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		logOut.Close()
		return fmt.Errorf("write pid file: %w", err)
	}
	_ = cmd.Process.Release()
	return logOut.Close()
}

func runUpgradeFinalize(args []string) error {
	fs := flag.NewFlagSet("upgrade-finalize", flag.ContinueOnError)
	action := fs.String("action", "", "commit, rollback, cleanup, stop-pid or restart-service")
	oldPID := fs.Int("old-pid", 0, "old share PID")
	newPID := fs.Int("new-pid", 0, "new share PID")
	pid := fs.Int("pid", 0, "stop-pid: process ID to stop gracefully")
	pidFile := fs.String("pid-file", "", "new share PID file")
	target := fs.String("target", "", "installed executable path")
	backup := fs.String("backup", "", "old executable backup path")
	failed := fs.String("failed", "", "failed candidate path")
	path := fs.String("path", "", "cleanup: file to delete")
	cleanupDir := fs.String("cleanup-dir", "", "commit: optional upgrade staging directory to remove best-effort")
	serviceName := fs.String("service", "", "restart-service: Windows service name")
	expectedExe := fs.String("expected-exe", "", "stop-pid: optional expected executable path to guard against PID reuse")
	if err := fs.Parse(args); err != nil {
		return err
	}
	switch *action {
	case "cleanup":
		if *path == "" {
			return errors.New("path is required for cleanup")
		}
		return removeOrScheduleDelete(*path)
	case "stop-pid":
		if *pid <= 1 {
			return errors.New("pid is required for stop-pid")
		}
		return signalGracefulExitAndWait(*pid, gracefulExitDefaultTimeout, *expectedExe)
	case "restart-service":
		if strings.TrimSpace(*serviceName) == "" {
			return errors.New("service is required for restart-service")
		}
		return restartWindowsServiceAndCleanup(*serviceName, *target)
	case "commit":
		if *oldPID <= 1 || *backup == "" {
			return errors.New("old-pid and backup are required for commit")
		}
		if err := signalGracefulExitAndWait(*oldPID, gracefulExitDefaultTimeout, *backup, *target); err != nil {
			return fmt.Errorf("terminate old share: %w", err)
		}
		if err := removeWithRetry(*backup, 5*time.Second); err != nil {
			return fmt.Errorf("remove old executable backup: %w", err)
		}
		if dir := strings.TrimSpace(*cleanupDir); dir != "" && strings.HasPrefix(filepath.Base(filepath.Clean(dir)), ".remote-assist-upgrade-") {
			// best-effort 清理升级暂存目录中的候选二进制、code.json、home 等（new.log 若仍被新 share
			// 占用，会由新 share 接管标准锁后在 cleanupUpgradeStageDir 中解绑并删除整个目录）。
			_ = os.RemoveAll(dir)
		}
		return nil
	case "rollback":
		if *target == "" || *backup == "" || *failed == "" {
			return errors.New("target, backup and failed are required for rollback")
		}
		pid := *newPID
		if pid <= 1 && *pidFile != "" {
			if raw, err := os.ReadFile(*pidFile); err == nil {
				pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
			}
		}
		if pid > 1 && pid != *oldPID {
			_ = terminateProcessAndWait(pid)
		}
		if _, err := os.Stat(*backup); errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return fmt.Errorf("check old executable backup: %w", err)
		}
		_ = os.Remove(*failed)
		// 原路径可能是空的：stage 改名原 exe 后还没放入候选就被杀，或候选刚放上就被
		// Defender 隔离。此时没有东西要移开，直接把备份放回去；先 Rename 空路径只会报错，
		// 原文件就永远停在备份名上了。
		movedAside := false
		if _, err := os.Stat(*target); err == nil {
			if err := os.Rename(*target, *failed); err != nil {
				return fmt.Errorf("move failed candidate aside: %w", err)
			}
			movedAside = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("check failed candidate: %w", err)
		}
		if err := os.Rename(*backup, *target); err != nil {
			if movedAside {
				_ = os.Rename(*failed, *target)
			}
			return fmt.Errorf("restore old executable: %w", err)
		}
		_ = os.Remove(*failed)
		return nil
	default:
		return errors.New("action must be commit or rollback")
	}
}

func copyExecutableBeside(source, target string) (string, error) {
	in, err := os.Open(source)
	if err != nil {
		return "", fmt.Errorf("open candidate: %w", err)
	}
	defer in.Close()
	out, err := os.CreateTemp(filepath.Dir(target), ".remote-assist-new-*.exe")
	if err != nil {
		return "", fmt.Errorf("create candidate beside target: %w", err)
	}
	path := out.Name()
	ok := false
	defer func() {
		out.Close()
		if !ok {
			_ = os.Remove(path)
		}
	}()
	if _, err := io.Copy(out, in); err != nil {
		return "", fmt.Errorf("copy candidate beside target: %w", err)
	}
	if err := out.Sync(); err != nil {
		return "", fmt.Errorf("sync candidate: %w", err)
	}
	if err := out.Close(); err != nil {
		return "", err
	}
	ok = true
	return path, nil
}

func rollbackInstalledCandidate(target, backup string) error {
	if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Rename(backup, target)
}

func terminateProcessAndWait(pid int) error {
	return signalGracefulExitAndWait(pid, gracefulExitDefaultTimeout)
}

// removeOrScheduleDelete 删文件；删不掉（例如服务监管进程仍映射着旧 exe，运行中的映像
// 不能删除）就登记为重启后删除，避免备份永久残留。
//
// 服务模式升级时，SCM 主体进程在拉起子进程前就把可执行映像映射好了，旧 exe 在它退出
// 前一直占用；子进程是从同一路径重新拉起的，所以备份只能等整机重启后回收。
func removeOrScheduleDelete(path string) error {
	if err := removeWithRetry(path, 5*time.Second); err == nil {
		return nil
	} else if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := windows.MoveFileEx(windows.StringToUTF16Ptr(path), nil, windows.MOVEFILE_DELAY_UNTIL_REBOOT); err != nil {
		return fmt.Errorf("删除 %s 失败，登记重启后删除也失败: %w", path, err)
	}
	return nil
}

func removeWithRetry(path string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		if err := os.Remove(path); err == nil || errors.Is(err, os.ErrNotExist) {
			return nil
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			return lastErr
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func replaceEnv(env []string, key, value string) []string {
	prefix := strings.ToUpper(key) + "="
	out := make([]string, 0, len(env)+1)
	for _, item := range env {
		if !strings.HasPrefix(strings.ToUpper(item), prefix) {
			out = append(out, item)
		}
	}
	return append(out, key+"="+value)
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".upgrade-write-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}
