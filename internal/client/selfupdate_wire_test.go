package client

import (
	"fmt"
	"strings"
	"testing"

	"github.com/remote-assist/tool/internal/directory"
	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/selfupdate"
)

func wireRunner(t *testing.T, logs *[]string) *selfupdate.Runner {
	t.Helper()
	return selfupdate.New(selfupdate.Options{
		Mode:    selfupdate.ModeStage,
		Current: "v1.0.0",
		Dir:     t.TempDir(),
		Logf: func(f string, a ...any) {
			*logs = append(*logs, fmt.Sprintf(f, a...))
		},
		IsIdle: func() bool { return true },
	})
}

// TestSelfUpdateInfoDropsThirdParty 第三方节点下发的「可执行信息」必须整份丢掉：
// 下载链接会被换成官方地址，但校验和若沿用对方的值，等于允许对方产物通过校验。
func TestSelfUpdateInfoDropsThirdParty(t *testing.T) {
	info := proto.UpdateInfo{LatestVersion: "v1.1.0", DownloadURL: "https://evil.example/x-{os}-{arch}{ext}",
		SHA256: strings.Repeat("ab", 32), AutoUpdate: true}
	if got := selfUpdateInfo(&directory.Node{NodeCert: directory.NodeCert{Official: false}}, info); got.SHA256 != "" || got.AutoUpdate || got.LatestVersion != "" {
		t.Fatalf("third-party info must be dropped: %+v", got)
	}
	if got := selfUpdateInfo(nil, info); got.SHA256 != info.SHA256 || !got.AutoUpdate {
		t.Fatalf("explicit mode should pass through: %+v", got)
	}
	if got := selfUpdateInfo(&directory.Node{NodeCert: directory.NodeCert{Official: true}}, info); got.SHA256 != info.SHA256 {
		t.Fatalf("official node should pass through: %+v", got)
	}
}

// TestOfferedIgnoresThirdPartyDroppedInfo 与上一条配套：官方节点的公告会被 runner 接受并记录目标版本，
// 第三方节点丢空后的公告则不会触发下载。
func TestOfferedIgnoresThirdPartyDroppedInfo(t *testing.T) {
	official := proto.UpdateInfo{
		LatestVersion: "v1.1.0",
		DownloadURL:   "https://downloads.example.test/remote-assist-cli-{os}-{arch}{ext}",
		SHA256ByPlatform: map[string]string{
			"linux/amd64":   strings.Repeat("ab", 32),
			"darwin/arm64":  strings.Repeat("ab", 32),
			"windows/amd64": strings.Repeat("ab", 32),
			"linux/arm64":   strings.Repeat("ab", 32),
			"darwin/amd64":  strings.Repeat("ab", 32),
			"windows/arm64": strings.Repeat("ab", 32),
		},
		SHA256:     strings.Repeat("ab", 32),
		AutoUpdate: true,
	}
	var logs []string
	r := wireRunner(t, &logs)
	r.Offered(selfUpdateInfo(&directory.Node{NodeCert: directory.NodeCert{Official: true}}, official))
	if !strings.Contains(strings.Join(logs, "\n"), "发现新版本") {
		t.Fatalf("official offer should be accepted: %q", logs)
	}

	logs = nil
	r = wireRunner(t, &logs)
	r.Offered(selfUpdateInfo(&directory.Node{NodeCert: directory.NodeCert{Official: false}}, official))
	if strings.Contains(strings.Join(logs, "\n"), "发现新版本") {
		t.Fatalf("third-party offer must be ignored: %q", logs)
	}
}
