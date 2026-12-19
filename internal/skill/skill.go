// Package skill 负责把给 AI Agent 看的 SKILL.md 安装到本机常见 Agent 的 skills 目录
// （Claude Code 的 ~/.claude/skills、Codex 的 ~/.agents/skills）。
//
// 与 remote-control 的 term/skill.rs 对应：装了 MCP server 之后 Agent 还需要一份「什么时候
// 用、怎么用、结果能证明什么」的说明书，否则模型会拿坐标点击硬猜界面、或把回执当结果。
// SKILL.md 里写的是本机可执行文件路径，所以内容随路径变化；Status 据此判断要不要更新。
package skill

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Name 是安装目录名，也是 SKILL.md front-matter 的 name。
const Name = "remote-assist-debug"

// State 描述某个 home 下 SKILL.md 的安装状态。
type State string

const (
	NotInstalled State = "not_installed"
	Installed    State = "installed"
	// Outdated 任一目标文件缺失或内容与本机 exe 路径渲染出的版本不一致（升级/换路径后）。
	Outdated State = "outdated"
)

// skillBody 是 SKILL.md 正文；{exe} 为可执行文件的原始路径，{exe_json} 为 JSON 字符串内的
// 转义形式（Windows 反斜杠在 JSON 里要双写）。两处都替换，安装后不再依赖占位符。
const skillBody = `---
name: remote-assist-debug
description: Control another computer through the user's remote-assist MCP server ("remote-assist"): run commands, read/write files, open a real terminal, and view/control the desktop of the machine whose assist code the user gives you. Use when the user asks you to inspect, debug or fix something on another computer, or pastes a remote-assist assist code.
---

# Remote Assist (remote-assist)

The remote-assist MCP server is started by ` + "`{exe} help --mcp-stdio`" + `. One session is bound
to one "share" machine — the remote computer whose assist code the user gave you.

## 1. Connect first

- Call ` + "`connect`" + ` with ` + "`{\"code\":\"ABCD-EFGHJKMN\"}`" + ` (copy the code verbatim from the share
  side). Pass ` + "`server`" + ` only when the user also gave a relay address (host:port).
- The code is short-lived (default 30 minutes) and belongs to that share process. If the
  tunnel drops or the code expires, ask the user to restart ` + "`share`" + ` and give you the
  new code, then call ` + "`connect`" + ` again — the MCP server itself does not need restarting.
- After connecting, check ` + "`peer_host`" + ` in the result matches the machine the user named.

## 2. Tools

- **Shell / processes**: ` + "`exec`" + ` runs an argv list with **no shell** — pipes, redirects,
  ` + "`pwd`/`ls`/`cd`/`dir`" + ` need an explicit wrapper (` + "`[\"powershell\",\"-NoProfile\",\"-Command\",\"...\"]`" + `
  on Windows, ` + "`[\"sh\",\"-c\",\"...\"]`" + ` on Unix). ` + "`detach:true`" + ` starts a long build/server in the
  background and returns ` + "`pid`" + ` + ` + "`log_path`" + ` at once; read the log with ` + "`tail_log`" + `
  and stop it with ` + "`process_kill`" + `. ` + "`process_list`" + ` / ` + "`tail_log`" + ` for inspection.
- **Files**: ` + "`read_file`" + `, ` + "`write_file`" + `, ` + "`list_dir`" + `, ` + "`stat`" + `, ` + "`glob`" + `, ` + "`grep`" + `,
  ` + "`upload_file`" + `, ` + "`download_file`" + ` (512 KiB chunks, resumable with ` + "`offset`" + `).
- **Interactive terminal**: ` + "`pty_open`" + ` / ` + "`pty_write`" + ` / ` + "`pty_resize`" + ` / ` + "`pty_close`" + `
  (available only when the share side was started with ` + "`--allow-pty`" + `).
- **Desktop** (only when the share side was started with ` + "`--enable-desktop`" + `):
  ` + "`screen_capture`" + `, ` + "`input`" + `, ` + "`list_windows`" + `, ` + "`focus_window`" + `.

## 3. Desktop workflow

1. ` + "`list_windows`" + ` to find the window, then ` + "`screen_capture`" + ` with ` + "`window`" + ` (that id) or
   ` + "`region`" + ` (normalized x/y/w/h in 0..1). Cropping beats scaling down a 4K screen: text stays
   readable and the payload is smaller. ` + "`screen_capture`" + ` echoes the applied ` + "`region`" + `.
2. Pass that same ` + "`region`" + ` to ` + "`input`" + ` when clicking inside the cropped picture: x/y are
   then 0..1 **relative to the region**, not the whole screen. Without ` + "`region`" + `, x/y are
   0..1 relative to the chosen display. ` + "`click`" + ` means move + down + up in one event.
3. Prefer one ` + "`{\"type\":\"text\",\"text\":\"...\"}`" + ` event over many key events; long,
   multi-line or non-ASCII text is pasted via the clipboard on Windows (the previous
   clipboard is restored). Use ` + "`key_down`" + ` / ` + "`key_up`" + ` for shortcuts (` + "`{\"key\":\"Control\"}`" + ` + ` + "`\"c\"`" + `).
4. ` + "`list_windows`" + ` results may carry ` + "`env: \"locked\"`" + ` or ` + "`\"headless\"`" + `, and a failed
   ` + "`screen_capture`" + ` error may carry ` + "`env=locked|headless`" + `. That means there is no usable
   interactive desktop right now: stop retrying the desktop and use ` + "`exec`" + ` instead.
5. Elevated / UAC windows cannot be controlled from a non-elevated share.

## 4. Receipts and safety

- Every tool description ends with a **Receipt** line saying what the result proves:
  ` + "`input`" + ` only proves the events were injected (verify with ` + "`screen_capture`" + `);
  ` + "`exec`" + ` exit_code proves the process exit, not the outcome; ` + "`write_file`" + ` proves the bytes
  were written (verify with ` + "`read_file`" + `).
- ` + "`exec`" + ` output is capped at 32 KiB per stream by default, keeping head and tail
  (` + "`stdout_truncated`" + ` / ` + "`stderr_truncated`" + `); raise ` + "`max_output_bytes`" + ` when the middle matters.
- Ask the user before destructive or surprising actions (killing processes, deleting or
  overwriting files, rebooting, changing network/proxy settings) unless they already asked
  for that exact action.
- Respect the share-side guardrails: ` + "`exec_denied`" + ` from ` + "`--deny-exec`" + ` / ` + "`--allow-exec`" + `
  is intentional — do not try to work around it. ` + "`--root`" + ` confines the file tools, not ` + "`exec`" + `.
- Never copy credentials or unrelated private files off the remote machine.

## 5. MCP entry (if the user has not configured it yet)

` + "`{exe} skill install`" + ` wrote this file. Register the server once with:

` + "```json" + `
{"mcpServers":{"remote-assist":{"command":{exe_json},"args":["help","--mcp-stdio"]}}}
` + "```" + `
`

// Render 返回替换了可执行文件路径的 SKILL.md 内容。
func Render(exe string) string {
	exeJSON, _ := jsonString(exe)
	r := strings.NewReplacer("{exe_json}", exeJSON, "{exe}", exe)
	return r.Replace(skillBody)
}

// jsonString 返回 s 的 JSON 字符串字面量（含双引号）。
func jsonString(s string) (string, error) {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				b.WriteString(fmt.Sprintf(`\u%04x`, r))
				continue
			}
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String(), nil
}

// Paths 返回两个目标 SKILL.md 路径：Claude Code（~/.claude/skills/<name>）与
// Codex（~/.agents/skills/<name>）。
func Paths(home string) [2]string {
	return [2]string{
		filepath.Join(home, ".claude", "skills", Name, "SKILL.md"),
		filepath.Join(home, ".agents", "skills", Name, "SKILL.md"),
	}
}

// Status 判断安装状态：两个文件都在且内容与当前 exe 渲染结果一致才算 Installed。
func Status(home, exe string) (State, [2]string) {
	paths := Paths(home)
	want := Render(exe)
	present, match := 0, 0
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		present++
		if string(b) == want {
			match++
		}
	}
	switch {
	case present == 0:
		return NotInstalled, paths
	case present == len(paths) && match == len(paths):
		return Installed, paths
	default:
		return Outdated, paths
	}
}

// Install 写入两个目标路径（目录不存在时创建），返回写入的文件路径。
func Install(home, exe string) ([2]string, error) {
	paths := Paths(home)
	content := Render(exe)
	for _, p := range paths {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return paths, fmt.Errorf("create %s: %w", filepath.Dir(p), err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			return paths, fmt.Errorf("write %s: %w", p, err)
		}
	}
	return paths, nil
}

// Uninstall 删除两个 SKILL.md（只删自己写的文件和空目录；返回实际删除的路径）。
func Uninstall(home string) ([2]string, []string, error) {
	paths := Paths(home)
	var removed []string
	var errs []error
	for _, p := range paths {
		if err := os.Remove(p); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("remove %s: %w", p, err))
			}
			continue
		}
		removed = append(removed, p)
		// 目录里若还有用户自己放的文件，Remove 会失败——忽略，只清理空目录。
		_ = os.Remove(filepath.Dir(p))
	}
	return paths, removed, errors.Join(errs...)
}

// MCPConfigSnippet 返回可直接粘进 Claude Code / Codex 配置的 JSON 片段。
func MCPConfigSnippet(exe string) string {
	exeJSON, _ := jsonString(exe)
	return `{"mcpServers":{"remote-assist":{"command":` + exeJSON + `,"args":["help","--mcp-stdio"]}}}`
}
