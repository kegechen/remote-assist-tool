//go:build !windows

package main

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
)

// spawnShareSuccessor 在普通 share 自升级成功后拉起继承原参数的继任进程，再让当前进程退出。
//
// 继任者必须带 upgradeSuccessorFlag：本进程此刻仍持有实例锁，继任者要以「等 old 退出后
// 接管」的方式排队（见 BeginShareInstanceLockHandover），否则一启动就撞上「已有 share
// 正在运行」直接退出——新版本永远起不来。
//
// 继任者用 setsid 脱离控制终端：当前进程退出后它继续常驻，用户按 Ctrl+C 也不会连带终止它。
func spawnShareSuccessor(target string, oldPID int, oldBackup string) error {
	args := append([]string(nil), os.Args[1:]...)
	args = append(args, upgradeSuccessorFlag)
	cmd := exec.Command(target, args...)
	env := os.Environ()
	if oldPID > 1 && oldBackup != "" {
		env = append(env, envCleanupOldPID+"="+strconv.Itoa(oldPID), envCleanupOldPath+"="+oldBackup)
	}
	cmd.Env = env
	cmd.Stdin = nil
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
