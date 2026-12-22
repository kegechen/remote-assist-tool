package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// SandboxConfig share 启动时来自 CLI 的策略
type SandboxConfig struct {
	Root       string   // 文件操作限制在此子树内；空 = 不限制（见 ResolvePath 注释）
	AllowExec  []string // 若非空，argv[0] 必须在此列表（basename 比较）
	DenyExec   []string // argv[0] 命中即拒绝（basename 比较）
	UnsafeExec bool     // 关闭 exec 黑/白名单（启动时强制红色横幅 + 倒计时确认）；不影响 Root
}

// Sandbox 封装路径/exec 决策
type Sandbox struct {
	cfg        SandboxConfig
	root       string // EvalSymlinks 后的绝对 root
	restricted bool   // 用户显式传了 Root；与 root=="" 区分开以便解析失败时 fail closed
}

// NewSandbox 注意：root 若指定，构造时已 EvalSymlinks + Abs；运行时短路 stale root 重算无意义
func NewSandbox(cfg SandboxConfig) *Sandbox {
	sb := &Sandbox{cfg: cfg}
	if cfg.Root != "" {
		sb.restricted = true
		if abs, err := filepath.Abs(cfg.Root); err == nil {
			if eval, err := filepath.EvalSymlinks(abs); err == nil {
				sb.root = eval
			} else {
				sb.root = abs
			}
		}
	}
	return sb
}

// TempDir 返回文件工具（read_file / tail_log）读得到的临时目录：配了 --root 时落在 root
// 下的子目录，否则用系统临时目录。exec detach 的日志写在这里，Agent 才能用 tail_log 读回。
func (s *Sandbox) TempDir() string {
	if s != nil && s.restricted && s.root != "" {
		d := filepath.Join(s.root, ".remote-assist-tmp")
		// 先检查 .remote-assist-tmp 自身是否为符号链接，避免 MkdirAll 经 symlink 操作外部目录。
		if fi, lerr := os.Lstat(d); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
			return os.TempDir()
		}
		if err := os.MkdirAll(d, 0o700); err == nil {
			// 防止祖先或目标路径经由符号链接越界写入 --root 外部。
			if resolved, rerr := s.ResolvePath(d); rerr == nil {
				return resolved
			}
		}
	}
	return os.TempDir()
}

// ResolvePath 校验并返回规范化路径；不存在的目标走父目录解析（write 路径）。
//
// 未配置 Root 时不做任何限制：share 是本机用户主动发起、凭协助码授权的，信任边界
// 是“协助码交给谁”，不是这里。Root 只是可选的防手滑护栏，不是安全边界——exec 不走
// 本函数（见 CheckExec），一句 `sh -c 'cp /etc/passwd <root>/'` 即可绕过。需要真隔离
// 请在进程外面套（容器 / 专用低权限账号）。
func (s *Sandbox) ResolvePath(p string) (string, error) {
	if !s.restricted {
		abs, err := filepath.Abs(p)
		return abs, err
	}
	if s.root == "" {
		return "", fmt.Errorf("path_outside_root: --root %q could not be resolved", s.cfg.Root)
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	cleaned := filepath.Clean(abs)
	// 逐级向上回溯首个已存在祖先做 EvalSymlinks 再拼回未创建的后缀，同时展开指向
	// 尚未创建目标的悬空符号链接（dangling symlink），防止 write_file 沿悬空链接穿透 --root。
	resolved, err := evalDeepestExistingSymlink(cleaned)
	if err != nil {
		return "", fmt.Errorf("path_outside_root: %s (%w)", p, err)
	}
	rel, err := filepath.Rel(s.root, resolved)
	// 只有 ".." 本身和 "../" 开头才是越界。裸用 HasPrefix(rel, "..") 会把 root 内以两点
	// 开头的合法条目（如 <root>/..data/cfg.txt，k8s ConfigMap 挂载就长这样）误判为越权，
	// 报出的还是 path_outside_root，排查时极具误导性。
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path_outside_root: %s", p)
	}
	return resolved, nil
}

const maxSymlinkHops = 40

func evalDeepestExistingSymlink(cleaned string) (string, error) {
	path := cleaned
	for hops := 0; hops < maxSymlinkHops; hops++ {
		cur := path
		var tail []string
		expanded := false
		for {
			if eval, err := filepath.EvalSymlinks(cur); err == nil {
				parts := make([]string, 0, 1+len(tail))
				parts = append(parts, eval)
				for i := len(tail) - 1; i >= 0; i-- {
					parts = append(parts, tail[i])
				}
				return filepath.Join(parts...), nil
			}
			// 识别悬空符号链接（目标尚不存在导致 EvalSymlinks 报 ENOENT，但 Lstat 自身存在且为 Symlink）：
			// 读出其目标拼回 tail 后继续展开，确保写入操作不会沿悬空链接逃出 --root。
			if fi, lerr := os.Lstat(cur); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
				target, rerr := os.Readlink(cur)
				if rerr != nil {
					return "", rerr
				}
				if !filepath.IsAbs(target) {
					target = filepath.Join(filepath.Dir(cur), target)
				}
				parts := make([]string, 0, 1+len(tail))
				parts = append(parts, target)
				for i := len(tail) - 1; i >= 0; i-- {
					parts = append(parts, tail[i])
				}
				path = filepath.Clean(filepath.Join(parts...))
				expanded = true
				break
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				return path, nil
			}
			tail = append(tail, filepath.Base(cur))
			cur = parent
		}
		if !expanded {
			return path, nil
		}
	}
	return "", fmt.Errorf("too many symlink hops")
}

// execName 归一化 argv[0] 与配置项，用于名单比较：取 basename，Windows 上再转小写并剥掉
// 可执行扩展名。Windows 是本项目的主平台（GUI、服务托管、--elevate 都是 Windows 专属），
// 而在那里文件名大小写不敏感、且 `git` 与 `git.exe` 指同一个程序——不归一化的话护栏是
// 双向失效的：deny 列表里的 "shutdown" 拦不住 `shutdown.exe`/`SHUTDOWN.EXE`，allow 列表里的
// "git" 又会把 AI 按 Windows 习惯发来的 `git.exe` 误拒。Unix 上大小写与扩展名都有意义，
// 保持原样比较。
func execName(s string) string {
	name := filepath.Base(s)
	if runtime.GOOS != "windows" {
		return name
	}
	name = strings.ToLower(name)
	switch ext := filepath.Ext(name); ext {
	case ".exe", ".bat", ".cmd", ".com":
		return strings.TrimSuffix(name, ext)
	}
	return name
}

// CheckExec argv[0] 的 basename 比较。注意这是防手滑的护栏而非安全边界：basename 过滤
// 拦不住 `sh -c 'rm ...'` / `python -c ...` 这类等价写法。
func (s *Sandbox) CheckExec(argv []string) error {
	if s.cfg.UnsafeExec {
		return nil
	}
	if len(argv) == 0 {
		return fmt.Errorf("exec_denied: empty argv")
	}
	name := execName(argv[0])
	for _, d := range s.cfg.DenyExec {
		if execName(d) == name {
			return fmt.Errorf("exec_denied: %s in deny list", name)
		}
	}
	if len(s.cfg.AllowExec) > 0 {
		for _, a := range s.cfg.AllowExec {
			if execName(a) == name {
				return nil
			}
		}
		return fmt.Errorf("exec_denied: %s not in allow list", name)
	}
	return nil
}
