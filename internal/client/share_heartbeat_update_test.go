package client

import (
	"runtime"
	"strings"
	"testing"

	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/selfupdate"
)

// TestShareHandleRelayHeartbeatOffersSelfUpdate 验证 share 收到 relay 心跳附带的 UpdateInfo
// 时能将其投递给 selfupdate.Runner；无 UpdateInfo 的普通心跳无副作用。
func TestShareHandleRelayHeartbeatOffersSelfUpdate(t *testing.T) {
	var logs []string
	runner := selfupdate.New(selfupdate.Options{
		Mode:    selfupdate.ModeAuto,
		Current: "v1.6.0",
		Dir:     t.TempDir(),
		Logf: func(format string, args ...any) {
			logs = append(logs, format)
		},
	})
	s := &ShareMode{selfUpdate: runner}

	// 普通心跳不触发任何自升级日志。
	plain, err := proto.NewMessage(proto.MsgHeartbeat, &proto.Heartbeat{Timestamp: 1})
	if err != nil {
		t.Fatal(err)
	}
	s.handleRelayHeartbeat(plain)
	if len(logs) != 0 {
		t.Fatalf("plain heartbeat should not trigger selfupdate, got %v", logs)
	}

	// 带 UpdateInfo 的心跳应投递给 Runner（触发「发现新版本 ...」日志）。
	plat := runtime.GOOS + "/" + runtime.GOARCH
	withInfo, err := proto.NewMessage(proto.MsgHeartbeat, &proto.Heartbeat{
		Timestamp: 2,
		UpdateInfo: &proto.UpdateInfo{
			LatestVersion: "v1.8.1",
			DownloadURL:   "https://mirror.example/v1.8.1/remote-assist-cli-{os}-{arch}{ext}",
			AutoUpdate:    true,
			SHA256ByPlatform: map[string]string{
				plat: strings.Repeat("a", 64),
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.handleRelayHeartbeat(withInfo)
	if len(logs) == 0 || !strings.Contains(logs[0], "发现新版本") {
		t.Fatalf("heartbeat with update_info should offer to runner, got logs=%v", logs)
	}
}
