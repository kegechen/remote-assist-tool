package client

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/p2p"
	"github.com/remote-assist/tool/internal/proto"
)

// TestShareIdleTracksAssistSession 验证自升级的空闲判据只看「协助端是否在会话里」：
//
//   - 等待协助端连接期间是空闲的。share / 服务通常一整天都停在这一步，
//     若把等待也算忙，auto 模式就永远等不到切换窗口（实机验证踩到过）。
//   - 协助端接入后算忙，自升级不得打断会话。
//   - 协助端断开、回到等待后重新变空闲。
func TestShareIdleTracksAssistSession(t *testing.T) {
	mgr := newFakeShareP2PManager(nil)
	s, relayEnd, _ := newShareP2PLifecycleHarness(t, func(p2p.P2PMode, string, string) shareP2PManager {
		return mgr
	})
	enc := json.NewEncoder(relayEnd)

	// 先等这一轮真正跑起来（startP2PRound 会递增 epoch），否则读到的是 goroutine 启动前的
	// 初始状态，断言为空闲没有意义 —— 要证明的是「已经开始等协助端了，仍然算空闲」。
	if !waitShareRoundStarted(t, s, 2*time.Second) {
		t.Fatal("会话轮次没有开始")
	}
	if !waitShareIdle(t, s, true, time.Second) {
		t.Fatal("等待协助端连接时被判成忙碌：auto 模式的自升级永远不会切换")
	}

	sendShareRelayMessage(t, enc, proto.MsgSessionReady, &proto.SessionReady{SessionID: "session-1"})
	select {
	case <-mgr.started:
	case <-time.After(2 * time.Second):
		t.Fatal("P2P manager Start was not invoked")
	}
	if s.Idle() {
		t.Fatal("协助端已接入，share 仍被判成空闲：自升级会打断正在进行的会话")
	}

	sendShareRelayMessage(t, enc, proto.MsgError, &proto.ErrorMessage{Code: proto.ErrCodePeerDisconnected})
	if !waitShareIdle(t, s, true, 2*time.Second) {
		t.Fatal("协助端断开、回到等待新协助端后应重新变空闲")
	}
}

// waitShareRoundStarted 轮询 P2P epoch，确认 waitAndHandleTunnel 已经跑起来。
func waitShareRoundStarted(t *testing.T, s *ShareMode, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		s.p2pMu.Lock()
		epoch := s.p2pEpoch
		s.p2pMu.Unlock()
		if epoch > 0 {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

// waitShareIdle 轮询 Idle，直到与 want 一致或超时。
func waitShareIdle(t *testing.T, s *ShareMode, want bool, timeout time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if s.Idle() == want {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return s.Idle() == want
}

// TestShareIdleWhileP2PHeldForResume：relay 断开后 P2P 直连被保留等续连时
// （p2pAwaitingResume），协助端的工具调用还在直连上跑——这个窗口绝不能算空闲，
// 否则 relay 抖动超过两个空闲 tick，自升级就会换文件退出、打断活动会话。
func TestShareIdleWhileP2PHeldForResume(t *testing.T) {
	s := &ShareMode{}
	if !s.Idle() {
		t.Fatal("fresh share must be idle")
	}
	s.p2pMu.Lock()
	s.p2pAwaitingResume = true
	s.p2pMu.Unlock()
	if s.Idle() {
		t.Fatal("held-for-resume P2P tool tunnel must count as busy")
	}
	s.p2pMu.Lock()
	s.p2pAwaitingResume = false
	s.p2pMu.Unlock()
	if !s.Idle() {
		t.Fatal("releasing the held tunnel must restore idle")
	}
}
