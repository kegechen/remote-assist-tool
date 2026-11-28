package client

import (
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/p2p"
	"github.com/remote-assist/tool/internal/proto"
)

// 「服务暂时不可用」（proto.ErrJoinUnavailable）：relay 暂停新加入时对所有 join 一律回它，
// 不论协助码对错。协助端要把它当成「稍后重试」，而不是协助码错误或网络问题：
//   - MCP connect 原样上报，不带 join failed 前缀；
//   - 节点列表的过渡期回退不去默认节点再试（见 help_nodes_test.go）；
//   - 续会话重连不计入「连续被拒就放弃」，按普通失败退避到时间窗用完。

// relay 回暂停标记时，MCP connect 原样报「服务暂时不可用」，不带 join failed 前缀
// （那会被界面与 agent 的文本分类当成协助码错误，引导用户去核对码或换码）。
func TestBootstrapConnectUnavailableError(t *testing.T) {
	f := startJoinRelay(t, joinRejected(proto.ErrJoinUnavailable))
	b := NewHelpMCPBootstrap(nodeHelpConfig(t, f.addr))
	if _, err := mcpConnect(t, b, `{"code":"W23456789ABC"}`); !errors.Is(err, ErrJoinUnavailable) {
		t.Fatalf("connect = %v，期望 ErrJoinUnavailable", err)
	} else if got := err.Error(); got != ErrJoinUnavailable.Error() || strings.Contains(got, "join failed") {
		t.Fatalf("connect 错误应原样是 %q（不带 join failed 前缀），实际 %q", ErrJoinUnavailable.Error(), got)
	}
}

// 续会话重连遇到暂停标记不算被拒：relay 暂停期间没有为它计失败，协助端按普通失败退避，
// 在整个续会话时间窗内一直重试；若误计入被拒，resumeMaxRejectedJoins（4 次）就会在几秒内
// 提前拆会话。时间参数（时间窗 20 秒、重试上限 1 秒）由 p2p_survive_test.go 的 init 统一调小。
func TestResumeKeepsRetryingWhileUnavailable(t *testing.T) {
	var paused atomic.Bool
	f := startJoinRelay(t, func(proto.JoinRequest) *proto.JoinResponse {
		if paused.Load() {
			return &proto.JoinResponse{Success: false, Error: proto.ErrJoinUnavailable}
		}
		return &proto.JoinResponse{Success: true, SessionID: "ses-test"}
	})
	b := NewHelpMCPBootstrap(nodeHelpConfig(t, f.addr))
	if _, err := mcpConnect(t, b, `{"code":"W23456789ABC"}`); err != nil {
		t.Fatal(err)
	}
	paused.Store(true)

	l := activeLink(b)
	// 一对回环 UDP 隧道充当「P2P 直连」：help 侧这端登记给 link，对端把收到的包原样回声
	// （share 在隧道上对每个心跳都回一个），再由读循环把回应转成探活回应。
	c1, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	c2, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	mine, theirs := p2p.NewUDPTunnel(c1, c2.LocalAddr().(*net.UDPAddr)), p2p.NewUDPTunnel(c2, c1.LocalAddr().(*net.UDPAddr))
	t.Cleanup(func() { mine.Close(); theirs.Close() })
	pc := NewP2PConn(mine)
	l.p2pConn.Store(pc)
	go func() { // 隧道读循环：控制消息（探活回应）转交 link，同 upgradeToP2P
		for {
			msg, err := pc.ReadMessage()
			if err != nil {
				return
			}
			l.consumeP2PControl(msg)
		}
	}()
	go func() { // 对端：原样回声收到的每个包
		buf := make([]byte, 64*1024)
		for {
			n, err := theirs.Read(buf)
			if err != nil {
				return
			}
			if _, werr := theirs.Write(buf[:n]); werr != nil {
				return
			}
		}
	}()

	// 断开 relay 连接：读循环随即 relayLost，P2P 仍 resumable，转入续会话。
	l.h.client.Close()

	// 暂停不计入被拒：续会话撑到整个时间窗用完才放弃（被计入的话 4 次被拒、几秒内就拆）。
	if !waitSessionTornDown(t, b, resumeWindow+10*time.Second) {
		t.Fatal("续会话时间窗用完后应放弃并拆会话")
	}
	joins := len(f.requests()) - 1 // 去掉最初 connect 成功的那一次
	if joins <= resumeMaxRejectedJoins {
		t.Fatalf("暂停期间不应按「连续被拒」节制：时间窗内应超过 %d 次重试，实际 %d 次", resumeMaxRejectedJoins, joins)
	}
	b.mu.Lock()
	drop := b.lastDrop
	b.mu.Unlock()
	if !strings.Contains(drop, ErrJoinUnavailable.Error()) {
		t.Fatalf("放弃原因应带上服务暂停的原文案，实际 %q", drop)
	}
}
