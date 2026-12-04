package selfupdate

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/remote-assist/tool/internal/update"
)

// 暂存布局：所有候选二进制与元数据都放在同一个目录里，文件名带版本号，
// 启动时清理低于当前版本的残留。目录选择见 Dir。
const (
	candidatePrefix = "remote-assist-new-"
	metaSuffix      = ".json"
	partSuffix      = ".part"
	failedPrefix    = ".failed-"
)

// stagedMeta 是与候选二进制同名的元数据文件内容（candidate.json）。
type stagedMeta struct {
	Version  string    `json:"version"`
	SHA256   string    `json:"sha256"`
	StagedAt time.Time `json:"staged_at"`
}

// Dir 返回暂存目录。按运行用户与平台选择可写且可执行的位置：
//
//   - Windows 服务（LocalSystem）：%ProgramData%\RemoteAssist\updates
//   - Windows 普通用户：%LOCALAPPDATA%\RemoteAssist\updates，取不到时用 %TEMP%
//   - Unix 普通用户：$XDG_STATE_HOME/remote-assist/updates，否则 ~/.local/state/remote-assist/updates，
//     再取不到时 ~/.cache/remote-assist/updates
//   - Unix 服务（systemd）：同上但结尾是 updates-service。服务 share 与同一用户手工
//     启动的 share 是设计允许的并存用法（两者实例锁已刻意分开）；它们可能指向同一个
//     安装路径，共用暂存目录会让双方的清理动作互删对方的下载残片，因此服务侧单独分目录。
//
// 目录本身不在这里创建（见 EnsureDir）；调用方应在下载前创建并确认可写。
func Dir(service bool) string {
	suffix := "updates"
	if service {
		suffix = "updates-service"
	}
	switch runtime.GOOS {
	case "windows":
		if service {
			base := strings.TrimSpace(os.Getenv("ProgramData"))
			if base == "" {
				base = `C:\ProgramData`
			}
			return filepath.Join(base, "RemoteAssist", "updates")
		}
		if base := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); base != "" {
			return filepath.Join(base, "RemoteAssist", "updates")
		}
		if base := strings.TrimSpace(os.Getenv("TEMP")); base != "" {
			return filepath.Join(base, "RemoteAssist", "updates")
		}
		return filepath.Join(os.TempDir(), "RemoteAssist", "updates")
	default:
		if base := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); base != "" {
			return filepath.Join(base, "remote-assist", suffix)
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, ".local", "state", "remote-assist", suffix)
		}
		if base := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME")); base != "" {
			return filepath.Join(base, "remote-assist", suffix)
		}
		return filepath.Join(os.TempDir(), "remote-assist-"+suffix)
	}
}

// CandidateName 是候选二进制在暂存目录里的文件名（带版本号，便于清理与识别）。
func CandidateName(version string) string {
	name := candidatePrefix + sanitizeVersion(version)
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return name
}

// sanitizeVersion 只保留版本号里安全的字符，防止用 relay 下发的版本号拼路径。
func sanitizeVersion(version string) string {
	var b strings.Builder
	for _, r := range version {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z',
			r == '.', r == '-', r == '_', r == '+':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" {
		out = "unknown"
	}
	return out
}

var candidateVersionRE = regexp.MustCompile(`^` + regexp.QuoteMeta(candidatePrefix) + `(.+?)(?:\.exe)?$`)

// EnsureDir 创建暂存目录并确认可写（写一个临时探针文件再删掉）。dir 为空时用 Dir(false)。
func EnsureDir(dir string) (string, error) {
	if dir == "" {
		dir = Dir(false)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("创建自升级暂存目录失败: %w", err)
	}
	probe, err := os.CreateTemp(dir, ".probe-*")
	if err != nil {
		return "", fmt.Errorf("暂存目录不可写: %w", err)
	}
	name := probe.Name()
	_ = probe.Close()
	_ = os.Remove(name)
	return dir, nil
}

// PartPath 是下载中的临时文件路径。文件名带进程号：服务 share 与同一用户手工 share
// 并存时（设计允许，见 Dir）可能同时下载同一版本，不带 pid 会让后启动一方的清理动作
// 删掉对方正在写的残片。
func PartPath(dir, version string) string {
	return filepath.Join(dir, CandidateName(version)+partSuffix+"-"+strconv.Itoa(os.Getpid()))
}

// CandidatePath 是校验通过的候选二进制路径。
func CandidatePath(dir, version string) string {
	return filepath.Join(dir, CandidateName(version))
}

// MetaPath 是与候选同名的元数据路径。
func MetaPath(dir, version string) string {
	return filepath.Join(dir, CandidateName(version)+metaSuffix)
}

// WriteMeta 原子写入候选元数据（先写 .tmp 再 rename）。
func WriteMeta(dir, version string, meta stagedMeta) error {
	data, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	path := MetaPath(dir, version)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ReadMeta 读取候选元数据；不存在或损坏时返回 ok=false。
func ReadMeta(dir, version string) (stagedMeta, bool) {
	data, err := os.ReadFile(MetaPath(dir, version))
	if err != nil {
		return stagedMeta{}, false
	}
	var meta stagedMeta
	if json.Unmarshal(data, &meta) != nil {
		return stagedMeta{}, false
	}
	if meta.Version == "" {
		return stagedMeta{}, false
	}
	return meta, true
}

// Staged 是启动时找到的待切换候选。
type Staged struct {
	Path    string
	Version string
	SHA256  string
}

// FindStaged 在 dir 里找版本高于 current、带有效元数据、且二进制确实存在的候选。
// 多个候选时取版本最高的那个。dir 不存在时返回 ok=false。
func FindStaged(dir, current string) (Staged, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return Staged{}, false
	}
	var best Staged
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), candidatePrefix) || !strings.HasSuffix(e.Name(), metaSuffix) {
			continue
		}
		ver := versionFromCandidate(strings.TrimSuffix(e.Name(), metaSuffix))
		if ver == "" || !update.Newer(ver, current) {
			continue
		}
		meta, ok := ReadMeta(dir, ver)
		if !ok || NormalizeSHA256(meta.SHA256) == "" {
			continue
		}
		path := CandidatePath(dir, ver)
		if _, err := os.Stat(path); err != nil {
			continue
		}
		if best.Version == "" || update.Newer(ver, best.Version) {
			best = Staged{Path: path, Version: ver, SHA256: meta.SHA256}
		}
	}
	return best, best.Version != ""
}

// Cleanup 删除暂存目录里不高于当前版本的候选、下载中的 .part 与失败残留。
// 只删自己命名规则内的文件，绝不动目录里其他东西；best-effort，不返回错误。
func Cleanup(dir, current string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		switch {
		case strings.Contains(name, partSuffix+"-") || strings.HasSuffix(name, partSuffix):
			// 下载残片（新名带进程号，旧名不带）。清理只看修改时间：对方进程活着时残片
			// 一直在写（mtime 新鲜），不会误删；进程死掉留下的残片超过一天才清。
			if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > 24*time.Hour {
				_ = os.Remove(filepath.Join(dir, name))
			}
		case strings.HasPrefix(name, failedPrefix):
			_ = os.Remove(filepath.Join(dir, name))
		case strings.HasPrefix(name, candidatePrefix):
			ver := versionFromCandidate(strings.TrimSuffix(name, metaSuffix))
			if ver == "" {
				continue
			}
			if !update.Newer(ver, current) {
				_ = os.Remove(filepath.Join(dir, name))
			}
		}
	}
}

// RemoveStaged 删除某个版本已安装完成的候选与元数据（best-effort）。
// 装成功后必须清掉，否则每次启动都会把同一份候选再装一遍。
func RemoveStaged(dir, version string) {
	_ = os.Remove(CandidatePath(dir, version))
	_ = os.Remove(MetaPath(dir, version))
}

// versionFromCandidate 从候选文件名（去掉 .json 后缀后）反推版本串；不是候选文件名时返回空串。
func versionFromCandidate(name string) string {
	m := candidateVersionRE.FindStringSubmatch(name)
	if m == nil {
		return ""
	}
	return m[1]
}
