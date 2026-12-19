package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/remote-assist/tool/internal/skill"
)

// runSkill 安装 / 查看 / 卸载给 AI Agent 的 SKILL.md 说明书（Claude Code 与 Codex 各一份）。
// 与 MCP server（help --mcp-stdio）配合：MCP 给工具，SKILL.md 告诉模型怎么用、回执能证明什么。
func runSkill(args []string) {
	usage := func() {
		fmt.Fprintf(os.Stderr, "Usage: %s skill <install|status|uninstall>\n", os.Args[0])
	}
	if len(args) == 0 {
		usage()
		os.Exit(2)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "skill: cannot determine home directory:", err)
		os.Exit(1)
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "skill: cannot determine executable path:", err)
		os.Exit(1)
	}
	if abs, err := filepath.Abs(exe); err == nil {
		exe = abs
	}
	switch args[0] {
	case "install":
		paths, err := skill.Install(home, exe)
		if err != nil {
			fmt.Fprintln(os.Stderr, "skill:", err)
			os.Exit(1)
		}
		fmt.Printf("已安装 SKILL.md：\n  %s\n  %s\n", paths[0], paths[1])
		fmt.Printf("\nMCP 配置片段（尚未配置时填进 mcpServers）：\n%s\n", skill.MCPConfigSnippet(exe))
	case "status":
		st, paths := skill.Status(home, exe)
		fmt.Printf("SKILL.md 状态：%s\n", st)
		for _, p := range paths {
			state := "缺失"
			if _, err := os.Stat(p); err == nil {
				state = "存在"
			}
			fmt.Printf("  %s（%s）\n", p, state)
		}
		if st != skill.Installed {
			fmt.Printf("\n执行 `%s skill install` 以安装/更新。\n", exe)
		}
	case "uninstall":
		_, removed, err := skill.Uninstall(home)
		for _, p := range removed {
			fmt.Printf("已删除 %s\n", p)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "skill:", err)
			os.Exit(1)
		}
		if len(removed) == 0 {
			fmt.Println("未发现已安装的 SKILL.md，无需卸载。")
		}
	default:
		usage()
		os.Exit(2)
	}
}
