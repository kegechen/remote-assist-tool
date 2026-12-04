package main

import (
	"strings"
	"testing"
)

func TestValidServiceName(t *testing.T) {
	for _, name := range []string{"remote-assist", "RemoteAssist2", "a", "a_b-c.d"} {
		if err := validServiceName(name); err != nil {
			t.Errorf("validServiceName(%q) = %v, want nil", name, err)
		}
	}
	for _, name := range []string{
		"", ".hidden", "trailing.", "../evil", "a/b", `a\b`, "has space", "has\ttab",
		"plain.service", strings.Repeat("x", 129), "带中文", "semi;colon",
	} {
		if err := validServiceName(name); err == nil {
			t.Errorf("validServiceName(%q) = nil, want error", name)
		}
	}
}

func TestValidServiceUserName(t *testing.T) {
	for _, name := range []string{"alice", "root", "_svc", "user.name-2"} {
		if err := validServiceUserName(name); err != nil {
			t.Errorf("validServiceUserName(%q) = %v, want nil", name, err)
		}
	}
	for _, name := range []string{"", "a b", "a\tb", "a/b", `a\b`, "a\nb", "用户"} {
		if err := validServiceUserName(name); err == nil {
			t.Errorf("validServiceUserName(%q) = nil, want error", name)
		}
	}
}

func TestDefaultDataPathsFor(t *testing.T) {
	code, log := defaultDataPathsFor("/home/alice")
	wantCode := "/home/alice/.remote_assist/assist_code.json"
	wantLog := "/home/alice/.remote_assist/share.log"
	if code != wantCode || log != wantLog {
		t.Errorf("defaultDataPathsFor = (%q, %q), want (%q, %q)", code, log, wantCode, wantLog)
	}
}

func TestSystemdExecArg(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"share", "share"},
		{"/usr/bin/remote", "/usr/bin/remote"},
		{"host:8443", "host:8443"},
		{"--enable-desktop", "--enable-desktop"},
		{"", `""`},
		{`has space`, `"has space"`},
		{`say "hi"`, `"say \"hi\""`},
		{`back\slash`, `"back\\slash"`},
		{`tab	end`, `"tab\tend"`},
		// $ 与 % 会被 systemd 展开（变量/specifier），必须引号+双写。
		{`/pa$th`, `"/pa$$th"`},
		{`50%off`, `"50%%off"`},
	}
	for _, c := range cases {
		if got := systemdExecArg(c.in); got != c.want {
			t.Errorf("systemdExecArg(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestSystemdExecArgRoundTripDollarPercent(t *testing.T) {
	// 含 $/% 的参数经过转义与逆向解析必须还原原值。
	for _, arg := range []string{`/pa$th`, `50%off`, `a$b%c d`, `$HOME`, `%%h`} {
		line := joinExecArgs([]string{"share", "--code-file", arg})
		back := splitExecLine(line)
		if len(back) != 3 || back[2] != arg {
			t.Errorf("round trip %q: got %v", arg, back)
		}
	}
}

func TestPickWaylandSocketFrom(t *testing.T) {
	cases := []struct {
		entries []string
		want    string
	}{
		{[]string{"wayland-0"}, "wayland-0"},
		{[]string{"wayland-1.lock", "wayland-1"}, "wayland-1"},
		{[]string{"treeland.socket", "wayland-2"}, "wayland-2"},
		{[]string{"treeland.socket", "pulse.sock"}, "treeland.socket"},
		{[]string{"pulse.sock", "dbus-1"}, ""},
		{nil, ""},
	}
	for _, c := range cases {
		if got := pickWaylandSocketFrom(c.entries); got != c.want {
			t.Errorf("pickWaylandSocketFrom(%v) = %q, want %q", c.entries, got, c.want)
		}
	}
}

func TestBuildSystemdUnit(t *testing.T) {
	cfg := serviceUnitConfig{
		Name:     "remote-assist",
		ExePath:  "/home/alice/src/remote-assist-cli-linux-arm64",
		UserName: "alice",
		HomeDir:  "/home/alice",
		Env: [][2]string{
			{"XDG_RUNTIME_DIR", "/run/user/1000"},
			{"WAYLAND_DISPLAY", "wayland-0"},
		},
		ShareArgs: serviceShareArgs("", true, "/home/alice/.remote_assist/assist_code.json", "/home/alice/.remote_assist/share.log", []string{"--p2p", "disabled"}),
	}
	unit, err := buildSystemdUnit(cfg)
	if err != nil {
		t.Fatalf("buildSystemdUnit: %v", err)
	}
	for _, want := range []string{
		"[Unit]",
		"Description=remote-assist share service",
		"After=network-online.target graphical.target",
		"StartLimitIntervalSec=30",
		"StartLimitBurst=5",
		"[Service]",
		"Type=simple",
		"User=alice",
		`Environment="HOME=/home/alice"`,
		`Environment="XDG_RUNTIME_DIR=/run/user/1000"`,
		`Environment="WAYLAND_DISPLAY=wayland-0"`,
		"WorkingDirectory=/home/alice",
		"ExecStart=/home/alice/src/remote-assist-cli-linux-arm64 share --new-instance --service-managed --enable-desktop",
		"--code-file /home/alice/.remote_assist/assist_code.json",
		"--log-file /home/alice/.remote_assist/share.log",
		"--p2p disabled",
		"Restart=always",
		"RestartSec=3",
		"TimeoutStopSec=15",
		"[Install]",
		"WantedBy=graphical.target",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("unit missing %q\n---\n%s", want, unit)
		}
	}
	if !strings.HasSuffix(strings.TrimSpace(unit), "WantedBy=graphical.target") {
		t.Errorf("unit should end with WantedBy: \n%s", unit)
	}
}

func TestBuildSystemdUnitErrors(t *testing.T) {
	base := serviceUnitConfig{
		Name:      "remote-assist",
		ExePath:   "/usr/bin/remote",
		UserName:  "alice",
		HomeDir:   "/home/alice",
		ShareArgs: []string{"share", "--new-instance"},
	}
	if _, err := buildSystemdUnit(serviceUnitConfig{}); err == nil {
		t.Error("empty config should error")
	}
	bad := base
	bad.ExePath = ""
	if _, err := buildSystemdUnit(bad); err == nil {
		t.Error("empty exe path should error")
	}
	bad = base
	bad.UserName = ""
	if _, err := buildSystemdUnit(bad); err == nil {
		t.Error("empty user should error")
	}
	bad = base
	bad.ShareArgs = []string{"help"}
	if _, err := buildSystemdUnit(bad); err == nil {
		t.Error("non-share args should error")
	}
	bad = base
	bad.Name = "../evil"
	if _, err := buildSystemdUnit(bad); err == nil {
		t.Error("path-traversal name should error")
	}
}

func TestDetectGraphicalUserFromSessions(t *testing.T) {
	// 模拟 loginctl list-sessions --no-legend 的真实输出样式（UOS 机器）。
	out := "1563 1000 alice -     -    closing no -\n" +
		"3013 1000 alice seat0 tty5 active  no -\n" +
		"3454 1000 alice -     -    closing no -\n" +
		"6881 1000 alice -     -    active  no -\n"
	if got := detectGraphicalUserFromSessions(out); got != "alice" {
		t.Errorf("want seat0 active user alice, got %q", got)
	}

	// 只有无 seat 的 active 会话：退回任意 active。
	out2 := "6881 1000 alice -     -    active  no -\n" +
		"6882 1000 alice -     -    active  no -\n"
	if got := detectGraphicalUserFromSessions(out2); got != "alice" {
		t.Errorf("want any-active user alice, got %q", got)
	}

	// 全是 closing/idle：找不到返回空串。
	if got := detectGraphicalUserFromSessions("1 1000 bob - - closing no -\n"); got != "" {
		t.Errorf("want empty, got %q", got)
	}
	if got := detectGraphicalUserFromSessions(""); got != "" {
		t.Errorf("empty input should give empty user, got %q", got)
	}
	// 字段不足的行要被跳过而不是越界。
	if got := detectGraphicalUserFromSessions("only three fields\n"); got != "" {
		t.Errorf("short lines should be skipped, got %q", got)
	}
}

func TestIsLogFileSpecialValue(t *testing.T) {
	for _, v := range []string{"off", "OFF", " auto ", "Auto"} {
		if !isLogFileSpecialValue(v) {
			t.Errorf("isLogFileSpecialValue(%q) = false, want true", v)
		}
	}
	for _, v := range []string{"", "/var/log/share.log", "autolog", "offset"} {
		if isLogFileSpecialValue(v) {
			t.Errorf("isLogFileSpecialValue(%q) = true, want false", v)
		}
	}
}

func TestServiceShareArgs(t *testing.T) {
	got := serviceShareArgs("", true, "/h/a.json", "/h/s.log", nil)
	want := []string{"share", "--new-instance", serviceManagedFlag, "--enable-desktop",
		"--code-file", "/h/a.json", "--log-file", "/h/s.log"}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("serviceShareArgs all-on = %v, want %v", got, want)
	}

	got = serviceShareArgs("relay.example.test:8443", false, "", "", []string{"--transport", "tcp"})
	want = []string{"share", "--new-instance", serviceManagedFlag, "--server", "relay.example.test:8443", "--transport", "tcp"}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("serviceShareArgs selective = %v, want %v", got, want)
	}

	// server/codeFile/logFile 前后空白要被裁掉。
	got = serviceShareArgs("  relay:8443  ", true, " /h/a.json ", " /h/s.log ", nil)
	want = []string{"share", "--new-instance", serviceManagedFlag, "--enable-desktop",
		"--server", "relay:8443", "--code-file", "/h/a.json", "--log-file", "/h/s.log"}
	if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("serviceShareArgs trim = %v, want %v", got, want)
	}
}

func TestJoinExecArgsQuotes(t *testing.T) {
	got := joinExecArgs([]string{"share", "--code-file", "/tmp/a b.json"})
	want := "share --code-file " + `"/tmp/a b.json"`
	if got != want {
		t.Errorf("joinExecArgs = %q, want %q", got, want)
	}
}

func TestParseUnitCodeFile(t *testing.T) {
	unit, err := buildSystemdUnit(serviceUnitConfig{
		Name:     "remote-assist",
		ExePath:  "/home/alice/src/remote-assist-cli-linux-arm64",
		UserName: "alice",
		HomeDir:  "/home/alice",
		Env:      [][2]string{{"XDG_RUNTIME_DIR", "/run/user/1000"}},
		ShareArgs: serviceShareArgs("",
			true, "/home/alice/.remote_assist/assist_code.json",
			"/home/alice/.remote_assist/share.log", nil),
	})
	if err != nil {
		t.Fatalf("buildSystemdUnit: %v", err)
	}
	got := parseUnitCodeFile(unit)
	want := "/home/alice/.remote_assist/assist_code.json"
	if got != want {
		t.Errorf("parseUnitCodeFile = %q, want %q\nunit:\n%s", got, want, unit)
	}

	// --code-file= 值带空格的引号写法。
	line := `ExecStart=/usr/bin/remote share --code-file "/tmp/a b.json" --log-file=/tmp/s.log`
	if got := parseUnitCodeFile(line + "\n"); got != "/tmp/a b.json" {
		t.Errorf("quoted path = %q, want /tmp/a b.json", got)
	}
	// = 连写形式。
	if got := parseUnitCodeFile("ExecStart=/usr/bin/remote share --code-file=/tmp/c.json"); got != "/tmp/c.json" {
		t.Errorf("equals form = %q", got)
	}
	// 重复出现取最后一个（Go flag 后者覆盖语义）。
	if got := parseUnitCodeFile("ExecStart=/usr/bin/remote share --code-file=/tmp/first.json --code-file /tmp/last.json"); got != "/tmp/last.json" {
		t.Errorf("duplicate flags should keep the last, got %q", got)
	}
	// 没写 --code-file 返回空串。
	if got := parseUnitCodeFile("ExecStart=/usr/bin/remote share --new-instance"); got != "" {
		t.Errorf("no flag should be empty, got %q", got)
	}
}

func TestSplitExecLineRoundTrip(t *testing.T) {
	args := []string{"/usr/bin/remote", "share", "--code-file", "/tmp/a b.json", "--server", "h:8443", `q"uote`}
	line := joinExecArgs(args)
	back := splitExecLine(line)
	if strings.Join(back, "\x00") != strings.Join(args, "\x00") {
		t.Errorf("splitExecLine round trip: got %v, want %v (line %q)", back, args, line)
	}
}
