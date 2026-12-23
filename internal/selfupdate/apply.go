package selfupdate

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// ExitSentinel 是服务 / 继任进程在成功让位后返回的错误值：调用方捕获它后以 0 退出，
// 让 SCM / systemd 按「正常退出」处理并重新拉起服务（Restart=always）。
var ExitSentinel = errors.New("selfupdate: restart to apply new version")

// Installer 把候选二进制替换到 target 路径（临时文件 + rename，同卷原子）。
// 调用方负责先确认 target 可以被换掉（运行中的 exe 需要先改名，见 InstallSwapping）。
func Installer(candidate, target string) error {
	in, err := os.Open(candidate)
	if err != nil {
		return fmt.Errorf("打开候选失败: %w", err)
	}
	defer in.Close()

	mode := os.FileMode(0o755)
	if st, err := os.Stat(target); err == nil {
		mode = st.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".remote-assist-replace-*")
	if err != nil {
		return fmt.Errorf("创建替换文件失败: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		_ = tmp.Close()
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.ReadFrom(in); err != nil {
		return fmt.Errorf("写入替换文件失败: %w", err)
	}
	if err := tmp.Chmod(mode); err != nil && runtime.GOOS != "windows" {
		return fmt.Errorf("设置执行权限失败: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("同步替换文件失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return fmt.Errorf("替换可执行文件失败: %w", err)
	}
	cleanup = false
	return nil
}

// InstallSwapping 把 candidate 换成 target：先把正在运行的 target 改名（Windows 允许改名
// 运行中的 exe，不允许覆盖），再把候选放到 target。失败时把备份改回。
//
// 跨进程互斥：服务 share 与同一用户手工 share 可能指向同一个可执行文件，两个进程
// 同时替换会让备份互相覆盖、回滚找不到源（最坏 target 上没有 exe，服务永远起不来）。
// 整个过程持 <target>.selfupdate.lock 排它锁，后来者排队等待。
//
// 备份名带进程号与时间戳：运行中的旧文件在 Windows 上删不掉，固定名字会让下一次升级
// 因为「备份已存在」而永远失败。清理早前的备份只动本进程留下的或停更超过 backupStale
// 的——别的进程刚 rename 好的备份可能正是它回滚的救命文件。
//
// 任何一步失败都恢复原文件，保证「要么换成功、要么还是旧版本」。
const backupStale = time.Hour

func InstallSwapping(candidate, target string) error {
	_, err := InstallSwappingWithBackup(candidate, target)
	return err
}

// InstallSwappingWithBackup 同 InstallSwapping，但返回尚未删除的旧版本备份路径：
// 若旧文件已当场删除（如 Unix 或未被运行中进程占用），backupPath 为空串；
// 若 Windows 上因当前进程自身映射而暂无法删除，则把 backupPath 交回调用方，
// 供继任进程在旧进程退出后立即秒删，避免残留在程序目录中。
func InstallSwappingWithBackup(candidate, target string) (string, error) {
	lock, err := lockTarget(target)
	if err != nil {
		return "", err
	}
	defer lock.Close()

	removeStaleBackups(target)
	backup := fmt.Sprintf("%s.selfupdate-old-%d-%d", target, os.Getpid(), time.Now().UnixNano())
	renamedOld := false
	if _, err := os.Stat(target); err == nil {
		if err := os.Rename(target, backup); err != nil {
			return "", fmt.Errorf("备份旧版本失败: %w", err)
		}
		renamedOld = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("检查旧版本失败: %w", err)
	}
	if err := Installer(candidate, target); err != nil {
		if renamedOld {
			_ = os.Remove(target)
			_ = os.Rename(backup, target)
		}
		return "", err
	}
	if !renamedOld {
		return "", nil
	}
	// 旧文件可能仍被运行中的进程映射（Windows），删不掉时返回路径交给继任者秒删。
	if err := os.Remove(backup); err != nil && !errors.Is(err, os.ErrNotExist) {
		return backup, nil
	}
	return "", nil
}

// CleanupOldBackups 在持跨进程替换锁的前提下清理 target 同目录中已无进程占用的旧备份与历史
// 残留锁文件，返回未能删除的旧备份数量。
//
// 安全边界：
//   - 对 `*.selfupdate-old-*`（受 targetLock 保护）：持锁期间没有任何并发 selfupdate 处于回滚
//     临界区，且 Windows 活进程映射的文件会被 OS 拒绝删除，可直接尝试清理。
//   - 对 WebUI 升级事务生成的 `*.old-*` / `*.failed-*`（WebUI 事务跨重启、不持有 targetLock）：
//     仅清理修改时间已超过 backupStale（1 小时）的历史遗留，绝不抢删进行中 WebUI 升级用于回滚
//     的救命备份。
//   - 使用 os.ReadDir + 精确前缀匹配（不用 filepath.Glob），免疫路径含 `[` / `]` 等元字符。
func CleanupOldBackups(target string) int {
	if target == "" {
		return 0
	}
	dir := filepath.Dir(target)
	base := filepath.Base(target)
	selfOldPrefix := base + ".selfupdate-old-"
	webOldPrefix := base + ".old-"
	webFailedPrefix := base + ".failed-"
	legacyLockName := base + ".selfupdate.lock"

	// 快速无锁预检：若目录里根本没有任何待清理文件，直接返回，避免无谓创建/获取跨进程锁。
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	hasCandidate := false
	for _, e := range entries {
		name := e.Name()
		if name == legacyLockName ||
			strings.HasPrefix(name, selfOldPrefix) ||
			strings.HasPrefix(name, webOldPrefix) ||
			strings.HasPrefix(name, webFailedPrefix) {
			hasCandidate = true
			break
		}
	}
	if !hasCandidate {
		return 0
	}

	lock, err := lockTarget(target)
	if err != nil {
		return 0
	}
	defer lock.Close()

	entries, err = os.ReadDir(dir)
	if err != nil {
		return 0
	}
	remaining := 0
	for _, e := range entries {
		name := e.Name()
		full := filepath.Join(dir, name)
		switch {
		case name == legacyLockName:
			_ = os.Remove(full)
		case strings.HasPrefix(name, selfOldPrefix):
			if rerr := os.Remove(full); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				remaining++
			}
		case strings.HasPrefix(name, webOldPrefix), strings.HasPrefix(name, webFailedPrefix):
			fi, serr := os.Stat(full)
			if serr != nil || time.Since(fi.ModTime()) < backupStale {
				continue
			}
			if rerr := os.Remove(full); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				remaining++
			}
		}
	}
	return remaining
}

// removeStaleBackups 清理同目录下早前升级留下的备份文件。只删两种：本进程自己留下的，
// 以及修改时间超过 backupStale 的（进程早已退出的残留）。别的进程刚建的备份不动。
func removeStaleBackups(target string) {
	dir := filepath.Dir(target)
	base := filepath.Base(target)
	prefix := base + ".selfupdate-old-"
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	mine := fmt.Sprintf("%s%d-", prefix, os.Getpid())
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		full := filepath.Join(dir, name)
		if !strings.HasPrefix(name, mine) {
			if fi, serr := os.Stat(full); serr != nil || time.Since(fi.ModTime()) < backupStale {
				continue
			}
		}
		_ = os.Remove(full)
	}
}

// VerifyCandidate 自检候选：Unix 上执行 --version 并比对输出；Windows 上只读 PE 头确认
// 可执行（不首次执行，降低杀软在扫描时隔离候选的概率），返回空版本串表示「未执行」。
// wantVersion 非空且 Unix 自检输出不包含它时报错，防止 contentType 与版本不符的产物。
func VerifyCandidate(ctx context.Context, candidate, wantVersion string) (string, error) {
	if runtime.GOOS == "windows" {
		if err := verifyPE(candidate); err != nil {
			return "", err
		}
		return "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, candidate, "--version").Output()
	if err != nil {
		return "", fmt.Errorf("候选二进制无法运行: %w", err)
	}
	got := strings.TrimSpace(string(out))
	// 归一化后再比对：relay 公告的版本号可能带 v 前缀而产物输出不带（或反之），
	// 裸 Contains 会把好产物误判成自检失败。
	if wantVersion != "" && !strings.Contains(normalizeVersionOutput(got), normalizeVersionOutput(wantVersion)) {
		return "", fmt.Errorf("候选自检版本不符：期望 %s，实际 %s", wantVersion, got)
	}
	return got, nil
}

// normalizeVersionOutput 去掉空白与常见的 v 前缀，只留版本数字便于比对。
func normalizeVersionOutput(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "v")
	s = strings.TrimPrefix(s, "V")
	return s
}

// verifyPE 读候选的 PE 头，确认是本机架构的 Windows 可执行文件；不执行它。
func verifyPE(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	header := make([]byte, 64)
	if _, err := f.ReadAt(header, 0); err != nil {
		return fmt.Errorf("读取 PE 头失败: %w", err)
	}
	if string(header[:2]) != "MZ" {
		return errors.New("候选不是 Windows 可执行文件")
	}
	peOffset := int64(binary.LittleEndian.Uint32(header[0x3c:]))
	if peOffset < 0x40 || peOffset > 64<<20 {
		return errors.New("候选的 PE 头偏移非法")
	}
	sig := make([]byte, 6) // "PE\0\0" + Machine
	if _, err := f.ReadAt(sig, peOffset); err != nil {
		return fmt.Errorf("读取 PE 签名失败: %w", err)
	}
	if string(sig[:4]) != "PE\x00\x00" {
		return errors.New("候选的 PE 签名非法")
	}
	machine := binary.LittleEndian.Uint16(sig[4:6])
	want, ok := peMachine[runtime.GOARCH]
	if !ok {
		return nil // 未知架构不做判断，交给运行测试暴露
	}
	if machine != want {
		return fmt.Errorf("候选架构不符：文件是 0x%04x，本机 %s 需要 0x%04x", machine, runtime.GOARCH, want)
	}
	return nil
}

// peMachine 是 Go 架构到 PE Machine 字段的映射。
var peMachine = map[string]uint16{
	"386":   0x014c,
	"amd64": 0x8664,
	"arm":   0x01c4,
	"arm64": 0xaa64,
}
