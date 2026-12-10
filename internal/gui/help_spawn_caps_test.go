package gui

import (
	"strings"
	"testing"

	"github.com/remote-assist/tool/internal/proto"
)

// TestHelpSpawnEnvAdvertiseFrontendCaps 锁定 B1 的修法：GUI 拉起的 help 子进程必须被显式
// 告知"本 GUI 携带的页面支持哪些流能力"。否则会被 cli 的静态能力表替页面表态，出现
// 「新 cli + 旧页面」错配，share 发出旧页面不认识的 RATC 帧把旧页面打黑屏。
//
// 能力声明必须走**环境变量**而不是命令行旗标：flag.ExitOnError 遇到旧 cli 不认识的旗标会
// 直接 os.Exit(2)，于是「新 GUI + 旧 cli」（自升级只换 cli）一旦带了新旗标就每次启动即退出。
// 这里同时断言命令行参数里**没有**这类旗标，防止有人又改回并引入该回归。
func TestHelpSpawnEnvAdvertiseFrontendCaps(t *testing.T) {
	env := helpSpawnEnv()
	if len(env) != 1 {
		t.Fatalf("helpSpawnEnv 应恰好给出一条环境变量，实际 %v", env)
	}
	name, val, ok := strings.Cut(env[0], "=")
	if !ok || name != frontendCapsEnv {
		t.Fatalf("环境变量名应为 %s，实际 %q", frontendCapsEnv, env[0])
	}
	if !strings.Contains(val, proto.CapDeskCursor) {
		t.Fatalf("%s 必须声明 desk_cursor（本 GUI 的页面支持 RATC），实际 %q", frontendCapsEnv, val)
	}

	// 命令行参数里不得出现能力 flag：旧 cli 会因未知旗标 ExitOnError 退出。
	args := helpSpawnArgs("relay.example:8443", "")
	for _, a := range args {
		if a == "--frontend-caps" || strings.Contains(a, "desk_cursor") {
			t.Fatalf("能力声明不能走命令行旗标（旧 cli 会 ExitOnError），实际 %v", args)
		}
	}
	hasServer := false
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--server" && args[i+1] == "relay.example:8443" {
			hasServer = true
		}
	}
	if !hasServer {
		t.Fatalf("--server 丢失，实际 %v", args)
	}
}

// TestHelpSpawnArgsNoServerNil 确认两者都没填时命令行参数为空（自动模式，不带 server 的
// connect 按协助码找节点），能力仍在环境变量里。
func TestHelpSpawnArgsNoServerNil(t *testing.T) {
	if args := helpSpawnArgs("", ""); len(args) != 0 {
		t.Fatalf("两者都没填时不应带任何命令行参数，实际 %v", args)
	}
}
