package gui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestDetectServiceIdentity(t *testing.T) {
	win := remoteProcessProbe{
		OS: "windows", Exe: `C:\Program Files\RemoteAssistShare\remote-assist-cli.exe`,
		Argv: []string{
			`C:\Program Files\RemoteAssistShare\remote-assist-cli.exe`, "service", "run", "--name", "CustomSvc", "--",
			"share", "--new-instance", "--service-managed", "--code-file", `C:\ProgramData\RemoteAssist\assist_code.json`,
		},
	}
	svc := detectServiceIdentity(win)
	if svc == nil {
		t.Fatal("service share should be detected")
	}
	if svc.OS != "windows" || svc.Name != "CustomSvc" {
		t.Fatalf("svc = %+v", svc)
	}
	if svc.CodeFile != `C:\ProgramData\RemoteAssist\assist_code.json` {
		t.Fatalf("code file = %q", svc.CodeFile)
	}
	if svc.ExePath != win.Exe {
		t.Fatalf("exe = %q", svc.ExePath)
	}

	// 没有 --code-file 就无从读回新码，退回原流程。
	noCode := remoteProcessProbe{OS: "linux", Exe: "/usr/bin/remote",
		Argv: []string{"/usr/bin/remote", "share", "--service-managed"}}
	if detectServiceIdentity(noCode) != nil {
		t.Fatal("service share without --code-file must fall back")
	}

	// 不是服务模式的普通 share 不误判。
	plain := remoteProcessProbe{OS: "linux", Exe: "/usr/bin/remote",
		Argv: []string{"/usr/bin/remote", "share", "--new-instance", "--code-file", "/h/a.json"}}
	if detectServiceIdentity(plain) != nil {
		t.Fatal("plain share must not be treated as service")
	}
}

func TestServiceNameFromArgv(t *testing.T) {
	cases := []struct {
		os   string
		argv []string
		want string
	}{
		{"windows", []string{"x.exe", "service", "run", "--name=MySvc", "--", "share"}, "MySvc"},
		{"windows", []string{"x.exe", "service", "run", "--", "share"}, defaultWinServiceName},
		{"windows", []string{"x.exe", "service", "run", "--name=", "--", "share"}, defaultWinServiceName},
		{"windows", []string{"x.exe", "service", "run", "--name", "", "--", "share"}, defaultWinServiceName},
		{"windows", []string{"x.exe", "share", "--code-file", "a"}, defaultWinServiceName},
		{"linux", []string{"/usr/bin/remote", "share", "--service-managed"}, defaultLinuxServiceName},
		// --name 在 "--" 之后属于 share 参数，不能被当成服务名。
		{"windows", []string{"x.exe", "service", "run", "--", "share", "--name", "Other"}, defaultWinServiceName},
	}
	for _, tc := range cases {
		if got := serviceNameFromArgv(tc.os, tc.argv); got != tc.want {
			t.Errorf("serviceNameFromArgv(%s, %v) = %q, want %q", tc.os, tc.argv, got, tc.want)
		}
	}
}

func TestServiceControl(t *testing.T) {
	win := &serviceIdentity{OS: "windows", Name: "RemoteAssistShare"}
	if got := strings.Join(serviceControl(win, "query"), " "); got != "sc.exe query RemoteAssistShare" {
		t.Errorf("windows query = %q", got)
	}
	if got := strings.Join(serviceControl(win, "stop"), " "); got != "sc.exe stop RemoteAssistShare" {
		t.Errorf("windows stop = %q", got)
	}
	lin := &serviceIdentity{OS: "linux", Name: "remote-assist"}
	if got := strings.Join(serviceControl(lin, "is-active"), " "); got != "systemctl is-active remote-assist" {
		t.Errorf("linux is-active = %q", got)
	}
	if got := strings.Join(serviceControl(lin, "start"), " "); got != "systemctl start remote-assist.service" {
		t.Errorf("linux start = %q", got)
	}
}

func TestServiceActive(t *testing.T) {
	win := &serviceIdentity{OS: "windows"}
	for text, want := range map[string]bool{
		"STATE              : 4  RUNNING":       true,
		"STATE              : 2  START_PENDING": true,
		"STATE              : 1  STOPPED":       false,
		"":                                      false,
	} {
		if got := serviceActive(win, remoteExecResult{Stdout: text}); got != want {
			t.Errorf("windows active(%q) = %v, want %v", text, got, want)
		}
	}
	lin := &serviceIdentity{OS: "linux"}
	for text, want := range map[string]bool{"active\n": true, "inactive\n": false, "failed\n": false} {
		if got := serviceActive(lin, remoteExecResult{Stdout: text}); got != want {
			t.Errorf("linux active(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestDecodeCodeFile(t *testing.T) {
	var code upgradeCodeFile
	if err := decodeCodeFile(` {"code":"AB8UPYGBDX7C","server":"relay:8443","expiresAt":1796454089} `, &code); err != nil {
		t.Fatal(err)
	}
	if code.Code != "AB8UPYGBDX7C" || code.Server != "relay:8443" || code.ExpiresAt == 0 {
		t.Fatalf("code = %+v", code)
	}
	if err := decodeCodeFile("not json", &code); err == nil {
		t.Fatal("invalid JSON should error")
	}
}

// 服务模式升级必须让控制通道活过服务重启：过渡 share 由 upgrade-stage --controller
// 以普通 --new-instance 身份启动，不能带服务标记（否则与服务重启后的 share 抢持久
// ClientID、并等待一把永远不会由服务交出的实例锁）。
func TestServiceTransitionUsesPlainNewInstance(t *testing.T) {
	probe := remoteProcessProbe{
		OS: "windows", Exe: `C:\x\remote.exe`, Arch: "amd64",
		Argv: []string{`C:\x\remote.exe`, "service", "run", "--", "share", "--service-managed", "--code-file", `C:\d\code.json`},
	}
	if detectServiceIdentity(probe) == nil {
		t.Fatal("expected service identity")
	}
	// 服务控制只走 sc/systemctl，绝不借 upgrade helper 去停服务。
	if strings.Contains(strings.Join(serviceControl(&serviceIdentity{OS: "windows", Name: "S"}, "stop"), " "), "upgrade") {
		t.Fatal("service control must not invoke the upgrade helper")
	}
}

// codeFileBaseline 必须原样返回：旧文件自己的 mtime 不能被当成"新码"（严格晚于才有效），
// 也不能放宽——服务 share 重启后可能沿用原码（持久 ClientID），内容比对不是判据。
func TestCodeFileBaseline(t *testing.T) {
	const ticks = int64(5 * 10_000_000)
	if got := codeFileBaseline(ticks); got != ticks {
		t.Fatalf("baseline = %d, want %d", got, ticks)
	}
	if got := codeFileBaseline(1_790_000_000); got != 1_790_000_000 {
		t.Fatalf("linux baseline = %d, want unchanged", got)
	}
	if codeFileBaseline(0) != 0 {
		t.Fatal("missing code file baseline should stay 0")
	}
}

// Linux 的自定义 unit 名只能从 cgroup 读；user@ 是用户管理器，不能当成服务名。
func TestParseSystemdUnit(t *testing.T) {
	cases := map[string]string{
		"0::/system.slice/remote-assist.service":                                 "remote-assist",
		"0::/system.slice/custom-name.service":                                   "custom-name",
		"0::/user.slice/user-1000.slice/user@1000.service/app.slice/rat.service": "rat",
		"0::/user.slice/user-1000.slice/session-2.scope":                         "",
		"1:name=systemd:/system.slice/remote-assist.service":                     "remote-assist",
		"": "",
	}
	for in, want := range cases {
		if got := parseSystemdUnit(in); got != want {
			t.Errorf("parseSystemdUnit(%q) = %q, want %q", in, got, want)
		}
	}
}

// systemctl is-active 在非 active 状态退出码非零；状态词在 stdout 里，必须照常判定，
// 否则「等它停下」永远等不到（回滚路径会卡满超时）。
func TestServiceStateAnswer(t *testing.T) {
	lin := &serviceIdentity{OS: "linux"}
	if !serviceStateAnswer(lin, remoteExecResult{ExitCode: 3, Stdout: "inactive\n"}, errors.New("exit code 3")) {
		t.Fatal("inactive stdout must be treated as a usable state answer")
	}
	if serviceStateAnswer(lin, remoteExecResult{Error: "executable not found"}, errors.New("not found")) {
		t.Fatal("empty stdout with an error is not a state answer")
	}
	win := &serviceIdentity{OS: "windows"}
	if serviceStateAnswer(win, remoteExecResult{ExitCode: 1}, errors.New("sc failed")) {
		t.Fatal("windows query failure is not a state answer")
	}
	if !serviceStateAnswer(win, remoteExecResult{}, nil) {
		t.Fatal("successful query is a state answer")
	}
}

// 服务重启后沿用原码（relay 复用会话）是成功路径，不能被内容比对判成失败。
func TestParseServiceCodeAcceptsReusedCode(t *testing.T) {
	raw := `{"code":"AB8UPYGBDX7C","server":"relay:8443"}`
	// 旧码本身：mtime 等于基准 → 不是新写入。
	if _, ok := parseServiceCode(raw, 100, 100); ok {
		t.Fatal("stale file must not be accepted")
	}
	// 新 share 重写了文件但沿用同一个码 → 必须接受。
	if code, ok := parseServiceCode(raw, 101, 100); !ok || code.Code != "AB8UPYGBDX7C" {
		t.Fatalf("reused code after rewrite must be accepted, got %+v ok=%v", code, ok)
	}
	// 无效内容不接受。
	if _, ok := parseServiceCode("not json", 101, 100); ok {
		t.Fatal("invalid content must not be accepted")
	}
	if _, ok := parseServiceCode(`{"code":""}`, 101, 100); ok {
		t.Fatal("empty code must not be accepted")
	}
}

// TestRestartServiceForUpgradeWindowsFullRestartAndFallback 验证 Windows 服务模式升级通过过渡通道
// 优先执行完整 sc stop → sc start（让 Session 0 父进程一并退出释放旧 exe 占用，无需重启后删除）；
// 若 sc stop 失败且服务仍运行，则降级回仅杀旧子进程由 SCM 监管重拉。
func TestRestartServiceForUpgradeWindowsFullRestartAndFallback(t *testing.T) {
	svc := &serviceIdentity{OS: "windows", Name: "RemoteAssistShare"}

	// 1) 正常路径：sc stop → query STOP_PENDING → query STOPPED → sc start → query START_PENDING → query RUNNING。
	// 严格验证 STOP_PENDING 绝不会被误判为已停止而提前发 sc start。
	client, srv := newFakeClient()
	defer client.Close()
	remote := &fakeRemote{}
	phase := "running"
	stopQueries := 0
	startQueries := 0
	remote.serve(srv, func(name string, argv []string) (string, string) {
		if name != "exec" || len(argv) < 2 {
			return "", "unexpected"
		}
		if argv[0] == "sc.exe" {
			switch argv[1] {
			case "stop":
				phase = "stop_pending"
				return execResult(""), ""
			case "start":
				if phase != "stopped" {
					return "", "ERROR_SERVICE_ALREADY_RUNNING (still " + phase + ")"
				}
				phase = "start_pending"
				return execResult(""), ""
			case "query":
				switch phase {
				case "stop_pending":
					stopQueries++
					if stopQueries >= 2 {
						phase = "stopped"
						return execResult("STATE              : 1  STOPPED\n"), ""
					}
					return execResult("STATE              : 3  STOP_PENDING\n"), ""
				case "stopped":
					return execResult("STATE              : 1  STOPPED\n"), ""
				case "start_pending":
					startQueries++
					if startQueries >= 2 {
						phase = "running"
						return execResult("STATE              : 4  RUNNING\n"), ""
					}
					return execResult("STATE              : 2  START_PENDING\n"), ""
				default:
					return execResult("STATE              : 4  RUNNING\n"), ""
				}
			}
		}
		return "", "unexpected cmd " + strings.Join(argv, " ")
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := restartServiceForUpgrade(ctx, client, svc, 4242); err != nil {
		t.Fatalf("完整重启应等待 STOP_PENDING/START_PENDING 过渡态并成功: %v", err)
	}
	if stopQueries < 2 || startQueries < 2 {
		t.Fatalf("未完整轮询过渡态: stopQueries=%d startQueries=%d", stopQueries, startQueries)
	}
	var sawStop, sawStart, sawKill bool
	for _, c := range remote.snapshot() {
		cmd := strings.Join(c.Argv, " ")
		if cmd == "sc.exe stop RemoteAssistShare" {
			sawStop = true
		}
		if cmd == "sc.exe start RemoteAssistShare" {
			sawStart = true
		}
		if strings.HasPrefix(cmd, "taskkill ") {
			sawKill = true
		}
	}
	if !sawStop || !sawStart || sawKill {
		t.Fatalf("Windows 过渡通道重启应走完整 stop+start 而非 taskkill: stop=%v start=%v kill=%v", sawStop, sawStart, sawKill)
	}

	// 2) 降级路径：sc stop 被拒且服务仍运行 → 降级为 taskkill 结束旧子进程由监管重拉。
	client2, srv2 := newFakeClient()
	defer client2.Close()
	remote2 := &fakeRemote{}
	remote2.serve(srv2, func(name string, argv []string) (string, string) {
		if name != "exec" || len(argv) < 2 {
			return "", "unexpected"
		}
		if argv[0] == "sc.exe" {
			if argv[1] == "stop" {
				return "", "access denied"
			}
			if argv[1] == "query" {
				return execResult("STATE              : 4  RUNNING\n"), ""
			}
		}
		if argv[0] == "taskkill" {
			return execResult(""), ""
		}
		return "", "unexpected cmd " + strings.Join(argv, " ")
	})
	if err := restartServiceForUpgrade(ctx, client2, svc, 4242); err != nil {
		t.Fatalf("stop 失败时应平滑降级为杀子进程重启: %v", err)
	}
	sawKill = false
	for _, c := range remote2.snapshot() {
		if len(c.Argv) > 0 && c.Argv[0] == "taskkill" {
			sawKill = true
		}
	}
	if !sawKill {
		t.Fatal("降级路径应调用 taskkill 结束旧子进程")
	}
}
