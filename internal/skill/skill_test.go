package skill

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRenderSubstitutesExe(t *testing.T) {
	exe := `C:\tools\remote.exe`
	out := Render(exe)
	if strings.Contains(out, "{exe}") || strings.Contains(out, "{exe_json}") {
		t.Fatal("Render 后不应残留占位符")
	}
	if !strings.Contains(out, `C:\tools\remote.exe`) {
		t.Fatal("正文应包含可执行文件原始路径")
	}
	// JSON 里 Windows 反斜杠要双写，否则贴进配置会解析失败。
	if !strings.Contains(out, `"command":"C:\\tools\\remote.exe"`) {
		t.Fatalf("MCP 配置片段的路径未按 JSON 转义:\n%s", out)
	}
	if !strings.HasPrefix(out, "---\nname: "+Name+"\n") {
		t.Fatal("SKILL.md 应以 front-matter 开头")
	}
}

func TestMCPConfigSnippetIsValidJSON(t *testing.T) {
	for _, exe := range []string{`C:\tools\remote.exe`, `/usr/local/bin/remote`, `/path with space/remote`} {
		var v struct {
			MCPServers map[string]struct {
				Command string   `json:"command"`
				Args    []string `json:"args"`
			} `json:"mcpServers"`
		}
		if err := json.Unmarshal([]byte(MCPConfigSnippet(exe)), &v); err != nil {
			t.Fatalf("exe=%q: %v", exe, err)
		}
		s := v.MCPServers["remote-assist"]
		if s.Command != exe || len(s.Args) != 2 || s.Args[0] != "help" || s.Args[1] != "--mcp-stdio" {
			t.Fatalf("片段内容不符: %+v", s)
		}
	}
}

func TestInstallStatusUninstallFlow(t *testing.T) {
	home := t.TempDir()
	exe := filepath.Join(home, "bin", "remote")

	if st, _ := Status(home, exe); st != NotInstalled {
		t.Fatalf("初始状态应为 NotInstalled，得到 %s", st)
	}
	paths, err := Install(home, exe)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("未写入 %s: %v", p, err)
		}
		if !strings.Contains(string(b), exe) {
			t.Fatalf("%s 内容缺少 exe 路径", p)
		}
	}
	if st, _ := Status(home, exe); st != Installed {
		t.Fatalf("安装后应为 Installed，得到 %s", st)
	}
	// 换了 exe 路径（升级/搬家）→ Outdated。
	if st, _ := Status(home, filepath.Join(home, "bin", "remote2")); st != Outdated {
		t.Fatalf("exe 变化后应为 Outdated，得到 %s", st)
	}
	// 只有一个文件 → Outdated。
	if err := os.Remove(paths[1]); err != nil {
		t.Fatal(err)
	}
	if st, _ := Status(home, exe); st != Outdated {
		t.Fatalf("缺一个文件应为 Outdated，得到 %s", st)
	}
	// 重新安装后再卸载：两个文件都删除。
	if _, err := Install(home, exe); err != nil {
		t.Fatal(err)
	}
	_, removed, err := Uninstall(home)
	if err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	if len(removed) != 2 {
		t.Fatalf("应删除 2 个文件，实际 %d", len(removed))
	}
	if st, _ := Status(home, exe); st != NotInstalled {
		t.Fatalf("卸载后应为 NotInstalled，得到 %s", st)
	}
	// 再次卸载不应报错（幂等）。
	if _, removed, err := Uninstall(home); err != nil || len(removed) != 0 {
		t.Fatalf("重复卸载应幂等: removed=%d err=%v", len(removed), err)
	}
	// 目录里还有别的文件时，卸载只删自己的 SKILL.md，不删整个目录。
	if _, err := Install(home, exe); err != nil {
		t.Fatal(err)
	}
	extra := filepath.Join(filepath.Dir(paths[0]), "notes.txt")
	if err := os.WriteFile(extra, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Uninstall(home); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(extra); err != nil {
		t.Fatalf("用户自己的文件不应被删除: %v", err)
	}
}
