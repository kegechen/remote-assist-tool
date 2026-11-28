package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// 能力标记的值是外部工具与 relay 之间的约定，改了值旧工具就认不出新 relay，必须有意为之。
func TestExtCapabilityMarkerValue(t *testing.T) {
	if extCapabilityMarker != "relay-ext-capable" {
		t.Fatalf("extCapabilityMarker = %q，应为 relay-ext-capable", extCapabilityMarker)
	}
}

// buildRelayBinary 像发布流程那样构建 cmd/relay（-trimpath、CGO_ENABLED=0），ldflags 原样传给
// go build；产物放在临时目录里，返回其路径。-short 时跳过（要调用 go build）。
func buildRelayBinary(t *testing.T, ldflags string) string {
	t.Helper()
	if testing.Short() {
		t.Skip("需要调用 go build")
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("PATH 里没有 go，无法构建 relay")
	}
	name := "relay"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	out := filepath.Join(t.TempDir(), name)
	cmd := exec.Command(goBin, "build", "-trimpath", "-ldflags", ldflags, "-o", out, ".")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOFLAGS=")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("构建 relay 失败：%v\n%s", err, b)
	}
	return out
}

// 按发布方式（-trimpath -ldflags "-s -w"）构建出的 relay 程序文件里必须能搜到能力标记：外部
// 工具只解析文件、不执行，靠它判断这个 relay 支持扩展接口。
func TestReleaseBuildContainsExtCapabilityMarker(t *testing.T) {
	bin := buildRelayBinary(t, "-s -w")
	data, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte(extCapabilityMarker)) {
		t.Fatalf("发布方式构建的 %s 里搜不到能力标记 %q", bin, extCapabilityMarker)
	}
}
