package relay

import (
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/proto"
)

// P2P 租约：share 经注册/心跳上报 P2P 直连隧道是否存活，relay 为会话维护一条带到期时间的
// 租约（p2pLeaseDuration，share 心跳每 30s 一次，允许丢 1-2 拍）。租约只用于会话快照显示
// 连接方式与「share 暂时掉线但会话仍在用」的判断，不参与会话清理、断开、转发等任何既有
// 逻辑。上报按墙钟（now.Unix()）记账，方案接受墙钟在时钟回拨下的边界。

// boolPtr 构造 *bool：p2p_alive 用指针区分「明确上报 false」与「无上报能力（nil）」。
func boolPtr(b bool) *bool { return &b }

// leaseState 读会话的租约字段，调用方断言用。
type leaseState struct {
	alive      bool
	since      int64
	lastReport int64
	exp        int64
	reportedBy string
}

func leaseOf(t *testing.T, sm *SessionManager, connID string) leaseState {
	t.Helper()
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	session := sm.byConnID[connID]
	if session == nil {
		t.Fatalf("连接 %s 不在任何会话里", connID)
	}
	return leaseState{
		alive:      session.p2pAlive,
		since:      session.p2pSince,
		lastReport: session.p2pLastReport,
		exp:        session.p2pLeaseExp,
		reportedBy: session.p2pReportedBy,
	}
}

// 首次上报：起始时间记本次，到期时间 = 本次 + p2pLeaseDuration。
func TestP2PLeaseFirstReport(t *testing.T) {
	sm, _, share, _ := inferPaired(t, "LEASE00001", false)
	now := time.Unix(1700000000, 0)
	sm.UpdateP2PStatus(share.ID, true, now)
	got := leaseOf(t, sm, share.ID)
	if !got.alive || got.since != now.Unix() || got.lastReport != now.Unix() ||
		got.exp != now.Unix()+int64(p2pLeaseDuration.Seconds()) || got.reportedBy != share.ID {
		t.Fatalf("首次上报 = %+v，期望 since/last=%d exp=%d", got, now.Unix(), now.Unix()+120)
	}
}

// 租约期内续报：到期时间顺延，起始时间不重置。
func TestP2PLeaseRenewKeepsSince(t *testing.T) {
	sm, _, share, _ := inferPaired(t, "LEASE00002", false)
	t0 := time.Unix(1700000000, 0)
	sm.UpdateP2PStatus(share.ID, true, t0)
	t1 := t0.Add(30 * time.Second)
	sm.UpdateP2PStatus(share.ID, true, t1)
	got := leaseOf(t, sm, share.ID)
	if !got.alive || got.since != t0.Unix() || got.lastReport != t1.Unix() ||
		got.exp != t1.Unix()+int64(p2pLeaseDuration.Seconds()) {
		t.Fatalf("续报 = %+v，期望 since=%d last=%d exp=%d", got, t0.Unix(), t1.Unix(), t1.Unix()+120)
	}
}

// 租约过期很久之后再报存活：起始时间重新计，不沿用上一段早已失效的直连时间。
func TestP2PLeaseReReportAfterExpiryResetsSince(t *testing.T) {
	sm, _, share, _ := inferPaired(t, "LEASE00003", false)
	t0 := time.Unix(1700000000, 0)
	sm.UpdateP2PStatus(share.ID, true, t0)
	t1 := t0.Add(2 * time.Hour) // 中途没有 alive=false，租约也早已过期
	sm.UpdateP2PStatus(share.ID, true, t1)
	got := leaseOf(t, sm, share.ID)
	if got.since != t1.Unix() {
		t.Fatalf("过期后重报 since=%d，期望重置为 %d", got.since, t1.Unix())
	}
}

// alive=false 立即清租约；之后再报存活按首次处理（起始时间重计）。
func TestP2PLeaseFalseClearsImmediately(t *testing.T) {
	sm, _, share, _ := inferPaired(t, "LEASE00004", false)
	t0 := time.Unix(1700000000, 0)
	sm.UpdateP2PStatus(share.ID, true, t0)
	sm.UpdateP2PStatus(share.ID, false, t0.Add(10*time.Second))
	got := leaseOf(t, sm, share.ID)
	if got.alive || got.exp != 0 {
		t.Fatalf("alive=false 后 = %+v，期望 alive=false exp=0", got)
	}
	t2 := t0.Add(20 * time.Second)
	sm.UpdateP2PStatus(share.ID, true, t2)
	if got := leaseOf(t, sm, share.ID); got.since != t2.Unix() {
		t.Fatalf("清掉后再报 since=%d，期望 %d（按首次处理）", got.since, t2.Unix())
	}
}

// 协助端连接的上报（伪造 p2p_alive）必须被忽略：租约只认该会话当前 share 连接。
func TestP2PLeaseIgnoresHelpReport(t *testing.T) {
	sm, _, share, help := inferPaired(t, "LEASE00005", false)
	sm.UpdateP2PStatus(help.ID, true, time.Unix(1700000000, 0))
	if got := leaseOf(t, sm, share.ID); got.alive || got.exp != 0 || got.since != 0 {
		t.Fatalf("协助端上报被记账了: %+v", got)
	}
	_ = share
}

// 旧 share 连接被新连接顶替（复用会话）之后，旧连接的迟到上报被忽略；新连接的上报生效。
func TestP2PLeaseIgnoresReplacedShareReport(t *testing.T) {
	sm, session, share, _ := inferPaired(t, "LEASE00006", false)
	sm.mu.Lock()
	session.ClientID = "client-lease"
	sm.byClientID["client-lease"] = session
	sm.mu.Unlock()

	share2 := snapPeer("c-share-2", "203.0.113.8:50003", "v1.3.1", "", snapT0)
	share2.ClientID = "client-lease"
	if _, ok := sm.ReuseSessionByClientID("client-lease", share2); !ok {
		t.Fatal("ReuseSessionByClientID 应成功")
	}

	now := time.Unix(1700000000, 0)
	sm.UpdateP2PStatus(share.ID, true, now) // 旧连接的迟到上报
	if got := leaseOf(t, sm, share2.ID); got.alive || got.exp != 0 {
		t.Fatalf("旧连接的上报被记账了: %+v", got)
	}
	sm.UpdateP2PStatus(share2.ID, true, now)
	if got := leaseOf(t, sm, share2.ID); !got.alive || got.since != now.Unix() {
		t.Fatalf("新连接的上报应生效: %+v", got)
	}
}

// 租约不参与会话清理：两个过期会话，一个租约有效、一个从未上报，清理行为相同；
// 清理后上报落空不 panic。
func TestP2PLeaseDoesNotAffectCleanup(t *testing.T) {
	sm := NewSessionManager()
	shareA := snapPeer("c-share-a", "203.0.113.7:50001", "v1.3.1", "", snapT0)
	sa := snapCreate(t, sm, "LEASE00007", shareA)
	shareB := snapPeer("c-share-b", "203.0.113.8:50002", "v1.3.1", "", snapT0)
	sb := snapCreate(t, sm, "LEASE00008", shareB)

	now := time.Now()
	sm.UpdateP2PStatus(shareA.ID, true, now) // 只有 A 有租约
	if got := leaseOf(t, sm, shareA.ID); !got.alive {
		t.Fatal("前置：租约应有效")
	}
	sm.mu.Lock()
	sa.ExpiresAt = now.Add(-time.Second) // 两个都把 TTL 拨到已过期
	sb.ExpiresAt = now.Add(-time.Second)
	sm.mu.Unlock()
	if n := len(sm.CleanupExpired()); n != 2 {
		t.Fatalf("两个过期会话都应照常清理（租约不豁免），清了 %d 个", n)
	}
	sm.UpdateP2PStatus(shareA.ID, true, now) // 会话没了，上报落空
}

// Server 层：register 带 p2p_alive 时建立租约；share 心跳刷新 / 清除租约；
// 协助端心跳即使伪造 p2p_alive 也被忽略。帧经 handleMessage，与线上一致。
func TestServerP2PLeaseViaRegisterAndHeartbeat(t *testing.T) {
	srv, err := NewServer(&Config{CodeTTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	share := &ClientConn{ID: "c-share", Conn: &reuseProtocolConn{remoteAddr: "203.0.113.7:50001"}}
	m, _ := proto.NewMessage(proto.MsgRegisterRequest, &proto.RegisterRequest{Version: "v1.3.1", P2PAlive: boolPtr(true)})
	srv.handleMessage(share, m)
	got := leaseOf(t, srv.sessions, share.ID)
	now := time.Now().Unix()
	if !got.alive || got.since < now-2 || got.since > now || got.exp != got.since+120 {
		t.Fatalf("register p2p_alive 后 = %+v，期望 since≈%d exp=since+120", got, now)
	}

	// share 心跳明确报 false：立即清除。
	hb, _ := proto.NewMessage(proto.MsgHeartbeat, &proto.Heartbeat{Timestamp: now, P2PAlive: boolPtr(false)})
	srv.handleMessage(share, hb)
	if got := leaseOf(t, srv.sessions, share.ID); got.alive || got.exp != 0 {
		t.Fatalf("share 心跳 false 后 = %+v，期望立即清除", got)
	}

	// share 心跳报 true：恢复。
	hb, _ = proto.NewMessage(proto.MsgHeartbeat, &proto.Heartbeat{Timestamp: now, P2PAlive: boolPtr(true)})
	srv.handleMessage(share, hb)
	if got := leaseOf(t, srv.sessions, share.ID); !got.alive || got.exp == 0 {
		t.Fatalf("share 心跳 true 后 = %+v，期望恢复", got)
	}

	// 协助端加入后伪造 p2p_alive 心跳：租约原样不动。
	var resp proto.RegisterResponse
	for _, f := range share.Conn.(*reuseProtocolConn).messages(t) {
		if f.Type == proto.MsgRegisterResponse {
			if err := proto.DecodePayload(&f, &resp); err != nil {
				t.Fatal(err)
			}
		}
	}
	if resp.Code == "" {
		t.Fatal("注册响应缺少协助码")
	}
	help := &ClientConn{ID: "c-help", Conn: &reuseProtocolConn{remoteAddr: "198.51.100.20:50002"}}
	jm, _ := proto.NewMessage(proto.MsgJoinRequest, &proto.JoinRequest{Code: resp.Code, Version: "v1.3.1"})
	srv.handleMessage(help, jm)
	if help.Type != connStateHelp {
		t.Fatal("协助端加入失败")
	}
	before := leaseOf(t, srv.sessions, share.ID)
	hb, _ = proto.NewMessage(proto.MsgHeartbeat, &proto.Heartbeat{Timestamp: now, P2PAlive: boolPtr(true)})
	srv.handleMessage(help, hb)
	if after := leaseOf(t, srv.sessions, share.ID); after != before {
		t.Fatalf("协助端的 p2p_alive 心跳不应改动租约\n得到 %+v\n期望 %+v", after, before)
	}
}

// 快照租约分支：share 在线、协助端还没回到 relay 上（relay 重启后 share 先重连并报告存活），
// 快照仍显示 p2p；起始时间取本次上报；没有这一代的 p2p_connected 上报时路径未知。
func TestSnapshotLeaseShowsP2PWithoutHelpRelayConn(t *testing.T) {
	sm := NewSessionManager()
	share := snapPeer("c-share", "203.0.113.7:50001", "v1.3.1", "", snapT0)
	snapCreate(t, sm, "LEASE00009", share)
	now := time.Now()
	sm.UpdateP2PStatus(share.ID, true, now)
	v := onlyView(t, sm.Snapshot())
	if v.ConnMode != ConnModeP2P || v.P2PSince != now.Unix() {
		t.Fatalf("只有租约时: mode=%q since=%d，期望 p2p/%d", v.ConnMode, v.P2PSince, now.Unix())
	}
	if v.P2PPath != "" {
		t.Fatalf("只有租约、没有这一代上报: path=%q，期望未知（空）", v.P2PPath)
	}
}

// 只有租约时不得按会话累计的 UDP 推断路径：上一代打洞时的中继测试包不属于这一代
// （p2pPathLocked 对没有 activeP2PTS 基线的保护必须保留）。
func TestSnapshotLeaseWithoutReportDoesNotInferPath(t *testing.T) {
	sm, session, share, _ := inferPaired(t, "LEASE00010", true)
	sm.UpdateP2PStatus(share.ID, true, time.Now())
	session.traffic.addUDP(true, 1<<20) // 会话累计里有大量 UDP，但不能拿来推断
	v := onlyView(t, sm.Snapshot())
	if v.ConnMode != ConnModeP2P || v.P2PPath != "" {
		t.Fatalf("租约+无上报: mode=%q path=%q，期望 p2p/空", v.ConnMode, v.P2PPath)
	}
}

// 当前这对连接上报过 p2p_connected 时，起始时间以上报为准（更早、且属于这一代），
// 路径照常取上报值。
func TestSnapshotLeaseP2PSincePrefersReport(t *testing.T) {
	sm, _, share, help := inferPaired(t, "LEASE00011", false)
	sm.MarkP2PConnected(help.ID, 990, proto.P2PPathDirect)
	sm.UpdateP2PStatus(share.ID, true, time.Now())
	v := onlyView(t, sm.Snapshot())
	if v.ConnMode != ConnModeP2P || v.P2PSince != 990 || v.P2PPath != proto.P2PPathDirect {
		t.Fatalf("租约+上报: mode=%q since=%d path=%q，期望 p2p/990/direct", v.ConnMode, v.P2PSince, v.P2PPath)
	}
}

// 租约过期后回落旧逻辑：有协助端在线显示 relay。
func TestSnapshotLeaseExpiredFallsBack(t *testing.T) {
	sm, _, share, _ := inferPaired(t, "LEASE00012", false)
	sm.UpdateP2PStatus(share.ID, true, time.Now().Add(-2*p2pLeaseDuration)) // 早已过期
	if v := onlyView(t, sm.Snapshot()); v.ConnMode != ConnModeRelay {
		t.Fatalf("租约过期后 mode=%q，期望 relay", v.ConnMode)
	}
}

// 毫秒/秒单位陷阱：租约是 Unix 秒、采样时刻是毫秒。到期秒当拍（sampledAt/1000 == 租约到期秒）
// 仍算有效（<= 含等于）；若把毫秒直接拿去与秒比较，租约分支永远不成立。
func TestSnapshotLeaseSecondBoundary(t *testing.T) {
	sm, _, share, _ := inferPaired(t, "LEASE00013", false)
	deadline := time.Now().Add(3 * time.Second)
	for {
		exp := time.Now().Unix()
		sm.UpdateP2PStatus(share.ID, true, time.Unix(exp-120, 0)) // 到期秒 = 本秒
		v := onlyView(t, sm.Snapshot())
		if v.SampledAtMS/1000 > exp {
			// 采样跨进了下一秒：这一拍确实已越过租约，重新对齐秒边界再试。
			if time.Now().After(deadline) {
				t.Fatal("秒边界对不上")
			}
			continue
		}
		if v.ConnMode != ConnModeP2P {
			t.Fatalf("到期秒当拍仍应有效（sampled=%d exp=%d）: mode=%q", v.SampledAtMS, exp, v.ConnMode)
		}
		return
	}
}

// away 列表里的租约：share 掉线、协助端还在 relay 上时，away 项标为 p2p；协助端也不在
// （relay 重启后两端都没回 relay，P2P 直连还通）时，租约未过期仍算在用，无协助端信息；
// 租约早已过期的同样组合则不算。
func TestShareAwayLease(t *testing.T) {
	oldDebounce := helpDisconnectDebounce
	helpDisconnectDebounce = 10 * time.Millisecond // 防抖窗口临时调小，等协助端槽位清空
	defer func() { helpDisconnectDebounce = oldDebounce }()
	sm := NewSessionManager()

	// A：share 掉线、协助端在，租约有效 → away，p2p。
	shareA := snapPeer("c-share-a", "203.0.113.7:50001", "v1.3.1", "", snapT0)
	a := snapCreate(t, sm, "LEASE00014", shareA)
	snapPair(t, sm, "LEASE00014", a.ID, shareA.ID, snapPeer("c-help-a", "198.51.100.20:50002", "v1.3.1", "", snapT0))
	nowA := time.Now()
	sm.UpdateP2PStatus(shareA.ID, true, nowA)
	sm.DisconnectClient(shareA.ID)

	// B：share 、协助端都掉线（防抖过后槽位已清），掉线前报过存活 → 租约内算在用。
	shareB := snapPeer("c-share-b", "203.0.113.8:50003", "v1.3.1", "", snapT0)
	b := snapCreate(t, sm, "LEASE00015", shareB)
	helpB := snapPeer("c-help-b", "198.51.100.21:50004", "v1.3.1", "", snapT0)
	snapPair(t, sm, "LEASE00015", b.ID, shareB.ID, helpB)
	nowB := time.Now()
	sm.UpdateP2PStatus(shareB.ID, true, nowB)
	sm.DisconnectClient(shareB.ID)
	sm.DisconnectClient(helpB.ID)
	waitHelpSlotCleared(t, sm, b)

	// C：同 B，但最后一次上报已在两个租约周期之前（租约早已过期） → 不算在用。
	shareC := snapPeer("c-share-c", "203.0.113.9:50005", "v1.3.1", "", snapT0)
	c := snapCreate(t, sm, "LEASE00016", shareC)
	helpC := snapPeer("c-help-c", "198.51.100.22:50006", "v1.3.1", "", snapT0)
	snapPair(t, sm, "LEASE00016", c.ID, shareC.ID, helpC)
	sm.UpdateP2PStatus(shareC.ID, true, time.Now().Add(-2*p2pLeaseDuration))
	sm.DisconnectClient(shareC.ID)
	sm.DisconnectClient(helpC.ID)
	waitHelpSlotCleared(t, sm, c)

	views, away := sm.SnapshotWithShareAway()
	if len(views) != 0 || len(away) != 2 {
		t.Fatalf("sessions=%+v away=%+v，期望 0 sessions / 2 away", views, away)
	}
	byID := map[string]SessionView{}
	for _, v := range away {
		byID[v.SessionID] = v
	}
	if v, ok := byID[a.ID]; !ok || v.ConnMode != ConnModeP2P || v.P2PSince != nowA.Unix() {
		t.Fatalf("A 的 away 项 = %+v，期望 p2p / since=%d", v, nowA.Unix())
	}
	if v, ok := byID[b.ID]; !ok || v.ConnMode != ConnModeP2P || v.P2PSince != nowB.Unix() || v.Help != nil || v.HelpOnline {
		t.Fatalf("B 的 away 项 = %+v，期望 p2p、无协助端信息", v)
	}
	if _, ok := byID[c.ID]; ok {
		t.Fatalf("C 租约已过期，不应出现在 away: %+v", byID[c.ID])
	}
}

// waitHelpSlotCleared 等协助端断线防抖窗口过完、槽位清空。
func waitHelpSlotCleared(t *testing.T, sm *SessionManager, session *TunnelSession) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		sm.mu.RLock()
		cleared := session.Help == nil && session.pendingHelpID == ""
		sm.mu.RUnlock()
		if cleared {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("协助端槽位未按防抖窗口清空")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
