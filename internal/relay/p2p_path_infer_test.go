package relay

import (
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/proto"
)

// 旧客户端的 p2p_connected 不带路径：按上报之后 relay 又转发了多少 UDP 来推断是否走了 UDP 中继。

// inferPaired 建 share+help 已激活数据的会话；enable 为 true 时先开启流量计数。
func inferPaired(t *testing.T, code string, enable bool) (*SessionManager, *TunnelSession, *ClientConn, *ClientConn) {
	t.Helper()
	sm := NewSessionManager()
	if enable {
		sm.EnableTrafficCounters()
	}
	share := snapPeer("c-share", "203.0.113.7:50001", "v1.3.1", "", snapT0)
	help := snapPeer("c-help", "198.51.100.20:50002", "v1.3.1", "", snapT0)
	session := snapCreate(t, sm, code, share)
	snapPair(t, sm, code, session.ID, share.ID, help)
	return sm, session, share, help
}

// 上报之前的 UDP（打洞阶段的中继测试包）是基线，不计入；上报之后增量达到阈值才判为 udp_relay，
// 不到阈值保持未知。两个方向的 UDP 合起来算。
func TestP2PPathInferredAfterThreshold(t *testing.T) {
	sm, session, share, _ := inferPaired(t, "INFER00001", true)
	session.traffic.addUDP(true, 10000) // 打洞阶段的中继测试包
	sm.MarkP2PConnected(share.ID, 100, "")

	if v := onlyView(t, sm.Snapshot()); v.ConnMode != ConnModeP2P || v.P2PPath != "" {
		t.Fatalf("上报后没有新的 UDP: mode=%q path=%q，期望 p2p/空", v.ConnMode, v.P2PPath)
	}
	session.traffic.addUDP(true, 2000)
	session.traffic.addUDP(false, 2095) // 合计 4095，差 1 字节
	if v := onlyView(t, sm.Snapshot()); v.P2PPath != "" {
		t.Fatalf("增量 %d 字节未达阈值 %d: path=%q，期望空", 4095, p2pInferUDPBytes, v.P2PPath)
	}
	session.traffic.addUDP(false, 1) // 刚好 4096
	v := onlyView(t, sm.Snapshot())
	if v.ConnMode != ConnModeP2P || v.P2PPath != proto.P2PPathUDPRelay {
		t.Fatalf("增量达到阈值: mode=%q path=%q，期望 p2p/udp_relay", v.ConnMode, v.P2PPath)
	}
	// 只有 TCP 流量增长不算：UDP 才是判据。
	sm2, session2, share2, _ := inferPaired(t, "INFER00002", true)
	sm2.MarkP2PConnected(share2.ID, 100, "")
	session2.traffic.addTCP(true, 1<<20)
	session2.traffic.addTCP(false, 1<<20)
	if v := onlyView(t, sm2.Snapshot()); v.P2PPath != "" {
		t.Fatalf("只有 TCP 流量: path=%q，期望空", v.P2PPath)
	}
}

// 客户端上报了路径就以上报为准，不管 relay 转了多少 UDP。
func TestP2PPathReportedWinsOverInference(t *testing.T) {
	sm, session, share, _ := inferPaired(t, "INFER00003", true)
	sm.MarkP2PConnected(share.ID, 100, proto.P2PPathDirect)
	session.traffic.addUDP(true, 1<<20)
	if v := onlyView(t, sm.Snapshot()); v.P2PPath != proto.P2PPathDirect {
		t.Fatalf("上报 direct 后 UDP 大量增长: path=%q，期望仍为 direct", v.P2PPath)
	}

	sm2, _, share2, _ := inferPaired(t, "INFER00004", true)
	sm2.MarkP2PConnected(share2.ID, 100, proto.P2PPathUDPRelay)
	if v := onlyView(t, sm2.Snapshot()); v.P2PPath != proto.P2PPathUDPRelay {
		t.Fatalf("上报 udp_relay 但 relay 没转 UDP: path=%q，期望 udp_relay", v.P2PPath)
	}
}

// 另一端后到的、同样不带路径的上报不改写基线（否则推断窗口被一直往后推）。
func TestP2PPathBaselineNotMovedByLaterReport(t *testing.T) {
	sm, session, share, help := inferPaired(t, "INFER00005", true)
	sm.MarkP2PConnected(share.ID, 100, "")
	session.traffic.addUDP(true, 3000)
	sm.MarkP2PConnected(help.ID, 200, "")
	session.traffic.addUDP(false, 1100)
	if v := onlyView(t, sm.Snapshot()); v.P2PPath != proto.P2PPathUDPRelay {
		t.Fatalf("第二次上报之后合计增量 4100: path=%q，期望 udp_relay", v.P2PPath)
	}
}

// 没开启计数（没有计数器）时没有依据，保持未知；不 panic。
func TestP2PPathNotInferredWithoutCounters(t *testing.T) {
	sm, session, share, _ := inferPaired(t, "INFER00006", false)
	if session.traffic != nil {
		t.Fatal("前置：不应有计数器")
	}
	sm.MarkP2PConnected(share.ID, 100, "")
	v := onlyView(t, sm.Snapshot())
	if v.ConnMode != ConnModeP2P || v.P2PPath != "" {
		t.Fatalf("没有计数器: mode=%q path=%q，期望 p2p/空", v.ConnMode, v.P2PPath)
	}
}

// 当前这对连接还没上报（没有基线）时，会话累计的 UDP 不能拿来推断。
func TestP2PPathNotInferredWithoutReport(t *testing.T) {
	sm, session, _, _ := inferPaired(t, "INFER00007", true)
	session.traffic.addUDP(true, 1<<20)
	sm.mu.RLock()
	got := session.p2pPathLocked()
	sm.mu.RUnlock()
	if got != "" {
		t.Fatalf("没有上报却推断出路径 %q", got)
	}
}

// 换代清零：每个让 P2P 上报作废的地方都要把 activeP2PTS、activeP2PPath、activeP2PUDP 一起清掉。
func TestP2PReportStateClearedTogether(t *testing.T) {
	arm := func(sm *SessionManager, session *TunnelSession) {
		ts := int64(100)
		sm.mu.Lock()
		session.activeP2PTS = &ts
		session.activeP2PPath = proto.P2PPathUDPRelay
		session.activeP2PUDP = 777
		sm.mu.Unlock()
	}
	assertCleared := func(t *testing.T, sm *SessionManager, session *TunnelSession) {
		t.Helper()
		sm.mu.RLock()
		defer sm.mu.RUnlock()
		if session.activeP2PTS != nil || session.activeP2PPath != "" || session.activeP2PUDP != 0 {
			t.Fatalf("上报状态未一起清零: ts=%v path=%q udp=%d", session.activeP2PTS, session.activeP2PPath, session.activeP2PUDP)
		}
	}

	t.Run("DisconnectClient 协助端分支", func(t *testing.T) {
		sm, session, _, help := inferPaired(t, "CLEAR00001", true)
		arm(sm, session)
		sm.DisconnectClient(help.ID)
		assertCleared(t, sm, session)
	})
	t.Run("JoinSession 新协助端换代", func(t *testing.T) {
		sm, session, _, help := inferPaired(t, "CLEAR00002", true)
		sm.DisconnectClient(help.ID)
		arm(sm, session)
		helpB := snapPeer("c-help-b", "198.51.100.21:50003", "v1.3.1", "", snapT0)
		if _, err := sm.JoinSession("CLEAR00002", helpB); err != nil {
			t.Fatal(err)
		}
		assertCleared(t, sm, session)
	})
	t.Run("RollbackJoin", func(t *testing.T) {
		sm, session, _, help := inferPaired(t, "CLEAR00003", true)
		arm(sm, session)
		sm.RollbackJoin(session.ID, help.ID)
		assertCleared(t, sm, session)
	})
	t.Run("ActivateDataPlane 重新配对", func(t *testing.T) {
		sm, session, share, help := inferPaired(t, "CLEAR00004", true)
		sm.mu.Lock()
		session.dataPlaneReady = false // 模拟换代窗口里数据面尚未就绪
		sm.mu.Unlock()
		arm(sm, session)
		if !sm.ActivateDataPlane(session.ID, share.ID, help.ID) {
			t.Fatal("ActivateDataPlane")
		}
		assertCleared(t, sm, session)
	})
	t.Run("share 复用会话", func(t *testing.T) {
		sm, session, share, _ := inferPaired(t, "CLEAR00005", true)
		sm.mu.Lock()
		session.ClientID = "client-1"
		sm.byClientID["client-1"] = session
		sm.mu.Unlock()
		arm(sm, session)
		share2 := snapPeer("c-share-2", "203.0.113.8:50003", "v1.3.1", "", snapT0)
		share2.ClientID = "client-1"
		if _, ok := sm.ReuseSessionByClientID("client-1", share2); !ok {
			t.Fatal("ReuseSessionByClientID")
		}
		_ = share
		assertCleared(t, sm, session)
	})
}

// 换代之后基线重新定：上一代推断出的 udp_relay 不会带到新一代，新一代按自己的基线重新判。
func TestP2PPathInferenceRestartsAfterReplacement(t *testing.T) {
	sm, session, share, helpA := inferPaired(t, "INFER00008", true)
	sm.MarkP2PConnected(share.ID, 100, "")
	session.traffic.addUDP(true, 10000)
	if v := onlyView(t, sm.Snapshot()); v.P2PPath != proto.P2PPathUDPRelay {
		t.Fatalf("前置：上一代应推断为 udp_relay，得到 %q", v.P2PPath)
	}

	sm.DisconnectClient(helpA.ID)
	helpB := snapPeer("c-help-b", "198.51.100.21:50003", "v1.3.1", "", snapT0)
	snapPair(t, sm, "INFER00008", session.ID, share.ID, helpB)
	if v := onlyView(t, sm.Snapshot()); v.ConnMode != ConnModeRelay || v.P2PPath != "" {
		t.Fatalf("换代后未上报: mode=%q path=%q，期望 relay/空", v.ConnMode, v.P2PPath)
	}
	sm.MarkP2PConnected(helpB.ID, time.Now().Unix(), "") // 新基线 = 累计的 10000
	if v := onlyView(t, sm.Snapshot()); v.P2PPath != "" {
		t.Fatalf("新一代上报后没有新的 UDP: path=%q，期望空", v.P2PPath)
	}
	session.traffic.addUDP(false, p2pInferUDPBytes)
	if v := onlyView(t, sm.Snapshot()); v.P2PPath != proto.P2PPathUDPRelay {
		t.Fatalf("新一代增量达到阈值: path=%q，期望 udp_relay", v.P2PPath)
	}
}

// Server 层：旧客户端形状的 p2p_connected（只有 session_id）经 handleMessage 之后，
// relay 转发的 UDP 达到阈值，快照里推断为 udp_relay。
func TestServerOldClientP2PConnectedInference(t *testing.T) {
	srv := newTrafficServer(t, true)
	share, help := pairTraffic(t, srv, "INFERSRV01", "203.0.113.1:1000", "203.0.113.2:2000")
	session := func() *TunnelSession {
		srv.sessions.mu.RLock()
		defer srv.sessions.mu.RUnlock()
		return srv.sessions.byConnID[share.ID]
	}()
	if !srv.sessions.ActivateDataPlane(session.ID, share.ID, help.ID) {
		t.Fatal("ActivateDataPlane")
	}
	old, _ := proto.NewMessage(proto.MsgP2PConnected, map[string]string{"session_id": session.ID})
	sendFrame(t, srv, help, old)
	if v := onlyView(t, srv.SessionsSnapshot()); v.ConnMode != ConnModeP2P || v.P2PPath != "" {
		t.Fatalf("上报后: mode=%q path=%q，期望 p2p/空", v.ConnMode, v.P2PPath)
	}
	session.traffic.addUDP(true, p2pInferUDPBytes)
	if v := onlyView(t, srv.SessionsSnapshot()); v.P2PPath != proto.P2PPathUDPRelay {
		t.Fatalf("UDP 增量达阈值: path=%q，期望 udp_relay", v.P2PPath)
	}
}
