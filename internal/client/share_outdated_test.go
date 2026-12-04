package client

import (
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/p2p"
	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/update"
	"github.com/remote-assist/tool/internal/version"
)

// 低版本中继限时断开在 share 端的收尾行为：提示文案不带内部哨兵前缀；
// 协助码已过期时不原地空等，而是退避重连换新码。

// runServeRoundWithRelayLimit 用 net.Pipe 假 relay 驱动一轮 serveRound：
// 协助端接入（SessionReady）后 relay 下发 OUTDATED_RELAY_LIMIT 错误，返回 capture 的输出。
// prepare 在 serveRound 启动前对 ShareMode 做注入（如 reconnectHook）。
func runServeRoundWithRelayLimit(t *testing.T, expiresAt time.Time, prepare func(*ShareMode)) string {
	t.Helper()
	shareConn, relayConn := net.Pipe()
	client := &Client{
		config: &Config{},
		conn:   shareConn,
		enc:    json.NewEncoder(shareConn),
		dec:    json.NewDecoder(shareConn),
	}
	s := &ShareMode{client: client, code: "CODE1234", expiresAt: expiresAt}
	// 只验证 serveRound 收尾编排；避免启动永久 daemon goroutine。
	s.daemonOnce.Do(func() {})
	s.newP2PManager = func(p2p.P2PMode, string, string) shareP2PManager {
		return newFakeShareP2PManager(nil)
	}
	out := &syncBuf{}
	s.console = newTransferProgress(out, false, nil)
	if prepare != nil {
		prepare(s)
	}

	msg1, _ := proto.NewMessage(proto.MsgSessionReady, &proto.SessionReady{SessionID: "s1"})
	msg2, _ := proto.NewMessage(proto.MsgError, &proto.ErrorMessage{
		Code:    proto.ErrCodeOutdatedRelayLimit,
		Message: "客户端版本（v1.2.0）过低，本次中继会话已达 30 分钟 上限，已主动断开。请升级至 v1.3.0 及以上版本",
	})
	go func() {
		enc := json.NewEncoder(relayConn)
		_ = enc.Encode(msg1)
		_ = enc.Encode(msg2)
		// 保持管道打开直到测试收尾；serveRound 处理完 MsgError 即返回。
		time.Sleep(5 * time.Second)
		relayConn.Close()
	}()
	t.Cleanup(func() {
		shareConn.Close()
		relayConn.Close()
	})

	done := make(chan int, 1)
	go func() { done <- s.serveRound(0) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("serveRound 应在收到限时断开错误后返回")
	}
	return out.String()
}

// TestServeRoundRelayLimitNoticeShowsServerText relay 限时断开的警告只展示服务端文案，
// 内部哨兵错误串（outdated relay limit）不得出现在用户提示里。
func TestServeRoundRelayLimitNoticeShowsServerText(t *testing.T) {
	out := runServeRoundWithRelayLimit(t, time.Time{}, nil)
	if !strings.Contains(out, "已达 30 分钟") {
		t.Fatalf("应展示 relay 下发的限时文案: %q", out)
	}
	if strings.Contains(out, "outdated relay limit") {
		t.Fatalf("内部哨兵前缀不应出现在用户提示里: %q", out)
	}
	if !strings.Contains(out, "协助码仍有效") {
		t.Fatalf("协助码未过期时应原地等待新协助端: %q", out)
	}
}

// TestServeRoundRelayLimitExpiredCodeReconnects 限时断开时协助码已过期：
// 必须重连换新码，不能原地提示「协助码仍有效」空等——旧码下新协助端 join 不进来。
func TestServeRoundRelayLimitExpiredCodeReconnects(t *testing.T) {
	reconnected := make(chan struct{}, 1)
	out := runServeRoundWithRelayLimit(t, time.Now().Add(-time.Hour), func(s *ShareMode) {
		s.reconnectHook = func() { reconnected <- struct{}{} }
	})
	if strings.Contains(out, "协助码仍有效") {
		t.Fatalf("协助码已过期时不应提示原地等待: %q", out)
	}
	if !strings.Contains(out, "重连") {
		t.Fatalf("协助码已过期时应提示重连换新码: %q", out)
	}
	select {
	case <-reconnected:
	case <-time.After(2 * time.Second):
		t.Fatal("协助码已过期时应触发重连换新码")
	}
}

// TestRegisterDeprecatedNoticeKeepsUpdateHint relay 下发弃用提醒时，常规「有新版本」
// 提示不得被永久吞掉：两个提示独立判断（注释声称互不吞掉，实现却用了 else-if）。
func TestRegisterDeprecatedNoticeKeepsUpdateHint(t *testing.T) {
	orig := version.Version
	t.Cleanup(func() { version.Version = orig })
	version.Version = "v1.0.1"

	f := startRegRelay(t, func(proto.RegisterRequest) *proto.Message {
		msg, _ := proto.NewMessage(proto.MsgRegisterResponse, &proto.RegisterResponse{
			Code:       "X000000001",
			CodeSticky: true,
			// 弃用提醒持续下发（客户端还没升级，每次注册都会带）。
			UpdateInfo: proto.UpdateInfo{
				LatestVersion:    "v1.4.1",
				DownloadURL:      update.DefaultDownloadURL,
				ReleasePage:      update.DefaultReleasePage,
				DeprecatedNotice: "当前客户端版本（v1.0.1）过低，旧版本即将停止服务，请尽快升级至 v1.3.0 及以上版本",
			},
		})
		return msg
	})
	s, out, _ := nodeShareEnv(t, nil, nil, f.addr)
	reconnect5s(t, s)

	got := out.String()
	if !strings.Contains(got, "即将停止服务") {
		t.Fatalf("应展示弃用提醒: %s", got)
	}
	if !strings.Contains(got, "发现新版本") {
		t.Fatalf("弃用提醒不应吞掉带下载链接的新版本提示: %s", got)
	}
}
