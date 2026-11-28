package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/relay/extapi"
	"github.com/remote-assist/tool/internal/version"
	"github.com/remote-assist/tool/pkg/relayext"
)

// --ext-* 默认关闭：监听地址为空，内存缓冲 8 MiB、落盘 256 MiB，密钥文件路径留空（运行时按
// --state-dir 推导）。默认值引用 extapi 的常量，命令行与 Windows 服务配置只有这一个来源。
func TestParseRelayOptionsExtDefaults(t *testing.T) {
	t.Setenv("REMOTE_RELAY_LIMITS_FILE", "")
	opts, err := parseRelayOptions(nil, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if opts.extListen != "" || opts.extKeyFile != "" {
		t.Fatalf("扩展接口默认应关闭：listen=%q key=%q", opts.extListen, opts.extKeyFile)
	}
	if opts.extBufferMB != 8 || opts.extSpillMB != 256 {
		t.Fatalf("默认 buffer=%d spill=%d，应为 8 与 256", opts.extBufferMB, opts.extSpillMB)
	}
	if opts.extBufferMB != extapi.DefaultBufferMB || opts.extSpillMB != extapi.DefaultSpillMB {
		t.Fatal("默认值应引用 extapi.DefaultBufferMB / DefaultSpillMB")
	}
}

// 范围内的值与不是 loopback 字面量的监听地址都能通过解析：后者在运行时不启用扩展接口
// （记日志，relay 照常），不是配置错误。
func TestParseRelayOptionsExtAccepts(t *testing.T) {
	t.Setenv("REMOTE_RELAY_LIMITS_FILE", "")
	tests := [][]string{
		{"--ext-listen", "127.0.0.1:18444"},
		{"--ext-listen", "[::1]:18444"},
		{"--ext-listen", "127.0.0.1:1", "--ext-buffer-mb", "1", "--ext-spill-mb", "0"},
		{"--ext-listen", "127.0.0.1:65535", "--ext-buffer-mb", "256", "--ext-spill-mb", "16"},
		{"--ext-spill-mb", "65536"},
		{"--ext-listen", "192.0.2.1:18444"},
		{"--ext-listen", "0.0.0.0:18444"},
		{"--ext-listen", "localhost:18444"},
		{"--ext-listen", "127.0.0.1:18444", "--ext-key-file", "/var/lib/relay-ext/key"},
	}
	for _, args := range tests {
		if _, err := parseRelayOptions(args, &bytes.Buffer{}); err != nil {
			t.Errorf("parseRelayOptions(%q) = %v，应接受", args, err)
		}
	}
	opts, err := parseRelayOptions([]string{"--ext-listen", "127.0.0.1:18444", "--ext-key-file", "/k", "--ext-buffer-mb", "16", "--ext-spill-mb", "0"}, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	if opts.extListen != "127.0.0.1:18444" || opts.extKeyFile != "/k" || opts.extBufferMB != 16 || opts.extSpillMB != 0 {
		t.Fatalf("显式值应生效：%+v", opts)
	}
}

// 格式错、端口 0 或越界、缓冲与落盘上限越界：启动时报错退出（与现有参数一致）。
func TestParseRelayOptionsExtRejectsInvalid(t *testing.T) {
	t.Setenv("REMOTE_RELAY_LIMITS_FILE", "")
	tests := [][]string{
		{"--ext-listen", "127.0.0.1:0"},
		{"--ext-listen", "127.0.0.1:65536"},
		{"--ext-listen", "127.0.0.1"},
		{"--ext-listen", "127.0.0.1:x"},
		{"--ext-listen", "[::1]"},
		{"--ext-buffer-mb", "0"},
		{"--ext-buffer-mb", "-1"},
		{"--ext-buffer-mb", "257"},
		{"--ext-spill-mb", "-1"},
		{"--ext-spill-mb", "1"},
		{"--ext-spill-mb", "15"},
		{"--ext-spill-mb", "65537"},
	}
	for _, args := range tests {
		if _, err := parseRelayOptions(args, &bytes.Buffer{}); err == nil {
			t.Errorf("parseRelayOptions(%q) 成功，应报错", args)
		}
	}
}

func mustParse(t *testing.T, args ...string) relayOptions {
	t.Helper()
	t.Setenv("REMOTE_RELAY_LIMITS_FILE", "")
	opts, err := parseRelayOptions(args, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("parseRelayOptions(%q): %v", args, err)
	}
	return opts
}

// extHostConfig：--ext-listen 为空、不是 loopback 字面量、或者既没有 --state-dir 又没显式给
// --ext-key-file 时不开启；开启时密钥文件默认在状态目录下，事件上限换算成字节，/v1/info
// 的监听配置与节点模式取当前参数。
func TestExtHostConfig(t *testing.T) {
	stateDir := t.TempDir()
	const dirURL = "https://relay-list.example.test/v1/directory"

	for _, args := range [][]string{
		nil,
		{"--state-dir", stateDir},
		{"--ext-listen", "192.0.2.1:18444", "--state-dir", stateDir},
		{"--ext-listen", "localhost:18444", "--state-dir", stateDir},
		{"--ext-listen", "127.0.0.1:18444"},
	} {
		if hc, ok := extHostConfig(mustParse(t, args...)); ok {
			t.Errorf("extHostConfig(%q) = %+v，不应开启", args, hc)
		}
	}

	hc, ok := extHostConfig(mustParse(t, "--ext-listen", "127.0.0.1:18444", "--state-dir", stateDir))
	if !ok {
		t.Fatal("有 --state-dir 时应开启")
	}
	if hc.Listen != "127.0.0.1:18444" || hc.KeyFile != filepath.Join(stateDir, "ext-api.key") {
		t.Fatalf("listen=%q key=%q", hc.Listen, hc.KeyFile)
	}
	if hc.Events.StateDir != stateDir || hc.Events.BufferBytes != 8<<20 || hc.Events.SpillBytes != 256<<20 {
		t.Fatalf("事件日志配置 = %+v", hc.Events)
	}
	if want := (relayext.ListenInfo{TCP: ":8443", TLS: true}); hc.ListenInfo != want || hc.NodeMode {
		t.Fatalf("listen info = %+v node=%v，应为 %+v、非节点模式", hc.ListenInfo, hc.NodeMode, want)
	}

	hc, ok = extHostConfig(mustParse(t, "--ext-listen", "[::1]:18444", "--ext-key-file", "/k", "--ext-buffer-mb", "1", "--ext-spill-mb", "0",
		"--plain", "--listen", "127.0.0.1:9000", "--stun", ":3478"))
	if !ok || hc.KeyFile != "/k" || hc.Events.StateDir != "" || hc.Events.BufferBytes != 1<<20 || hc.Events.SpillBytes != 0 {
		t.Fatalf("显式密钥文件、没有 --state-dir：ok=%v %+v", ok, hc)
	}
	if want := (relayext.ListenInfo{TCP: "127.0.0.1:9000", STUN: ":3478", Plain: true}); hc.ListenInfo != want {
		t.Fatalf("listen info = %+v，应为 %+v", hc.ListenInfo, want)
	}

	hc, ok = extHostConfig(mustParse(t, "--ext-listen", "127.0.0.1:18444", "--state-dir", stateDir, "--quic-listen", ":8443", "--directory-url", dirURL))
	if !ok || !hc.NodeMode {
		t.Fatalf("节点模式：ok=%v node=%v", ok, hc.NodeMode)
	}
	if want := (relayext.ListenInfo{TCP: ":8443", TLS: true, QUIC: ":8443"}); hc.ListenInfo != want {
		t.Fatalf("listen info = %+v，应为 %+v", hc.ListenInfo, want)
	}
}

// freeLoopbackPort 挑一个当前空闲的 loopback TCP 端口。
func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// startTestRelay 在进程内跑 runRelayWithReady（明文、loopback 随机端口、不写审计与名单文件），
// 等它就绪，返回停止函数（取消并等 runRelay 返回）。
func startTestRelay(t *testing.T, extra ...string) func() {
	t.Helper()
	return startTestRelayHooks(t, relayHooks{}, extra...)
}

// startTestRelayHooks 同 startTestRelay，另外带上 hooks（其中的 onReady 由本函数接管）。
func startTestRelayHooks(t *testing.T, hooks relayHooks, extra ...string) func() {
	t.Helper()
	t.Setenv("REMOTE_RELAY_LIMITS_FILE", "")
	args := append([]string{
		"--plain", "--listen", "127.0.0.1:" + strconv.Itoa(freeLoopbackPort(t)),
		"--audit=", "--blocklist-db=", "--latest-version", "none",
	}, extra...)
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan error, 1)
	var stdout, stderr bytes.Buffer
	hooks.onReady = func() { close(ready) }
	go func() { done <- runRelayWithHooks(ctx, args, &stdout, &stderr, hooks) }()
	select {
	case <-ready:
	case err := <-done:
		cancel()
		t.Fatalf("relay 启动失败：%v（stderr=%q）", err, stderr.String())
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("relay 启动超时")
	}
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("relay 应正常结束：%v", err)
			}
		case <-time.After(30 * time.Second):
			t.Error("relay 未在关停后结束")
		}
	}
	t.Cleanup(stop)
	return stop
}

func assertNotListening(t *testing.T, addr string) {
	t.Helper()
	if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		_ = c.Close()
		t.Fatalf("%s 不应在监听", addr)
	}
}

func assertNoExtFiles(t *testing.T, stateDir string) {
	t.Helper()
	for _, name := range []string{"ext-api.key", "ext-events"} {
		if _, err := os.Lstat(filepath.Join(stateDir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("状态目录里不应出现 %s（err=%v）", name, err)
		}
	}
}

// 开启扩展接口：relay 启动后在 --ext-listen 上服务，密钥文件在状态目录下自动生成，外部工具
// 用 SDK 读到 info（版本、监听配置）与会话快照；relay 停止后扩展接口不再监听、事件日志
// 正常收尾。
func TestRunRelayWithExtAPI(t *testing.T) {
	stateDir := t.TempDir()
	extAddr := "127.0.0.1:" + strconv.Itoa(freeLoopbackPort(t))
	relayPort := strconv.Itoa(freeLoopbackPort(t))
	stop := startTestRelay(t, "--listen", "127.0.0.1:"+relayPort, "--state-dir", stateDir, "--ext-listen", extAddr, "--ext-spill-mb", "16")

	keyFile := filepath.Join(stateDir, "ext-api.key")
	c, err := relayext.New("http://"+extAddr, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var info relayext.Info
	deadline := time.Now().Add(10 * time.Second)
	for {
		if info, err = c.Info(ctx); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("扩展接口 10 秒内不可用：%v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if info.RelayVersion != version.Info() {
		t.Fatalf("relay_version = %q，应为 %q", info.RelayVersion, version.Info())
	}
	if want := (relayext.ListenInfo{TCP: "127.0.0.1:" + relayPort, Plain: true}); info.Listen != want || info.NodeMode {
		t.Fatalf("listen = %+v node=%v，应为 %+v、非节点模式", info.Listen, info.NodeMode, want)
	}
	for _, capName := range []string{relayext.CapStatus, relayext.CapSessions, relayext.CapJoinsPause, relayext.CapEvents} {
		if !slices.Contains(info.Capabilities, capName) {
			t.Fatalf("能力 %v 缺少 %s", info.Capabilities, capName)
		}
	}
	if s, _, err := c.Sessions(ctx, false); err != nil || len(s.Sessions) != 0 {
		t.Fatalf("会话快照 = %+v, %v", s, err)
	}
	page, err := c.Events(ctx, "", 0, 0, 0)
	if err != nil || len(page.Events) == 0 || page.Events[0].Type != relayext.EventRelayStarted {
		t.Fatalf("第一页事件 = %+v, %v，应以 relay_started 开头", page, err)
	}

	stop()
	assertNotListening(t, extAddr)
	if _, err := os.Stat(filepath.Join(stateDir, "ext-events", "meta.json")); err != nil {
		t.Fatalf("开启落盘时事件日志元数据应在状态目录里：%v", err)
	}
}

// onExtInstalled 只在扩展接口装配成功时回调一次（前台运行据此决定首个停止信号之后是否允许
// 强制退出），回调拿到的宿主在 relay 就绪时已经打开；扩展接口关闭、监听地址不是 loopback
// 字面量、缺少密钥文件位置时都不回调。
func TestRunRelayExtInstalledHook(t *testing.T) {
	var hosts []*extapi.Host
	stop := startTestRelayHooks(t, relayHooks{onExtInstalled: func(h *extapi.Host) { hosts = append(hosts, h) }},
		"--state-dir", t.TempDir(), "--ext-listen", "127.0.0.1:"+strconv.Itoa(freeLoopbackPort(t)))
	if len(hosts) != 1 || hosts[0] == nil || hosts[0].Sink() == nil {
		t.Fatalf("扩展接口开启：回调 %d 次（%v），应恰好一次且宿主已打开", len(hosts), hosts)
	}
	stop()

	port := strconv.Itoa(freeLoopbackPort(t))
	for _, args := range [][]string{
		{"--state-dir", t.TempDir()},
		{"--state-dir", t.TempDir(), "--ext-listen", "localhost:" + port},
		{"--ext-listen", "127.0.0.1:" + port},
	} {
		called := false
		stop := startTestRelayHooks(t, relayHooks{onExtInstalled: func(*extapi.Host) { called = true }}, args...)
		stop()
		if called {
			t.Errorf("参数 %q：扩展接口没有开启，不应回调 onExtInstalled", args)
		}
	}
}

// 扩展接口关闭（默认）、监听地址不是 loopback 字面量、或者缺少密钥文件位置时：relay 照常
// 服务，不监听扩展接口，状态目录里不出现扩展接口的任何文件。
func TestRunRelayWithoutExtAPILeavesNoTrace(t *testing.T) {
	cases := []struct {
		name     string
		extAddr  func(port string) string
		stateDir bool
	}{
		{"默认关闭", nil, true},
		{"不是 loopback 字面量", func(port string) string { return "localhost:" + port }, true},
		{"没有密钥文件位置", func(port string) string { return "127.0.0.1:" + port }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			port := strconv.Itoa(freeLoopbackPort(t))
			var args []string
			if tc.stateDir {
				args = append(args, "--state-dir", stateDir)
			}
			if tc.extAddr != nil {
				args = append(args, "--ext-listen", tc.extAddr(port))
			}
			stop := startTestRelay(t, args...)
			assertNotListening(t, "127.0.0.1:"+port)
			stop()
			assertNoExtFiles(t, stateDir)
		})
	}
}
