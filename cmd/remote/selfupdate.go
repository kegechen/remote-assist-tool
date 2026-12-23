package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/remote-assist/tool/internal/selfupdate"
	"github.com/remote-assist/tool/internal/version"
)

const (
	// envCleanupOldPID / envCleanupOldPath 由自动升级旧进程通过环境传递给继任进程：
	// 继任进程启动后等待 oldPID 退出即当场删除旧 exe 备份，避免程序目录残留 .selfupdate-old-*。
	envCleanupOldPID  = "REMOTE_ASSIST_CLEANUP_OLD_PID"
	envCleanupOldPath = "REMOTE_ASSIST_CLEANUP_OLD_PATH"

	// selfUpdateServiceRestartExitCode 服务模式 share 自升级换完文件后的专用退出码：
	// Windows Session 0 服务宿主收到该退出码后，通过脱离助手执行完整服务重启并当场清理旧 exe，
	// 使宿主父进程与子进程一并升级到新版，彻底避免旧 exe 残留并登记重启删除。
	selfUpdateServiceRestartExitCode = 42
)

// newSelfUpdateRunner 按参数与运行形态构造自升级执行器；mode 为 off 时返回 nil。
//
// 三个端各自决定「空闲」与「切换」的含义：
//   - 服务 share：idle = share.Idle；auto 换完文件后调 onExit 退出，由服务监管重启到新版；
//   - 普通 share：idle = share.Idle；auto 换完文件后拉起继承原参数的继任者再退出，由继任者秒删旧文件；
//   - help：只暂存（apply 给出但不退出，stage 语义），MCP 模式下即便 auto 也不切换。
//
// serviceMode 决定暂存目录；要替换的目标路径在 apply 闭包里（switchApply）。
func newSelfUpdateRunner(mode selfupdate.Mode, serviceMode bool, isIdle func() bool, apply func(context.Context, selfupdate.Staged) error, onExit func()) *selfupdate.Runner {
	if mode == selfupdate.ModeOff {
		return nil
	}
	dir, err := selfupdate.EnsureDir(selfupdate.Dir(serviceMode))
	if err != nil {
		fmt.Fprintf(stderrLog(), "自升级暂存目录不可用，已关闭: %v\n", err)
		return nil
	}
	selfupdate.Cleanup(dir, version.Info())
	return selfupdate.New(selfupdate.Options{
		Mode:    mode,
		Current: version.Info(),
		Dir:     dir,
		Logf: func(format string, args ...any) {
			fmt.Fprintf(stderrLog(), "[自升级] "+format+"\n", args...)
		},
		IsIdle: isIdle,
		Apply:  apply,
		OnExit: onExit,
	})
}

// switchApply 是 share 的「换文件」，分两档：
//
//   - stage：只把候选装到 target，不退出。当前进程继续跑旧版，下次重启（服务重启、用户
//     重跑、机器重启）自然就是新版，用户无感。
//   - auto：装好之后把尚未删除的旧 exe 备份路径传给 beforeExit（拉起继任者并在旧进程退出后秒删），
//     再调 onExit 让位——服务 share 由服务监管重启到新版并当场清净旧备份。
func switchApply(mode selfupdate.Mode, target string, beforeExit func(backupPath string) error) func(context.Context, selfupdate.Staged) error {
	return func(ctx context.Context, cand selfupdate.Staged) error {
		if _, err := selfupdate.VerifyCandidate(ctx, cand.Path, cand.Version); err != nil {
			return err
		}
		backupPath, err := selfupdate.InstallSwappingWithBackup(cand.Path, target)
		if err != nil {
			return err
		}
		if mode != selfupdate.ModeAuto {
			selfupdate.RemoveStaged(filepath.Dir(cand.Path), cand.Version)
			return nil // stage：装好即完成，不退出
		}
		if beforeExit != nil {
			if err := beforeExit(backupPath); err != nil {
				// 文件已换成新版但没能拉起继任者：暂存候选保留，让 runner 下个空闲窗口
				// 重试整个「装 + 拉继任者」——先清暂存会让重试无东西可装。当前进程继续
				// 运行，期间自然重启也是新版。
				return fmt.Errorf("已换上新版本文件，但拉起继任进程失败: %w", err)
			}
		}
		// 让位已成定局才清暂存：每次启动重复安装同一份候选的问题由这里兜住，
		// 但绝不能在还可能重试的时候清。
		selfupdate.RemoveStaged(filepath.Dir(cand.Path), cand.Version)
		return selfupdate.ExitSentinel
	}
}

// selfUpdateTarget 返回当前可执行文件路径（用于替换）。取不到时返回空串。
func selfUpdateTarget() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if abs, err := filepath.Abs(exe); err == nil {
		return abs
	}
	return exe
}

var selfUpdateExitOnce sync.Once

// selfUpdateExit 是应用新版本后的退出动作：先抬起仍按住的键（绕过 defer），
// 再关掉日志文件，最后按指定退出码结束进程，让服务监管 / 继任者无缝接管并清理旧文件。
func selfUpdateExit(closeLog func(), code int) {
	selfUpdateExitOnce.Do(func() {
		releaseInputsOnExit()
		closeLog()
		os.Exit(code)
	})
}

// startPendingOldCleanup 在新进程启动后异步等待上一代旧进程退出并立即删除旧 exe 备份，
// 同时顺手清理同目录中历史遗留且已无进程占用的旧备份与旧 .selfupdate.lock 文件。
func startPendingOldCleanup(target string) {
	rawPID := strings.TrimSpace(os.Getenv(envCleanupOldPID))
	oldPath := strings.TrimSpace(os.Getenv(envCleanupOldPath))
	// 立即清除环境变量，避免被 share 的 exec 子进程继续继承。
	if rawPID != "" {
		_ = os.Unsetenv(envCleanupOldPID)
	}
	if oldPath != "" {
		_ = os.Unsetenv(envCleanupOldPath)
	}
	oldPID, _ := strconv.Atoi(rawPID)
	if oldPID <= 1 && oldPath == "" && target == "" {
		return
	}
	go func() {
		if oldPID > 1 {
			waitProcessExit(oldPID, 15*time.Second)
		}
		if oldPath != "" {
			_ = removeFileWithRetry(oldPath, 5*time.Second)
		}
		if target != "" {
			selfupdate.CleanupOldBackups(target)
		}
	}()
}
