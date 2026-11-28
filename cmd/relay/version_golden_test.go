package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/remote-assist/tool/pkg/relayext"
)

// goldenVersion 是金样测试构建时注入的版本串。
const goldenVersion = "v9.8.7-test"

// 外部工具读到的 /v1/info.relay_version 必须与同一个程序 --version 第一行里的版本串相同：
// 两者都来自构建时注入的 version.Version。用发布方式注入版本构建出真实的 relay 程序，以独立
// 进程运行（临时目录、loopback 随机端口、--state-dir，不装服务），经 SDK 读 /v1/info 核对，
// 最后让它关停。
func TestExtInfoRelayVersionMatchesVersionFlag(t *testing.T) {
	bin := buildRelayBinary(t, "-X github.com/remote-assist/tool/internal/version.Version="+goldenVersion)
	workDir := t.TempDir()

	out, err := runBinary(t, bin, workDir, "--version")
	if err != nil {
		t.Fatalf("%s --version：%v\n%s", bin, err, out)
	}
	lines := strings.Split(strings.TrimRight(strings.ReplaceAll(out, "\r\n", "\n"), "\n"), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "relay-server ") || lines[1] != "capabilities: "+extCapabilityMarker {
		t.Fatalf("--version 输出 = %q", out)
	}
	flagVersion := strings.TrimPrefix(lines[0], "relay-server ")
	if flagVersion != goldenVersion {
		t.Fatalf("--version 的版本串 = %q，应为构建时注入的 %q", flagVersion, goldenVersion)
	}

	stateDir := filepath.Join(workDir, "state")
	extAddr := "127.0.0.1:" + strconv.Itoa(freeLoopbackPort(t))
	cmd := exec.Command(bin,
		"--plain", "--listen", "127.0.0.1:"+strconv.Itoa(freeLoopbackPort(t)),
		"--audit=", "--blocklist-db=", "--latest-version", "none",
		"--state-dir", stateDir, "--ext-listen", extAddr)
	cmd.Dir = workDir
	var logs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &logs, &logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	finished := false
	// kill 按句柄结束自己起的进程并等它退出；之后才能读 logs（复制输出的 goroutine 已结束）。
	kill := func() {
		if !finished {
			finished = true
			_ = cmd.Process.Kill()
			<-exited
		}
	}
	t.Cleanup(kill)

	c, err := relayext.New("http://"+extAddr, filepath.Join(stateDir, "ext-api.key"))
	if err != nil {
		t.Fatal(err)
	}
	var info relayext.Info
	deadline := time.Now().Add(20 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		info, err = c.Info(ctx)
		cancel()
		if err == nil {
			break
		}
		select {
		case werr := <-exited:
			finished = true
			t.Fatalf("relay 提前退出：%v\n%s", werr, logs.String())
		default:
		}
		if time.Now().After(deadline) {
			kill()
			t.Fatalf("扩展接口 20 秒内不可用：%v\n%s", err, logs.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	if info.RelayVersion != flagVersion {
		t.Fatalf("/v1/info.relay_version = %q，--version 第一行的版本串 = %q", info.RelayVersion, flagVersion)
	}

	if runtime.GOOS == "windows" {
		// 标准库在 Windows 上不支持给子进程发 os.Interrupt（os.Process.Signal 只支持 Kill），
		// 这里改为结束进程；Windows 上的正常关停由 TestRunRelayWithExtAPI 在进程内覆盖（同一个
		// runRelayWithReady，停止信号就是取消 ctx）。
		kill()
	} else {
		// 像前台按 Ctrl+C 一样发 os.Interrupt，relay 应走完关停流程、以退出码 0 结束。
		if err := cmd.Process.Signal(os.Interrupt); err != nil {
			t.Fatalf("发送停止信号：%v", err)
		}
		select {
		case err := <-exited:
			finished = true
			if err != nil {
				t.Fatalf("relay 应正常退出（退出码 0）：%v\n%s", err, logs.String())
			}
		case <-time.After(30 * time.Second):
			kill()
			t.Fatalf("relay 收到停止信号后 30 秒内没有退出\n%s", logs.String())
		}
	}
	assertNotListening(t, extAddr)
}

// runBinary 在 dir 下运行 bin，返回合并后的输出。
func runBinary(t *testing.T, bin, dir string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	return string(out), err
}
