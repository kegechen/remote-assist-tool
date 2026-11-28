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
	m, _ := proto.NewMessage(proto.MsgRegisterRequest, &proto.RegisterRequest{Version: "v1.3.1", P2PAlive: true})
	srv.handleMessage(share, m)
	got := leaseOf(t, srv.sessions, share.ID)
	now := time.Now().Unix()
	if !got.alive || got.since < now-2 || got.since > now || got.exp != got.since+120 {
		t.Fatalf("register p2p_alive 后 = %+v，期望 since≈%d exp=since+120", got, now)
	}

	// share 心跳报 false：立即清除。
	hb, _ := proto.NewMessage(proto.MsgHeartbeat, &proto.Heartbeat{Timestamp: now, P2PAlive: false})
	srv.handleMessage(share, hb)
	if got := leaseOf(t, srv.sessions, share.ID); got.alive || got.exp != 0 {
		t.Fatalf("share 心跳 false 后 = %+v，期望立即清除", got)
	}

	// share 心跳报 true：恢复。
	hb, _ = proto.NewMessage(proto.MsgHeartbeat, &proto.Heartbeat{Timestamp: now, P2PAlive: true})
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
	hb, _ = proto.NewMessage(proto.MsgHeartbeat, &proto.Heartbeat{Timestamp: now, P2PAlive: true})
	srv.handleMessage(help, hb)
	if after := leaseOf(t, srv.sessions, share.ID); after != before {
		t.Fatalf("协助端的 p2p_alive 心跳不应改动租约\n得到 %+v\n期望 %+v", after, before)
	}
}
