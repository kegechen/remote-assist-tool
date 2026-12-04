package main

import (
	"reflect"
	"strings"
	"testing"
)

func TestUpgradedShareArgsPreservesPolicyAndReplacesManagedFlags(t *testing.T) {
	got, err := upgradedShareArgs([]string{
		"/opt/remote", "share", "--server", "old:1", "--root=/srv/app",
		"--allow-exec", "sh,cat", "--new-instance", "--code-file=/tmp/old.json", "--p2p", "disabled", "--unsafe-full-system",
	}, "new:8443", "/tmp/new.json")
	if err != nil {
		t.Fatal(err)
	}
	// old 的 --code-file 作为 --code-file-mirror 保留，让宿主原路径升级后继续刷新。
	want := []string{"share", "--root=/srv/app", "--allow-exec", "sh,cat", "--new-instance", "--p2p", "disabled", "--unsafe-exec", "--server", "new:8443", "--code-file", "/tmp/new.json", "--code-file-mirror", "/tmp/old.json", upgradeSuccessorFlag}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestUpgradedShareArgsOmitsMirrorWhenOldHadNoCodeFile(t *testing.T) {
	got, err := upgradedShareArgs([]string{"/opt/remote", "share", "--root=/srv/app"}, "new:8443", "/tmp/new.json")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"share", "--root=/srv/app", "--relay-hint", "new:8443", "--code-file", "/tmp/new.json", upgradeSuccessorFlag}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

// 链式升级：old 本身已是升级产物，真宿主路径在 --code-file-mirror，--code-file 是上次
// 的临时路径。再升级必须把真宿主路径继续带下去，而不是把临时路径当宿主路径。
func TestUpgradedShareArgsCarriesForwardHostMirror(t *testing.T) {
	got, err := upgradedShareArgs([]string{
		"/opt/remote", "share", upgradeSuccessorFlag, "--code-file", "/tmp/up-A/code.json", "--code-file-mirror", "/host/c.json",
	}, "new:8443", "/tmp/up-B/code.json")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"share", "--relay-hint", "new:8443", "--code-file", "/tmp/up-B/code.json", "--code-file-mirror", "/host/c.json", upgradeSuccessorFlag}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestUpgradedShareArgsHandlesNoArgumentShare(t *testing.T) {
	got, err := upgradedShareArgs([]string{"/opt/remote"}, "relay:8443", "/tmp/code.json")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"share", "--relay-hint", "relay:8443", "--code-file", "/tmp/code.json", upgradeSuccessorFlag}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestUpgradedShareArgsRejectsStandalone(t *testing.T) {
	for _, flag := range []string{"--standalone", "--standalone=true", "--standalone=1", "--no-auth", "--no-auth=T"} {
		if _, err := upgradedShareArgs([]string{"remote", "share", flag}, "relay:8443", "/tmp/code.json"); err == nil {
			t.Fatalf("expected %s to be rejected", flag)
		}
	}
}

func TestUpgradedShareArgsPreservesExplicitFalseStandaloneFlags(t *testing.T) {
	got, err := upgradedShareArgs([]string{
		"remote", "share", "--standalone=false", "--no-auth=0", "--root", "/srv/app",
	}, "relay:8443", "/tmp/code.json")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"share", "--standalone=false", "--no-auth=0", "--root", "/srv/app", "--relay-hint", "relay:8443", "--code-file", "/tmp/code.json", upgradeSuccessorFlag}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

func TestUpgradedShareArgsRejectsInvalidExplicitBool(t *testing.T) {
	if _, err := upgradedShareArgs([]string{"remote", "share", "--standalone=maybe"}, "relay:8443", "/tmp/code.json"); err == nil {
		t.Fatal("expected invalid boolean value to be rejected")
	}
}

// TestUpgradedShareArgsPreservesMinProto 热升级必须原样带上 --min-proto。
//
// 丢了它的后果正是本次兼容改动要避免的那个场景：用户为了迁就旧 help 才开了兼容模式，
// share 一次热升级之后悄悄回到默认的"拒绝 v1"，于是"升级完就连不上了"。
// 目前它是靠 upgradedShareArgs 的默认分支透传的——没有任何一行代码显式提到它，
// 所以用测试钉住，免得将来有人收紧透传规则时顺手把它滤掉。
func TestUpgradedShareArgsPreservesMinProto(t *testing.T) {
	for _, form := range [][]string{
		{"--min-proto", "1"},
		{"--min-proto=1"},
	} {
		args := append([]string{"remote", "share"}, form...)
		got, err := upgradedShareArgs(args, "relay:8443", "/tmp/code.json")
		if err != nil {
			t.Fatal(err)
		}
		want := append(append([]string{"share"}, form...),
			"--relay-hint", "relay:8443", "--code-file", "/tmp/code.json", upgradeSuccessorFlag)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("form %v: got %#v, want %#v", form, got, want)
		}
	}
}

// 升级后的 share 没有可见控制台，远程桌面的知情提示被协助方看不到，所以不能把
// --enable-desktop 带过去：升级后远程桌面一律关闭。
func TestUpgradedShareArgsDropsEnableDesktop(t *testing.T) {
	for _, flag := range []string{"--enable-desktop", "-enable-desktop", "--enable-desktop=true", "-enable-desktop=1", "--enable-desktop=false"} {
		got, err := upgradedShareArgs([]string{"/opt/remote", "share", flag, "--root=/srv/app"}, "new:8443", "/tmp/new.json")
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"share", "--root=/srv/app", "--relay-hint", "new:8443", "--code-file", "/tmp/new.json", upgradeSuccessorFlag}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: got %#v, want %#v", flag, got, want)
		}
	}
	if isEnableDesktopFlag("--enable-desktop-x") || isEnableDesktopFlag("enable-desktop") {
		t.Fatal("不应误伤相似参数或位置参数")
	}
}

// 服务模式升级的过渡 share：普通 --new-instance，剥掉服务标记与继任者标记、不写宿主
// code-file（那是服务 share 的码来源）、换掉服务日志文件，且不参与实例锁交接。
// 自升级参数也要剥掉：过渡 share 只活几分钟，替换自己所在的候选文件会和升级事务打架。
func TestUpgradedShareArgsServiceController(t *testing.T) {
	got, err := upgradedShareArgsWith([]string{
		"/opt/remote", "share", "--new-instance", "--service-managed", "--enable-desktop",
		"--server", "old:1", "--code-file", "/srv/assist_code.json", "--log-file", "/srv/share.log",
		"--self-update", "auto",
	}, "new:8443", "/tmp/up/code.json", "/tmp/up/controller.log", true)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"share", "--new-instance", "--enable-desktop", "--server", "new:8443",
		"--code-file", "/tmp/up/code.json", "--log-file", "/tmp/up/controller.log",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
	for _, a := range got {
		switch {
		case a == "--service-managed":
			t.Fatal("transition share must not be service-managed (would share the service's persistent ClientID)")
		case a == upgradeSuccessorFlag:
			t.Fatal("transition share must not wait for the service instance lock")
		case a == "--code-file-mirror":
			t.Fatal("transition share must not overwrite the service's host code file")
		case a == "--self-update":
			t.Fatal("transition share must not self-update its own candidate file")
		}
	}
}

// 普通（非过渡）升级继续透传 --self-update：升级后的 share 应保留安装时的自升级档位。
func TestUpgradedShareArgsKeepsSelfUpdateForNormalUpgrade(t *testing.T) {
	for _, form := range [][]string{
		{"--self-update", "auto"},
		{"--self-update=stage"},
	} {
		args := append([]string{"/opt/remote", "share"}, form...)
		got, err := upgradedShareArgs(args, "relay:8443", "/tmp/c.json")
		if err != nil {
			t.Fatal(err)
		}
		want := append(append([]string{"share"}, form...),
			"--relay-hint", "relay:8443", "--code-file", "/tmp/c.json", upgradeSuccessorFlag)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("form %v: got %#v, want %#v", form, got, want)
		}
	}
}

// 过渡 share 的 old 命令行里没有 --new-instance 时补上：它绝不能以普通实例身份参与
// （或占用）手工 share 的单实例锁。
func TestUpgradedShareArgsServiceControllerAddsNewInstance(t *testing.T) {
	got, err := upgradedShareArgsWith([]string{"/opt/remote", "share", "--root=/srv/app"}, "relay:8443", "/tmp/c.json", "", true)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"share", "--root=/srv/app", "--relay-hint", "relay:8443", "--code-file", "/tmp/c.json", "--new-instance"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

// 普通（非过渡）升级仍原样透传 --log-file，升级后的 share 继续写同一个日志。
// 空格写法（--log-file <路径>）与 =value 写法都要只透传一次：case 分支里的 append
// 若是 break 而不是 continue，会再落到底部的透传 append 上，重复两次。
func TestUpgradedShareArgsKeepsLogFileForNormalUpgrade(t *testing.T) {
	for _, form := range [][]string{
		{"--log-file=/srv/share.log"},
		{"--log-file", "/srv/share.log"},
	} {
		args := append([]string{"/opt/remote", "share"}, form...)
		got, err := upgradedShareArgs(args, "relay:8443", "/tmp/c.json")
		if err != nil {
			t.Fatal(err)
		}
		want := append([]string{"share"}, form...)
		want = append(want, "--relay-hint", "relay:8443", "--code-file", "/tmp/c.json", upgradeSuccessorFlag)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("form %v: got %#v, want %#v", form, got, want)
		}
	}
}

// 旧进程是自动模式（没写 --server）：新进程也是自动模式，只是先试旧进程所在的节点（spec 6.3）。
// 写 --server 会把它变成显式模式，从此不再按节点列表选节点。链式升级时上一次的 --relay-hint 换成这次的。
func TestUpgradedShareArgsAutoModeUsesRelayHint(t *testing.T) {
	for _, form := range [][]string{
		nil,
		{"--relay-hint", "old:8443"},
		{"--relay-hint=old:8443"},
	} {
		args := append([]string{"/opt/remote", "share", "--root=/srv/app"}, form...)
		got, err := upgradedShareArgs(args, "relay-w.example.test:8443", "/tmp/new.json")
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"share", "--root=/srv/app", "--relay-hint", "relay-w.example.test:8443", "--code-file", "/tmp/new.json", upgradeSuccessorFlag}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("form %v: got %#v, want %#v", form, got, want)
		}
	}
}

// 旧进程写了 --server（各种写法）：显式模式，照旧写 --server，不带 --relay-hint。
func TestUpgradedShareArgsExplicitServerStaysExplicit(t *testing.T) {
	for _, form := range [][]string{
		{"--server", "old:1"},
		{"--server=old:1"},
		{"-server", "old:1"},
		{"-server=old:1"},
		{"--server", "old:1", "--relay-hint", "stale:8443"},
	} {
		args := append([]string{"/opt/remote", "share"}, form...)
		got, err := upgradedShareArgs(args, "new:8443", "/tmp/new.json")
		if err != nil {
			t.Fatal(err)
		}
		last := map[string]string{}
		for i := 0; i+1 < len(got); i++ {
			switch got[i] {
			case "--server", "-server", "--relay-hint":
				last[got[i]] = got[i+1]
			}
		}
		if last["--server"] != "new:8443" {
			t.Errorf("form %v: got %#v，最后的 --server 应为 new:8443", form, got)
		}
		for _, a := range got {
			if a == "--relay-hint" || strings.HasPrefix(a, "--relay-hint=") {
				t.Errorf("form %v: got %#v，显式模式不该带 --relay-hint", form, got)
			}
		}
	}
}
