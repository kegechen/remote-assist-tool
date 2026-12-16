package main

import (
	"bytes"
	"net"
	"strconv"
	"strings"
	"testing"
)

func TestParseGUIConfig(t *testing.T) {
	emptyEnv := func(string) string { return "" }

	t.Run("defaults", func(t *testing.T) {
		cfg, err := parseGUIConfig(nil, emptyEnv, &bytes.Buffer{})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if cfg.Listen != "127.0.0.1:8731" || cfg.ListenExplicit || cfg.Server != "" || cfg.NoBrowser || cfg.ShowVersion || cfg.ShowHelp {
			t.Fatalf("unexpected defaults: %+v", cfg)
		}
	})

	t.Run("version subcommand and flags", func(t *testing.T) {
		for _, args := range [][]string{{"version"}, {"--version"}, {"-version"}, {"-v"}} {
			cfg, err := parseGUIConfig(args, emptyEnv, &bytes.Buffer{})
			if err != nil {
				t.Fatalf("args=%v err=%v", args, err)
			}
			if !cfg.ShowVersion {
				t.Fatalf("args=%v expected ShowVersion=true", args)
			}
		}
	})

	t.Run("help subcommand and flags", func(t *testing.T) {
		for _, args := range [][]string{{"help"}, {"--help"}, {"-help"}, {"-h"}} {
			cfg, err := parseGUIConfig(args, emptyEnv, &bytes.Buffer{})
			if err != nil {
				t.Fatalf("args=%v err=%v", args, err)
			}
			if !cfg.ShowHelp {
				t.Fatalf("args=%v expected ShowHelp=true", args)
			}
		}
	})

	t.Run("server and listen flags override env", func(t *testing.T) {
		env := func(k string) string {
			switch k {
			case "REMOTE_RELAY_SERVER":
				return "env-relay.example:8443"
			case "GUI_LISTEN":
				return "127.0.0.1:9999"
			case "GUI_NO_BROWSER":
				return "1"
			}
			return ""
		}
		// 仅环境变量生效
		cfg, err := parseGUIConfig(nil, env, &bytes.Buffer{})
		if err != nil {
			t.Fatalf("env only err: %v", err)
		}
		if cfg.Server != "env-relay.example:8443" || cfg.Listen != "127.0.0.1:9999" || !cfg.ListenExplicit || !cfg.NoBrowser {
			t.Fatalf("unexpected env cfg: %+v", cfg)
		}
		// 命令行优先覆盖环境变量
		cfg, err = parseGUIConfig([]string{"--server", "cli-relay.example:28443", "--listen", "127.0.0.1:8888", "--no-browser=false"}, env, &bytes.Buffer{})
		if err != nil {
			t.Fatalf("flags override err: %v", err)
		}
		if cfg.Server != "cli-relay.example:28443" || cfg.Listen != "127.0.0.1:8888" || !cfg.ListenExplicit || cfg.NoBrowser {
			t.Fatalf("unexpected overridden cfg: %+v", cfg)
		}
	})

	t.Run("unknown positional argument fails", func(t *testing.T) {
		_, err := parseGUIConfig([]string{"foobar"}, emptyEnv, &bytes.Buffer{})
		if err == nil || !strings.Contains(err.Error(), "未知参数") {
			t.Fatalf("expected unknown arg error, got %v", err)
		}
	})

	t.Run("help flag in non-first position writes nothing to errOut", func(t *testing.T) {
		var errBuf bytes.Buffer
		cfg, err := parseGUIConfig([]string{"--server", "a.example:8443", "--help"}, emptyEnv, &errBuf)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if !cfg.ShowHelp {
			t.Fatalf("expected ShowHelp=true")
		}
		if errBuf.Len() != 0 {
			t.Fatalf("非首参 --help 不应先往 errOut 重复输出帮助: %q", errBuf.String())
		}
	})

	t.Run("usage with nil flagset still prints defaults", func(t *testing.T) {
		var buf bytes.Buffer
		printUsage(&buf, nil)
		out := buf.String()
		for _, want := range []string{"-server", "version", "help", "REMOTE_RELAY_SERVER"} {
			if !strings.Contains(out, want) {
				t.Fatalf("usage(nil) missing %q:\n%s", want, out)
			}
		}
	})
}

func TestListenWithFallback(t *testing.T) {
	// 占用一个临时端口，再尝试顺延绑定
	occ1, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occ1.Close()
	occupiedAddr := occ1.Addr().String()
	_, pStr, err := net.SplitHostPort(occupiedAddr)
	if err != nil {
		t.Fatal(err)
	}
	basePort, err := strconv.Atoi(pStr)
	if err != nil {
		t.Fatal(err)
	}

	// 显式指定端口（allowFallback=false）时不自动换端口，应直接报错
	if ln, switched, err := listenWithFallback(occupiedAddr, false); err == nil {
		ln.Close()
		t.Fatalf("allowFallback=false 不应自动换端口（switched=%v）", switched)
	}

	// 允许回退时应顺延绑定到后续空闲端口（通常为 +1）
	ln, switched, err := listenWithFallback(occupiedAddr, true)
	if err != nil {
		t.Fatalf("allowFallback=true 应自动顺延端口，实际失败: %v", err)
	}
	defer ln.Close()
	if !switched {
		t.Fatalf("端口被占用后应返回 switched=true")
	}
	_, gotPortStr, _ := net.SplitHostPort(ln.Addr().String())
	gotPort, _ := strconv.Atoi(gotPortStr)
	if gotPort == basePort || gotPort <= 0 {
		t.Fatalf("顺延端口应不同于被占用端口 %d，实际 %d", basePort, gotPort)
	}
}
