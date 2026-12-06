//go:build windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/remote-assist/tool/internal/upgradeflags"
)

func TestBuildAndSplitServiceRunArgs(t *testing.T) {
	shareArgs := []string{"share", "--new-instance", "--enable-desktop", "--server", "relay.example.com:8443"}
	got := buildServiceRunArgs("MySvc", shareArgs)
	want := []string{"service", "run", "--name", "MySvc", "--", "share", "--new-instance", "--enable-desktop", "--server", "relay.example.com:8443"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildServiceRunArgs = %v, want %v", got, want)
	}

	name, parsed := splitServiceRunArgs(got[2:])
	if name != "MySvc" {
		t.Fatalf("svcName = %q, want MySvc", name)
	}
	if !reflect.DeepEqual(parsed, shareArgs) {
		t.Fatalf("shareArgs = %v, want %v", parsed, shareArgs)
	}
}

func TestSplitServiceRunArgsDefaultsAndEqualsForm(t *testing.T) {
	name, parsed := splitServiceRunArgs([]string{"--name=CustomSvc", "--", "share", "--enable-desktop"})
	if name != "CustomSvc" {
		t.Fatalf("svcName = %q, want CustomSvc", name)
	}
	if !reflect.DeepEqual(parsed, []string{"share", "--enable-desktop"}) {
		t.Fatalf("shareArgs = %v", parsed)
	}

	name2, parsed2 := splitServiceRunArgs([]string{"share", "--new-instance"})
	if name2 != defaultWinServiceName {
		t.Fatalf("default svcName = %q, want %q", name2, defaultWinServiceName)
	}
	if !reflect.DeepEqual(parsed2, []string{"share", "--new-instance"}) {
		t.Fatalf("parsed2 = %v", parsed2)
	}
}

func TestServiceCommandLineSplitsBinaryPath(t *testing.T) {
	// 输入必须是 install 真正写进 SCM 的形式：mgr.CreateService 内部用
	// syscall.EscapeArg 拼接（不是 windows.ComposeCommandLine，两者在尾反斜杠等
	// 边界上不同），否则用例测的是一个 SCM 里根本不会出现的字符串。
	exe := `D:\Program Files\Remote Assist\remote.exe`
	codeFile := `C:\ProgramData\RemoteAssist\assist_code.json`
	args := []string{exe, "service", "run", "--name", "RemoteAssistShare", "--",
		"share", "--new-instance", "--code-file", codeFile}
	binaryPath := ""
	for i, a := range args {
		if i > 0 {
			binaryPath += " "
		}
		binaryPath += syscall.EscapeArg(a)
	}
	argv := serviceCommandLine(binaryPath)
	want := []string{exe, "service", "run", "--name", "RemoteAssistShare", "--",
		"share", "--new-instance", "--code-file", codeFile}
	if !reflect.DeepEqual(argv, want) {
		t.Fatalf("serviceCommandLine = %#v, want %#v", argv, want)
	}
	// status 用它还原服务自己的协助码文件，换路径执行结果不变。
	if got := upgradeflags.HostCodeFile(argv); got != codeFile {
		t.Fatalf("HostCodeFile = %q, want %q", got, codeFile)
	}
}

func TestStatusCodeFilePrefersServiceCommandLine(t *testing.T) {
	argv := serviceCommandLine(windows.ComposeCommandLine([]string{`C:\r\remote.exe`, "service", "run", "--", "share",
		"--code-file", `C:\custom\code.json`}))

	// 未给覆盖参数：取服务命令行里的路径，与本进程所在目录无关。
	if got := statusCodeFile("", argv); got != `C:\custom\code.json` {
		t.Fatalf("statusCodeFile(default) = %q", got)
	}
	// 显式覆盖优先。
	if got := statusCodeFile(`D:\other.json`, argv); got != `D:\other.json` {
		t.Fatalf("statusCodeFile(override) = %q", got)
	}
	// 配置读不到：argv 为空，返回空串，由调用方回落到安装默认路径。
	if got := statusCodeFile("", nil); got != "" {
		t.Fatalf("statusCodeFile(no config) = %q, want empty", got)
	}
	// 升级链上的 mirror 优先于 --code-file。
	upgraded := serviceCommandLine(windows.ComposeCommandLine([]string{`C:\r\remote.exe`, "share",
		"--code-file", `C:\stage\new.json`, "--code-file-mirror", `C:\host\real.json`}))
	if got := statusCodeFile("", upgraded); got != `C:\host\real.json` {
		t.Fatalf("statusCodeFile(mirror) = %q", got)
	}
}

func TestServiceCommandLineKeepsPercentInExePath(t *testing.T) {
	// serviceCommandLine 不做环境变量展开：SCM 返回的 BinaryPathName 已由系统展开，
	// 注册表回退只在 REG_EXPAND_SZ 时展开。这里断言拆分结果与输入逐字一致。
	t.Setenv("RAT_TEST_SVC_DIR", `D:\svc dir`)
	argv := serviceCommandLine(`"%RAT_TEST_SVC_DIR%\remote.exe" service run --name X -- share --code-file C:\c.json`)
	want := []string{`%RAT_TEST_SVC_DIR%\remote.exe`, "service", "run", "--name", "X", "--", "share", "--code-file", `C:\c.json`}
	if !reflect.DeepEqual(argv, want) {
		t.Fatalf("serviceCommandLine = %#v, want %#v", argv, want)
	}
}

func TestServiceCommandLineKeepsLiteralPercentInArgs(t *testing.T) {
	// 只展开 exe 路径里的 %VAR%；share 参数里的 % 必须原样保留，否则 status 会去
	// 读一个 share 从未写过的路径。
	bin := `C:\r\remote.exe service run -- share --code-file C:\100%data%\a.json`
	argv := serviceCommandLine(bin)
	if got := upgradeflags.HostCodeFile(argv); got != `C:\100%data%\a.json` {
		t.Fatalf("HostCodeFile = %q, want the literal path", got)
	}
}

func TestServiceCommandLineEmpty(t *testing.T) {
	if argv := serviceCommandLine("   "); argv != nil {
		t.Fatalf("serviceCommandLine(blank) = %#v, want nil", argv)
	}
}

func TestWriteServiceCodeFileMarksDefaultFallback(t *testing.T) {
	// codeFile 为空表示配置不可读、回落安装默认路径：输出必须标注，否则可能
	// 把旧安装残留的过期协助码当成当前码交出去。
	var buf strings.Builder
	writeServiceCodeFile(&buf, "", true)
	out := buf.String()
	// 回落必须可见，但措辞保持中性：具体原因（读不到配置 / 没配可执行路径）
	// 由调用方在 stderr 说明，这里不应把任何一种原因写成既定事实。
	if !strings.Contains(out, "安装默认路径") {
		t.Fatalf("fallback output = %q, want an explicit notice", out)
	}
	if strings.Contains(out, "配置不可读") {
		t.Fatalf("fallback output = %q, must not pre-empt the caller's diagnosis", out)
	}
}

func TestWriteServiceCodeFileShowsElevationHint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "assist_code.json")
	if err := os.WriteFile(path, []byte(`{"code":"ABCDEFGHIJKL"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	writeServiceCodeFile(&buf, path, false)
	out := buf.String()
	if !strings.Contains(out, "管理员身份") {
		t.Fatalf("output = %q, want a hint on how to reveal the code", out)
	}
	// 措辞不能声称文件本身受保护——协助码文件当前对本地 Users 可读。
	if strings.Contains(out, "仅管理员可见") {
		t.Fatalf("output = %q, must not claim the file itself is admin-only", out)
	}
}

func TestWriteServiceCodeFileHidesCode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "assist_code.json")
	if err := os.WriteFile(path, []byte(`{"code":"ABCDEFGHIJKL"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var hidden strings.Builder
	writeServiceCodeFile(&hidden, path, false)
	out := hidden.String()
	if strings.Contains(out, "ABCDEFGHIJKL") {
		t.Fatalf("non-elevated output leaks the assist code: %q", out)
	}
	if !strings.Contains(out, "已生成") {
		t.Fatalf("non-elevated output must still report the state: %q", out)
	}

	var shown strings.Builder
	writeServiceCodeFile(&shown, path, true)
	if !strings.Contains(shown.String(), "ABCDEFGHIJKL") {
		t.Fatalf("elevated output = %q, want the assist code", shown.String())
	}
}

func TestWriteServiceCodeFileStates(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name    string
		content *string
		want    string
	}{
		{"missing", nil, "未生成"},
		{"empty", ptrString("   \n"), "内容为空"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, tc.name+".json")
			if tc.content != nil {
				if err := os.WriteFile(path, []byte(*tc.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var buf strings.Builder
			writeServiceCodeFile(&buf, path, true)
			if !strings.Contains(buf.String(), tc.want) {
				t.Fatalf("output = %q, want it to contain %q", buf.String(), tc.want)
			}
		})
	}
}

func ptrString(s string) *string { return &s }

func TestIsMarkedForDelete(t *testing.T) {
	if !isMarkedForDelete(windows.ERROR_SERVICE_MARKED_FOR_DELETE) {
		t.Fatal("plain error must be recognized")
	}
	// adminHint 用 %w 包装，必须仍能穿透。
	wrapped := adminHint("打开服务 X", windows.ERROR_SERVICE_MARKED_FOR_DELETE)
	if !isMarkedForDelete(wrapped) {
		t.Fatalf("wrapped error must still be recognized: %v", wrapped)
	}
	if isMarkedForDelete(windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		t.Fatal("a different error must not be treated as marked-for-delete")
	}
}

func TestAdminHintKeepsErrorChain(t *testing.T) {
	err := adminHint("启动服务 X", windows.ERROR_ACCESS_DENIED)
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("adminHint must keep the error chain: %v", err)
	}
	if !strings.Contains(err.Error(), "管理员") {
		t.Fatalf("adminHint must explain what is missing: %v", err)
	}
}

func TestAdminHint(t *testing.T) {
	err := adminHint("启动服务 X", windows.ERROR_ACCESS_DENIED)
	if !strings.Contains(err.Error(), "管理员") {
		t.Fatalf("adminHint(access denied) = %q, want a hint about administrator rights", err)
	}
	original := errors.New("boom")
	wrapped := adminHint("启动服务 X", original)
	if !errors.Is(wrapped, original) || !strings.Contains(wrapped.Error(), "boom") {
		t.Fatalf("adminHint(other) = %q, want the original error wrapped", wrapped)
	}
}
