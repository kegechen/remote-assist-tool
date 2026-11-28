package relay

import (
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/proto"
)

// 会话快照里 P2P 上报状态（conn_mode=p2p、p2p_since、p2p_path）的会话层用例。

// p2pPaired 建 share+help 已激活数据的会话，返回 sm、会话与两端连接。
func p2pPaired(t *testing.T, code string) (*SessionManager, *TunnelSession, *ClientConn, *ClientConn) {
	t.Helper()
	sm := NewSessionManager()
	share := snapPeer("c-share", "203.0.113.7:50001", "v1.3.1", "", snapT0)
	help := snapPeer("c-help", "198.51.100.20:50002", "v1.3.1", "", snapT0)
	session := snapCreate(t, sm, code, share)
	snapPair(t, sm, code, session.ID, share.ID, help)
	return sm, session, share, help
}

func p2pOf(t *testing.T, v SessionView) (string, int64, string) {
	t.Helper()
	return v.ConnMode, v.P2PSince, v.P2PPath
}

// 客户端上报 p2p_connected 后：连接方式变 p2p，带上报时刻与路径。
func TestP2PConnectedMarksView(t *testing.T) {
	sm, session, share, _ := p2pPaired(t, "P2PMARK")
	at := time.Now().Unix()
	sm.MarkP2PConnected(share.ID, at, proto.P2PPathDirect)

	mode, since, path := p2pOf(t, onlyView(t, sm.Snapshot()))
	if mode != ConnModeP2P || since != at || path != proto.P2PPathDirect {
		t.Fatalf("mode=%q since=%d path=%q，期望 p2p/%d/direct", mode, since, path, at)
	}

	// 帮助端也上报同一信息：不改变已有结果。
	sm.MarkP2PConnected("c-help", at+5, proto.P2PPathUDPRelay)
	if mode, since, path = p2pOf(t, onlyView(t, sm.Snapshot())); mode != ConnModeP2P || since != at || path != proto.P2PPathDirect {
		t.Fatalf("重复上报后 mode=%q since=%d path=%q，首报定下的值不应被改写", mode, since, path)
	}

	// relay 中继路径的会话同样成立。
	sm2, _, share2, _ := p2pPaired(t, "P2PMARK2")
	sm2.MarkP2PConnected(share2.ID, at, proto.P2PPathUDPRelay)
	if mode, since, path = p2pOf(t, onlyView(t, sm2.Snapshot())); mode != ConnModeP2P || path != proto.P2PPathUDPRelay {
		t.Fatalf("udp_relay: mode=%q path=%q", mode, path)
	}
	_ = session
}

// 旧客户端先报不带路径的 p2p_connected：时刻定下、路径未知；再报带路径的补上路径。
func TestP2PPathFilledByLaterReport(t *testing.T) {
	sm, _, share, _ := p2pPaired(t, "P2PPATH")
	at := time.Now().Unix()
	sm.MarkP2PConnected(share.ID, at, "")
	mode, since, path := p2pOf(t, onlyView(t, sm.Snapshot()))
	if mode != ConnModeP2P || since != at || path != "" {
		t.Fatalf("首报无路径: mode=%q since=%d path=%q", mode, since, path)
	}
	sm.MarkP2PConnected(share.ID, at+10, proto.P2PPathDirect)
	if mode, since, path = p2pOf(t, onlyView(t, sm.Snapshot())); since != at || path != proto.P2PPathDirect {
		t.Fatalf("补报后 since=%d path=%q，时刻应保持首报值", since, path)
	}
}

// 数据面激活前、或上报者不在当前这对连接里：忽略。
func TestP2PConnectedIgnoredWhenNotPaired(t *testing.T) {
	sm := NewSessionManager()
	share := snapPeer("c-share", "203.0.113.7:50001", "v1.3.1", "", snapT0)
	help := snapPeer("c-help", "198.51.100.20:50002", "v1.3.1", "", snapT0)
	session := snapCreate(t, sm, "P2PEARLY", share)
	if _, err := sm.JoinSession("P2PEARLY", help); err != nil {
		t.Fatal(err)
	}
	// 未 ActivateDataPlane。
	sm.MarkP2PConnected(share.ID, time.Now().Unix(), proto.P2PPathDirect)
	if v := onlyView(t, sm.Snapshot()); v.ConnMode != ConnModeRelay || v.P2PSince != 0 {
		t.Fatalf("激活前上报被采纳: mode=%q since=%d", v.ConnMode, v.P2PSince)
	}

	// 第三方连接（不属于任何会话）。
	third := snapPeer("c-third", "192.0.2.50:50009", "v1.3.1", "", snapT0)
	sm.mu.Lock()
	sm.byConnID[third.ID] = session
	sm.mu.Unlock()
	sm.MarkP2PConnected(third.ID, time.Now().Unix(), proto.P2PPathDirect)
	if v := onlyView(t, sm.Snapshot()); v.ConnMode != ConnModeRelay {
		t.Fatalf("第三方上报被采纳: mode=%q", v.ConnMode)
	}

	// 激活后正常生效，作为对照。
	if !sm.ActivateDataPlane(session.ID, share.ID, help.ID) {
		t.Fatal("ActivateDataPlane")
	}
	sm.MarkP2PConnected(share.ID, time.Now().Unix(), proto.P2PPathDirect)
	if v := onlyView(t, sm.Snapshot()); v.ConnMode != ConnModeP2P {
		t.Fatalf("激活后上报未生效: mode=%q", v.ConnMode)
	}
}

// 换代清零：协助端断开（去抖）后 P2P 状态清空，防抖中的上报不采纳；
// 新协助端激活后须重新上报；旧一代迟到的上报不生效。
func TestP2PStateClearedOnHelpReplacement(t *testing.T) {
	sm := NewSessionManager()
	share := snapPeer("c-share", "203.0.113.7:50001", "v1.3.1", "", snapT0)
	helpA := snapPeer("c-help-a", "198.51.100.20:50002", "v1.3.1", "", snapT0)
	session := snapCreate(t, sm, "P2PSWAP", share)
	snapPair(t, sm, "P2PSWAP", session.ID, share.ID, helpA)
	sm.MarkP2PConnected(share.ID, time.Now().Unix(), proto.P2PPathDirect)
	if v := onlyView(t, sm.Snapshot()); v.ConnMode != ConnModeP2P {
		t.Fatalf("前置：mode=%q", v.ConnMode)
	}

	sm.DisconnectClient(helpA.ID)
	if v := onlyView(t, sm.Snapshot()); v.ConnMode != ConnModeWaiting || v.P2PSince != 0 || v.P2PPath != "" {
		t.Fatalf("防抖开始后应清 P2P: mode=%q since=%d path=%q", v.ConnMode, v.P2PSince, v.P2PPath)
	}
	// 快照里的 HelpOnline 本身就会把 conn_mode 压成 waiting，看不出内部状态有没有清；
	// 这里直接看：断连时就应清掉，不能留到下一次换代。
	sm.mu.RLock()
	staleTS, stalePath := session.activeP2PTS, session.activeP2PPath
	sm.mu.RUnlock()
	if staleTS != nil || stalePath != "" {
		t.Fatalf("协助端断连后 P2P 内部状态未清: ts=%v path=%q", staleTS, stalePath)
	}
	// 防抖窗口内旧上报不采纳。
	sm.MarkP2PConnected(share.ID, time.Now().Unix(), proto.P2PPathDirect)
	if v := onlyView(t, sm.Snapshot()); v.ConnMode != ConnModeWaiting {
		t.Fatalf("防抖中的上报被采纳: mode=%q", v.ConnMode)
	}

	// 新协助端激活后回到 relay，须重新上报才回到 p2p。
	helpB := snapPeer("c-help-b", "198.51.100.21:50003", "v1.3.1", "", snapT0)
	snapPair(t, sm, "P2PSWAP", session.ID, share.ID, helpB)
	if v := onlyView(t, sm.Snapshot()); v.ConnMode != ConnModeRelay || v.P2PSince != 0 {
		t.Fatalf("换代后 mode=%q since=%d，上一代上报不应沿用", v.ConnMode, v.P2PSince)
	}
	// 旧一代协助端迟到的上报：连接已不在会话里，忽略。
	sm.MarkP2PConnected(helpA.ID, time.Now().Unix(), proto.P2PPathDirect)
	if v := onlyView(t, sm.Snapshot()); v.ConnMode != ConnModeRelay {
		t.Fatalf("旧一代迟到上报被采纳: mode=%q", v.ConnMode)
	}
	sm.MarkP2PConnected(helpB.ID, time.Now().Unix(), proto.P2PPathUDPRelay)
	if v := onlyView(t, sm.Snapshot()); v.ConnMode != ConnModeP2P || v.P2PPath != proto.P2PPathUDPRelay {
		t.Fatalf("新一代上报后 mode=%q path=%q", v.ConnMode, v.P2PPath)
	}
}

// share 复用会话（重连换代）：P2P 状态清零，等新一代上报；回滚 Join 同样清零。
func TestP2PStateClearedOnReuseAndRollback(t *testing.T) {
	sm := NewSessionManager()
	share := snapPeer("c-share", "203.0.113.7:50001", "v1.3.1", "", snapT0)
	share.ClientID = "client-1"
	help := snapPeer("c-help", "198.51.100.20:50002", "v1.3.1", "", snapT0)
	session := snapCreate(t, sm, "P2PREUSE", share)
	snapPair(t, sm, "P2PREUSE", session.ID, share.ID, help)
	sm.MarkP2PConnected(share.ID, time.Now().Unix(), proto.P2PPathDirect)

	share2 := snapPeer("c-share-2", "203.0.113.8:50003", "v1.3.1", "", snapT0)
	share2.ClientID = "client-1"
	if _, ok := sm.ReuseSessionByClientID("client-1", share2); !ok {
		t.Fatal("ReuseSessionByClientID")
	}
	if v := onlyView(t, sm.Snapshot()); v.ConnMode != ConnModeWaiting || v.P2PSince != 0 || v.P2PPath != "" {
		t.Fatalf("复用后应清 P2P: mode=%q since=%d path=%q", v.ConnMode, v.P2PSince, v.P2PPath)
	}

	// 复用后注册响应发布（MarkShareReady）才能重新加入。
	if !sm.MarkShareReady(session.ID, share2.ID) {
		t.Fatal("MarkShareReady")
	}
	snapPair(t, sm, "P2PREUSE", session.ID, share2.ID, help)
	sm.MarkP2PConnected(help.ID, time.Now().Unix(), proto.P2PPathDirect)
	if v := onlyView(t, sm.Snapshot()); v.ConnMode != ConnModeP2P {
		t.Fatalf("复用后上报生效: mode=%q", v.ConnMode)
	}
	sm.RollbackJoin(session.ID, help.ID)
	if v := onlyView(t, sm.Snapshot()); v.ConnMode != ConnModeWaiting || v.P2PSince != 0 || v.P2PPath != "" {
		t.Fatalf("回滚后应清 P2P: mode=%q since=%d path=%q", v.ConnMode, v.P2PSince, v.P2PPath)
	}
}

// Server 层：p2p_connected 帧驱动状态；payload 解不开、路径未知时按未上报处理。
func TestServerP2PConnectedMessage(t *testing.T) {
	p := newSnapServerPair(t, "198.51.100.20:50002")
	if !p.srv.sessions.ActivateDataPlane(p.srv.sessions.byCode[p.code].ID, p.share.ID, p.help.ID) {
		t.Fatal("ActivateDataPlane")
	}

	send := func(payload any) {
		t.Helper()
		var m *proto.Message
		if payload == nil {
			m, _ = proto.NewMessage(proto.MsgP2PConnected, nil)
		} else {
			var err error
			m, err = proto.NewMessage(proto.MsgP2PConnected, payload)
			if err != nil {
				t.Fatal(err)
			}
		}
		if p.srv.handleMessage(p.share, m) {
			t.Fatal("handleMessage 不应要求关闭连接")
		}
	}

	at := time.Now().Unix()
	send(&proto.P2PConnected{SessionID: "whatever", Path: proto.P2PPathDirect})
	v := onlyView(t, p.srv.SessionsSnapshot())
	if v.ConnMode != ConnModeP2P || v.P2PSince < at || v.P2PPath != proto.P2PPathDirect {
		t.Fatalf("上报后 mode=%q since=%d path=%q", v.ConnMode, v.P2PSince, v.P2PPath)
	}

	// 未知路径：按未上报处理，不改写已有状态。
	send(&proto.P2PConnected{Path: "carrier_pigeon"})
	if v = onlyView(t, p.srv.SessionsSnapshot()); v.P2PPath != proto.P2PPathDirect {
		t.Fatalf("未知路径改写了状态: path=%q", v.P2PPath)
	}

	// payload 解不开：忽略。
	send(nil)
	m, _ := proto.NewMessage(proto.MsgP2PConnected, nil)
	m.Payload = []byte("{not json")
	if p.srv.handleMessage(p.share, m) {
		t.Fatal("坏 payload 不应要求关闭连接")
	}
	if v = onlyView(t, p.srv.SessionsSnapshot()); v.ConnMode != ConnModeP2P {
		t.Fatalf("坏 payload 后 mode=%q", v.ConnMode)
	}
}
