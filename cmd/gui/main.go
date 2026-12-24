package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/remote-assist/tool/internal/gui"
	"github.com/remote-assist/tool/internal/version"
)

type guiConfig struct {
	Listen         string
	ListenExplicit bool
	Server         string
	NoBrowser      bool
	CLIBin         string
	ShowVersion    bool
	ShowHelp       bool
}

func newGUIFlagSet(cfg *guiConfig, listenDef, serverDef string, noBrowserDef bool, errOut io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("remote-assist-webui", flag.ContinueOnError)
	if errOut != nil {
		fs.SetOutput(errOut)
	}
	fs.StringVar(&cfg.Server, "server", serverDef, "默认中转服务地址（host 或 host:port）；启动后自动填充到 Web 界面并开启自定义中转（也可用 REMOTE_RELAY_SERVER）")
	fs.StringVar(&cfg.Listen, "listen", listenDef, "本地 HTTP 监听地址（默认 127.0.0.1:8731，未显式指定且端口被占用时自动 +1 换端口；也可用 GUI_LISTEN）")
	fs.BoolVar(&cfg.NoBrowser, "no-browser", noBrowserDef, "启动后不自动打开浏览器（也可用 GUI_NO_BROWSER=1）")
	fs.StringVar(&cfg.CLIBin, "cli", "", "显式指定 remote-assist-cli 可执行文件路径（默认在同目录/bin 目录自动查找）")
	fs.BoolVar(&cfg.ShowVersion, "version", false, "打印版本号并退出")
	fs.BoolVar(&cfg.ShowVersion, "v", false, "打印版本号并退出（--version 简写）")
	// 帮助信息统一由 main 在 cfg.ShowHelp 时输出一次，避免非首参传入 --help 时重复打印。
	fs.Usage = func() {}
	return fs
}

func parseGUIConfig(args []string, getenv func(string) string, errOut io.Writer) (guiConfig, error) {
	if len(args) > 0 {
		switch args[0] {
		case "version", "-version", "--version", "-v":
			return guiConfig{ShowVersion: true}, nil
		case "help", "-h", "-help", "--help":
			return guiConfig{ShowHelp: true}, nil
		}
	}

	envListen := strings.TrimSpace(getenv("GUI_LISTEN"))
	listenDef := envListen
	if listenDef == "" {
		listenDef = "127.0.0.1:8731"
	}
	serverDef := strings.TrimSpace(getenv("REMOTE_RELAY_SERVER"))
	noBrowserDef := strings.TrimSpace(getenv("GUI_NO_BROWSER")) != ""

	var cfg guiConfig
	fs := newGUIFlagSet(&cfg, listenDef, serverDef, noBrowserDef, errOut)

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return guiConfig{ShowHelp: true}, nil
		}
		return guiConfig{}, err
	}
	listenFlagSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "listen" {
			listenFlagSet = true
		}
	})
	if cfg.ShowVersion {
		return cfg, nil
	}
	if fs.NArg() > 0 {
		switch fs.Arg(0) {
		case "version":
			return guiConfig{ShowVersion: true}, nil
		case "help":
			return guiConfig{ShowHelp: true}, nil
		default:
			return guiConfig{}, fmt.Errorf("未知参数: %s（使用 --help 查看用法）", strings.Join(fs.Args(), " "))
		}
	}
	cfg.Server = strings.TrimSpace(cfg.Server)
	cfg.Listen = strings.TrimSpace(cfg.Listen)
	cfg.ListenExplicit = (listenFlagSet && cfg.Listen != "") || envListen != ""
	if cfg.Listen == "" {
		cfg.Listen = "127.0.0.1:8731"
	}
	cfg.CLIBin = strings.TrimSpace(cfg.CLIBin)
	return cfg, nil
}

func printUsage(w io.Writer, fs *flag.FlagSet) {
	if w == nil {
		w = os.Stdout
	}
	name := filepath.Base(os.Args[0])
	if name == "" {
		name = "remote-assist-webui"
	}
	fmt.Fprintf(w, "Remote Assist WebUI %s\n\n", version.Info())
	fmt.Fprintf(w, "用法:\n")
	fmt.Fprintf(w, "  %s [options]\n", name)
	fmt.Fprintf(w, "  %s version\n", name)
	fmt.Fprintf(w, "  %s help\n\n", name)
	fmt.Fprintf(w, "选项:\n")
	if fs == nil {
		var dummy guiConfig
		fs = newGUIFlagSet(&dummy, "127.0.0.1:8731", "", false, w)
	}
	prev := fs.Output()
	fs.SetOutput(w)
	fs.PrintDefaults()
	fs.SetOutput(prev)
	fmt.Fprintf(w, "\n环境变量:\n")
	fmt.Fprintf(w, "  REMOTE_RELAY_SERVER  同 --server（命令行优先）\n")
	fmt.Fprintf(w, "  GUI_LISTEN           同 --listen（默认 127.0.0.1:8731）\n")
	fmt.Fprintf(w, "  GUI_NO_BROWSER       非空时同 --no-browser\n")
}

// probeCLIVersion 通过执行 `<bin> --version` 探测本地 help CLI 版本（作为 buildinfo 读取为空时的兜底）。
func probeCLIVersion(binPath string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, binPath, "--version").Output()
	if err != nil {
		return ""
	}
	s := strings.TrimSpace(string(out))
	if nl := strings.IndexAny(s, "\r\n"); nl >= 0 {
		s = strings.TrimSpace(s[:nl])
	}
	s = strings.TrimPrefix(s, "remote-assist ")
	return strings.TrimSpace(s)
}

// main 启动 remote-assist GUI：
//  1. 解析命令行参数（version / help / --server / --listen / --no-browser / --cli）
//  2. 定位同目录/相邻目录下的 remote 可执行文件
//  3. 拉起后台 HTTP server（前端通过浏览器交互）
//  4. 自动打开默认浏览器
func main() {
	cfg, err := parseGUIConfig(os.Args[1:], os.Getenv, os.Stderr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "参数错误: %v\n", err)
		os.Exit(2)
	}
	if cfg.ShowHelp {
		var dummy guiConfig
		fs := newGUIFlagSet(&dummy, "127.0.0.1:8731", "", false, os.Stdout)
		printUsage(os.Stdout, fs)
		return
	}
	if cfg.ShowVersion {
		fmt.Printf("remote-assist-webui %s\n", version.Info())
		return
	}

	binPath := cfg.CLIBin
	embeddedMode := false
	if binPath == "" {
		binPath, err = findRemoteBin()
		if err != nil {
			// 未下载外部 CLI 时自动回退到进程内嵌的 Go help 引擎（支持 QUIC / P2P / 节点目录）
			binPath = ""
			embeddedMode = true
			fmt.Fprintf(os.Stderr, "未找到外部 remote-assist-cli，自动启用内置 Go help 引擎（如需指定外部 CLI 可用 --cli）\n")
		}
	} else if st, statErr := os.Stat(binPath); statErr != nil {
		fmt.Fprintf(os.Stderr, "指定的 CLI 不存在 (%s): %v\n", binPath, statErr)
		os.Exit(1)
	} else if st.IsDir() {
		fmt.Fprintf(os.Stderr, "指定的 CLI 路径是一个目录，请指向可执行文件: %s\n", binPath)
		os.Exit(1)
	}

	srv := gui.NewServer(binPath, cfg.Server)
	if !embeddedMode && srv.CLIVersion() == "" {
		if v := probeCLIVersion(binPath); v != "" {
			srv.SetCLIVersion(v)
		}
	}
	// 将 Go 标准库 log 重定向到 WebUI 日志中心（同时保留输出到 stderr）
	log.SetOutput(srv.LogWriter("webui", os.Stderr))
	mux := srv.Routes()

	listener, switched, err := listenWithFallback(cfg.Listen, !cfg.ListenExplicit)
	if err != nil {
		fmt.Fprintf(os.Stderr, "监听 %s 失败: %v\n", cfg.Listen, err)
		os.Exit(1)
	}
	actualAddr := listener.Addr().String()
	if switched {
		msg := fmt.Sprintf("默认端口 %s 已被占用，已自动改用 %s", cfg.Listen, actualAddr)
		fmt.Println(msg)
		srv.AppendLog("webui", msg)
	}

	// token 必须带在 URL 里：前端从 query 取到它，之后每次调 API 都带 X-Auth-Token。
	// 不带 token 打开只会看到首页，任何 API 都会 403（见 gui.Server.guard）。
	url := "http://" + actualAddr + "/?token=" + srv.Token()
	fmt.Println("Remote Assist GUI 已启动:", url)
	fmt.Println("在浏览器中打开上面的地址（**必须带 token**）。Ctrl+C 退出。")
	if embeddedMode {
		srv.AppendLog("webui", fmt.Sprintf("Remote Assist WebUI %s 已启动，监听 http://%s（内置 help 引擎 %s，未检测到外部 CLI）",
			version.Info(), actualAddr, srv.CLIVersion()))
	} else {
		srv.AppendLog("webui", fmt.Sprintf("Remote Assist WebUI %s 已启动，监听 http://%s（CLI: %s %s）",
			version.Info(), actualAddr, filepath.Base(binPath), srv.CLIVersion()))
	}
	if cfg.Server != "" {
		srv.AppendLog("webui", fmt.Sprintf("已指定默认中转地址: %s", cfg.Server))
	}
	if !isLoopbackAddr(actualAddr) {
		msg := fmt.Sprintf("警告: 监听地址 %s 为非本机地址；后端只接受 Host 为 localhost/127.0.0.1 的请求（防 DNS rebinding），远程访问请用 ssh -L %s:localhost:%s <本机>",
			actualAddr, portOf(actualAddr), portOf(actualAddr))
		fmt.Fprintf(os.Stderr, "\n%s\n\n", msg)
		srv.AppendLog("webui", msg)
	}

	// 稍等 server 起来再开浏览器
	go func() {
		time.Sleep(400 * time.Millisecond)
		if cfg.NoBrowser {
			return
		}
		_ = openBrowser(url)
	}()

	httpSrv := &http.Server{Handler: mux}
	if err := httpSrv.Serve(listener); err != nil {
		fmt.Fprintf(os.Stderr, "server error: %v\n", err)
		os.Exit(1)
	}
}

// maxPortFallbackTries 默认端口被占用时最多顺延尝试的连续端口数。
const maxPortFallbackTries = 100

// isPortConflictErr 判断 net.Listen 错误是否为端口被占用（或 Windows 保留端口拒绝访问）。
func isPortConflictErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.EADDRINUSE) {
		return true
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		// Windows: WSAEADDRINUSE(10048) 端口已占用；WSAEACCES(10013) 命中 Hyper-V/WinNAT 保留端口区间。
		if runtime.GOOS == "windows" && (errno == 10048 || errno == 10013) {
			return true
		}
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "address already in use") || strings.Contains(low, "only one usage of each socket address")
}

// listenWithFallback 监听指定地址；当 allowFallback 为 true 且端口被占用时，
// 按 +1 顺延尝试后续端口（最多 maxPortFallbackTries 次），若仍全被占用则回退到系统随机空闲端口（:0）。
func listenWithFallback(addr string, allowFallback bool) (net.Listener, bool, error) {
	ln, err := net.Listen("tcp", addr)
	if err == nil || !allowFallback || !isPortConflictErr(err) {
		return ln, false, err
	}
	host, portStr, splitErr := net.SplitHostPort(addr)
	if splitErr != nil {
		return nil, false, err
	}
	basePort, convErr := strconv.Atoi(portStr)
	if convErr != nil || basePort <= 0 || basePort > 65535 {
		return nil, false, err
	}
	lastErr := err
	for delta := 1; delta <= maxPortFallbackTries && basePort+delta <= 65535; delta++ {
		cand := net.JoinHostPort(host, strconv.Itoa(basePort+delta))
		ln, tryErr := net.Listen("tcp", cand)
		if tryErr == nil {
			return ln, true, nil
		}
		lastErr = tryErr
		if !isPortConflictErr(tryErr) {
			return nil, false, tryErr
		}
	}
	// 连续端口全被占时兜底交给操作系统分配随机空闲端口
	ln, randErr := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if randErr == nil {
		return ln, true, nil
	}
	return nil, false, lastErr
}

// isLoopbackAddr 判断监听地址是否只对本机开放。空主机（如 ":8731"）等价于 0.0.0.0，
// 即所有网卡，不算 loopback。
func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "" {
		return false // ":8731" = 所有网卡
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func portOf(addr string) string {
	if _, p, err := net.SplitHostPort(addr); err == nil {
		return p
	}
	return addr
}

// cliNames 返回 CLI 二进制的候选文件名，按优先级排列。
//
// 首选与本进程同平台同架构的那个（webui 是 windows-amd64，就该配 windows-amd64 的 cli）；
// 再退到不带平台后缀的名字，方便有人自己改名或从别处拷一个过来。
func cliNames() []string {
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	return []string{
		"remote-assist-cli-" + runtime.GOOS + "-" + runtime.GOARCH + ext,
		"remote-assist-cli" + ext,
	}
}

// findRemoteBin 在多个常见位置查找 CLI 可执行文件（webui 靠拉起它来干活）。
func findRemoteBin() (string, error) {
	var dirs []string
	if exe, err := os.Executable(); err == nil {
		dirs = append(dirs, filepath.Dir(exe)) // 与 webui 同目录：发布包的常态
	}
	if wd, err := os.Getwd(); err == nil {
		dirs = append(dirs, filepath.Join(wd, "bin"), wd) // 源码树里直接跑
	}
	var tried []string
	for _, d := range dirs {
		for _, n := range cliNames() {
			p := filepath.Join(d, n)
			tried = append(tried, p)
			if _, err := os.Stat(p); err == nil {
				return p, nil
			}
		}
	}
	return "", fmt.Errorf("未找到 %s；已找过: %v", strings.Join(cliNames(), " / "), tried)
}

func openBrowser(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	return cmd.Start()
}
