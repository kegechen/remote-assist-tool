package relay

import (
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"
)

// 会话快照（SessionManager.Snapshot / SnapshotWithShareAway）的会话层用例。

var snapT0 = time.Unix(1732770000, 0)

// snapPeer 构造一端连接：来源地址可控，身份串与接入时刻固定，便于逐字段核对快照。
func snapPeer(id, addr, version, host string, connectedAt time.Time) *ClientConn {
	return &ClientConn{ID: id, Version: version, Host: host, ConnectedAt: connectedAt, Conn: &addrConn{addr: addr}}
}

// snapCreate 注册并发布一个 share（CreateSession 创建的会话已可加入）。
func snapCreate(t *testing.T, sm *SessionManager, code string, share *ClientConn) *TunnelSession {
	t.Helper()
	session, err := sm.CreateSession(code, share, 30*time.Minute, share.ClientID, hostOnly(share.Conn.RemoteAddr()), 100, 1000)
	if err != nil {
		t.Fatalf("CreateSession(%s): %v", code, err)
	}
	return session
}

// snapPair 协助端加入并激活数据面。
func snapPair(t *testing.T, sm *SessionManager, code, sessionID, shareID string, help *ClientConn) {
	t.Helper()
	if _, err := sm.JoinSession(code, help); err != nil {
		t.Fatalf("JoinSession(%s): %v", code, err)
	}
	if !sm.ActivateDataPlane(sessionID, shareID, help.ID) {
		t.Fatalf("ActivateDataPlane(%s) 失败", sessionID)
	}
}

func onlyView(t *testing.T, views []SessionView) SessionView {
	t.Helper()
	if len(views) != 1 {
		t.Fatalf("快照应有 1 个会话，得到 %d 个: %+v", len(views), views)
	}
	return views[0]
}

// 只有 share：协助端字段为空，连接方式为等待，中转字节为零，逐字段核对。
func TestSnapshotShareOnly(t *testing.T) {
	sm := NewSessionManager()
	share := snapPeer("c-share", "192.0.2.10:50001", "v1.3.1", "user@share-host linux amd64", snapT0)
	share.ClientID = "client-1"
	before := time.Now().UnixMilli()
	session := snapCreate(t, sm, "SNAPONLY", share)
	v := onlyView(t, sm.Snapshot())
	after := time.Now().UnixMilli()

	if v.SampledAtMS < before || v.SampledAtMS > after {
		t.Errorf("SampledAtMS = %d，应在 [%d, %d] 内", v.SampledAtMS, before, after)
	}
	want := SessionView{
		SessionID:    session.ID,
		Code:         "SNAPONLY",
		ShareIP:      "192.0.2.10",
		ShareHost:    "user@share-host linux amd64",
		ShareVersion: "v1.3.1",
		CreatedAt:    session.CreatedAt.Unix(),
		ExpiresAt:    session.ExpiresAt.Unix(),
		Share: PeerView{
			ConnID: "c-share", ClientID: "client-1", Host: "user@share-host linux amd64", Version: "v1.3.1",
			Addr: "192.0.2.10:50001", ConnectedAt: snapT0.Unix(),
		},
		ConnMode:    ConnModeWaiting,
		SampledAtMS: v.SampledAtMS,
	}
	if !reflect.DeepEqual(v, want) {
		t.Fatalf("只有 share 的快照\n得到 %+v\n期望 %+v", v, want)
	}
}

// share 与协助端都在：两端身份、来源地址、地址通告（含 STUN 来源与推测地址标志）都进快照。
func TestSnapshotShareAndHelp(t *testing.T) {
	sm := NewSessionManager()
	share := snapPeer("c-share", "203.0.113.7:50001", "v1.3.1", "user@share-host linux amd64", snapT0)
	share.ClientID = "client-1"
	help := snapPeer("c-help", "198.51.100.20:50002", "v1.3.0", "user@help-host windows amd64", snapT0.Add(30*time.Second))
	session := snapCreate(t, sm, "SNAPPAIR", share)
	snapPair(t, sm, "SNAPPAIR", session.ID, share.ID, help)

	sm.UpdatePeerAddr(share.ID, "203.0.113.7:40001", "192.0.2.105:40001", "cone", "stun.example.test:3478", 21, false)
	sm.UpdatePeerAddr(help.ID, "198.51.100.20:40002", "192.0.2.109:40002", "symmetric", "", 0, true)

	v := onlyView(t, sm.Snapshot())
	want := SessionView{
		SessionID:    session.ID,
		Code:         "SNAPPAIR",
		ShareIP:      "203.0.113.7",
		ShareHost:    "user@share-host linux amd64",
		ShareVersion: "v1.3.1",
		ShareNAT:     "cone",
		HelpOnline:   true,
		HelpIP:       "198.51.100.20",
		HelpHost:     "user@help-host windows amd64",
		HelpVersion:  "v1.3.0",
		CreatedAt:    session.CreatedAt.Unix(),
		ExpiresAt:    session.ExpiresAt.Unix(),
		Share: PeerView{
			ConnID: "c-share", ClientID: "client-1", Host: "user@share-host linux amd64", Version: "v1.3.1",
			Addr: "203.0.113.7:50001", PublicAddr: "203.0.113.7:40001", PrivateAddr: "192.0.2.105:40001", NAT: "cone",
			STUNServer: "stun.example.test:3478", STUNMs: 21, ConnectedAt: snapT0.Unix(),
		},
		Help: &PeerView{
			ConnID: "c-help", Host: "user@help-host windows amd64", Version: "v1.3.0",
			Addr: "198.51.100.20:50002", PublicAddr: "198.51.100.20:40002", PrivateAddr: "192.0.2.109:40002", NAT: "symmetric",
			ConnectedAt: snapT0.Add(30 * time.Second).Unix(), PublicAddrGuessed: true,
		},
		ConnMode:    ConnModeRelay,
		SampledAtMS: v.SampledAtMS,
	}
	if !reflect.DeepEqual(v, want) {
		t.Fatalf("share+help 的快照\n得到 %+v\n期望 %+v", v, want)
	}

	// 同一端之后拿到了真实 STUN 结果：推测标志清掉。
	sm.UpdatePeerAddr(help.ID, "198.51.100.20:41000", "192.0.2.109:40002", "symmetric", "stun.example.test:3479", 35, false)
	v = onlyView(t, sm.Snapshot())
	if v.Help.PublicAddrGuessed || v.Help.STUNServer != "stun.example.test:3479" || v.Help.STUNMs != 35 {
		t.Fatalf("再次通告后 help = %+v", *v.Help)
	}
}

// 未接入时刻（零值）的连接 ConnectedAt 输出 0，而不是负数时间戳。
func TestSnapshotZeroConnectedAt(t *testing.T) {
	sm := NewSessionManager()
	share := snapPeer("c-share", "192.0.2.10:50001", "v1.3.1", "", time.Time{})
	snapCreate(t, sm, "SNAPZERO", share)
	if v := onlyView(t, sm.Snapshot()); v.Share.ConnectedAt != 0 {
		t.Fatalf("ConnectedAt = %d，零值时刻应输出 0", v.Share.ConnectedAt)
	}
}

// 协助端断线后的防抖窗口内：Help 仍是断开前的连接，HelpOnline=false、HelpReconnecting=true，
// 连接方式回到等待；窗口内换上新协助端后，旧协助端的地址通告与 STUN 来源不沿用。
func TestSnapshotHelpReconnecting(t *testing.T) {
	sm := NewSessionManager()
	share := snapPeer("c-share", "203.0.113.7:50001", "v1.3.1", "", snapT0)
	help := snapPeer("c-help", "198.51.100.20:50002", "v1.3.1", "", snapT0)
	session := snapCreate(t, sm, "SNAPBOUNCE", share)
	snapPair(t, sm, "SNAPBOUNCE", session.ID, share.ID, help)
	sm.UpdatePeerAddr(help.ID, "198.51.100.20:40002", "192.0.2.109:40002", "cone", "stun.example.test:3478", 40, true)

	if sm.DisconnectClient(help.ID) == nil {
		t.Fatal("DisconnectClient(help) 应返回结果")
	}
	v := onlyView(t, sm.Snapshot())
	if v.HelpOnline || !v.HelpReconnecting || v.Help == nil || v.Help.ConnID != "c-help" || v.ConnMode != ConnModeWaiting {
		t.Fatalf("防抖窗口内: online=%v reconnecting=%v mode=%q help=%+v", v.HelpOnline, v.HelpReconnecting, v.ConnMode, v.Help)
	}
	if v.HelpIP != "198.51.100.20" {
		t.Errorf("防抖窗口内 HelpIP = %q，应仍是断开前的连接", v.HelpIP)
	}

	help2 := snapPeer("c-help-2", "198.51.100.21:50003", "v1.3.1", "", snapT0.Add(time.Minute))
	snapPair(t, sm, "SNAPBOUNCE", session.ID, share.ID, help2)
	v = onlyView(t, sm.Snapshot())
	if !v.HelpOnline || v.HelpReconnecting || v.ConnMode != ConnModeRelay {
		t.Fatalf("新协助端加入后: online=%v reconnecting=%v mode=%q", v.HelpOnline, v.HelpReconnecting, v.ConnMode)
	}
	wantHelp := PeerView{ConnID: "c-help-2", Version: "v1.3.1", Addr: "198.51.100.21:50003", ConnectedAt: snapT0.Add(time.Minute).Unix()}
	if v.Help == nil || *v.Help != wantHelp {
		t.Fatalf("新协助端不应沿用上一位的地址通告\n得到 %+v\n期望 %+v", v.Help, wantHelp)
	}
}

// 防抖窗口过完仍没回来：Help 清空，快照里不再有协助端。
func TestSnapshotHelpGoneAfterDebounce(t *testing.T) {
	old := helpDisconnectDebounce
	helpDisconnectDebounce = 10 * time.Millisecond
	defer func() { helpDisconnectDebounce = old }()

	sm := NewSessionManager()
	share := snapPeer("c-share", "203.0.113.7:50001", "v1.3.1", "", snapT0)
	help := snapPeer("c-help", "198.51.100.20:50002", "v1.3.1", "", snapT0)
	session := snapCreate(t, sm, "SNAPGONE", share)
	snapPair(t, sm, "SNAPGONE", session.ID, share.ID, help)
	sm.DisconnectClient(help.ID)

	deadline := time.Now().Add(5 * time.Second)
	for {
		v := onlyView(t, sm.Snapshot())
		if v.Help == nil {
			if v.HelpOnline || v.HelpReconnecting || v.HelpIP != "" || v.ConnMode != ConnModeWaiting {
				t.Fatalf("协助端清空后: %+v", v)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("防抖窗口过后协助端仍在: %+v", v)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// share 掉线、协助端仍连着：不进 sessions，进 away，只带会话本身与协助端一侧的字段；
// share 掉线且没有协助端、已关闭的会话两边都不进。同一次调用里采样时刻相同。
func TestSnapshotWithShareAway(t *testing.T) {
	sm := NewSessionManager()

	// A：share 在线、有协助端。
	shareA := snapPeer("c-share-a", "192.0.2.10:50001", "v1.3.1", "", snapT0)
	a := snapCreate(t, sm, "SNAPAWAYA", shareA)
	snapPair(t, sm, "SNAPAWAYA", a.ID, shareA.ID, snapPeer("c-help-a", "198.51.100.10:50002", "v1.3.1", "", snapT0))

	// B：share 掉线、协助端仍在 → away。
	shareB := snapPeer("c-share-b", "192.0.2.11:50003", "v1.3.1", "user@share-b linux amd64", snapT0)
	b := snapCreate(t, sm, "SNAPAWAYB", shareB)
	helpB := snapPeer("c-help-b", "198.51.100.20:50004", "v1.3.0", "user@help-host windows amd64", snapT0.Add(30*time.Second))
	snapPair(t, sm, "SNAPAWAYB", b.ID, shareB.ID, helpB)
	sm.UpdatePeerAddr(helpB.ID, "198.51.100.20:40004", "192.0.2.109:40004", "cone", "stun.example.test:3478", 18, false)
	sm.DisconnectClient(shareB.ID)

	// C：share 掉线、没有协助端 → 两边都不进。
	shareC := snapPeer("c-share-c", "192.0.2.12:50005", "v1.3.1", "", snapT0)
	snapCreate(t, sm, "SNAPAWAYC", shareC)
	sm.DisconnectClient(shareC.ID)

	// D：share 掉线、协助端仍在，但会话已标记关闭 → 两边都不进。
	shareD := snapPeer("c-share-d", "192.0.2.13:50006", "v1.3.1", "", snapT0)
	d := snapCreate(t, sm, "SNAPAWAYD", shareD)
	snapPair(t, sm, "SNAPAWAYD", d.ID, shareD.ID, snapPeer("c-help-d", "198.51.100.13:50007", "v1.3.1", "", snapT0))
	sm.DisconnectClient(shareD.ID)
	sm.mu.Lock()
	d.closed = true
	sm.mu.Unlock()

	views, away := sm.SnapshotWithShareAway()
	if len(views) != 1 || views[0].SessionID != a.ID {
		t.Fatalf("sessions 应只有 A，得到 %+v", views)
	}
	if len(away) != 1 {
		t.Fatalf("away 应只有 B，得到 %+v", away)
	}
	if views[0].SampledAtMS == 0 || away[0].SampledAtMS != views[0].SampledAtMS {
		t.Errorf("同一次快照的采样时刻应相同: sessions=%d away=%d", views[0].SampledAtMS, away[0].SampledAtMS)
	}
	sm.mu.RLock()
	expiresB := b.ExpiresAt.Unix()
	sm.mu.RUnlock()
	want := SessionView{
		SessionID:   b.ID,
		Code:        "SNAPAWAYB",
		HelpOnline:  true,
		HelpIP:      "198.51.100.20",
		HelpHost:    "user@help-host windows amd64",
		HelpVersion: "v1.3.0",
		CreatedAt:   b.CreatedAt.Unix(),
		ExpiresAt:   expiresB,
		Help: &PeerView{
			ConnID: "c-help-b", Host: "user@help-host windows amd64", Version: "v1.3.0",
			Addr: "198.51.100.20:50004", PublicAddr: "198.51.100.20:40004", PrivateAddr: "192.0.2.109:40004", NAT: "cone",
			STUNServer: "stun.example.test:3478", STUNMs: 18, ConnectedAt: snapT0.Add(30 * time.Second).Unix(),
		},
		ConnMode:    "",
		SampledAtMS: away[0].SampledAtMS,
	}
	if !reflect.DeepEqual(away[0], want) {
		t.Fatalf("away 里的会话\n得到 %+v\n期望 %+v", away[0], want)
	}

	// Snapshot 与 SnapshotWithShareAway 的 sessions 部分一致。
	if got := sm.Snapshot(); len(got) != 1 || got[0].SessionID != a.ID {
		t.Fatalf("Snapshot 应只有 A，得到 %+v", got)
	}

	// B 的协助端在防抖窗口内：仍在 away，标为重连中。
	sm.DisconnectClient(helpB.ID)
	_, away = sm.SnapshotWithShareAway()
	if len(away) != 1 || away[0].HelpOnline || !away[0].HelpReconnecting {
		t.Fatalf("away 协助端断线防抖中: %+v", away)
	}
}

// 两端来自同一个公网 IP 时标为同网；不同 IP、没有协助端时不标。
func TestSnapshotSameNetwork(t *testing.T) {
	sm := NewSessionManager()
	same := snapPeer("c-share-1", "203.0.113.7:50001", "v1.3.1", "", snapT0)
	s1 := snapCreate(t, sm, "SNAPSAME", same)
	snapPair(t, sm, "SNAPSAME", s1.ID, same.ID, snapPeer("c-help-1", "203.0.113.7:50002", "v1.3.1", "", snapT0))

	diff := snapPeer("c-share-2", "192.0.2.10:50003", "v1.3.1", "", snapT0)
	s2 := snapCreate(t, sm, "SNAPDIFF", diff)
	snapPair(t, sm, "SNAPDIFF", s2.ID, diff.ID, snapPeer("c-help-2", "198.51.100.20:50004", "v1.3.1", "", snapT0))

	alone := snapPeer("c-share-3", "203.0.113.8:50005", "v1.3.1", "", snapT0)
	s3 := snapCreate(t, sm, "SNAPALONE", alone)

	got := map[string]bool{}
	for _, v := range sm.Snapshot() {
		got[v.SessionID] = v.SameNetwork
	}
	if len(got) != 3 || !got[s1.ID] || got[s2.ID] || got[s3.ID] {
		t.Fatalf("同网标记 = %v（期望 %s=true，%s、%s=false）", got, s1.ID, s2.ID, s3.ID)
	}
}

// 排序按 CreatedAt、再按 SessionID 升序，多次取结果一致（会话表是 map，遍历顺序随机）。
func TestSnapshotSortStable(t *testing.T) {
	sm := NewSessionManager()
	var online, away []*TunnelSession
	for i, code := range []string{"SNAPSORT1", "SNAPSORT2", "SNAPSORT3", "SNAPSORT4", "SNAPSORT5"} {
		share := snapPeer("c-share-"+code, "192.0.2.10:5000"+string(rune('1'+i)), "v1.3.1", "", snapT0)
		online = append(online, snapCreate(t, sm, code, share))
	}
	for _, code := range []string{"SNAPSORTA", "SNAPSORTB", "SNAPSORTC"} {
		share := snapPeer("c-share-"+code, "192.0.2.20:50001", "v1.3.1", "", snapT0)
		s := snapCreate(t, sm, code, share)
		snapPair(t, sm, code, s.ID, share.ID, snapPeer("c-help-"+code, "198.51.100.20:50002", "v1.3.1", "", snapT0))
		sm.DisconnectClient(share.ID)
		away = append(away, s)
	}
	// 让几个会话的 CreatedAt 相同，排序只能靠 SessionID 定。
	sm.mu.Lock()
	for i, s := range online {
		s.CreatedAt = snapT0.Add(time.Duration(i%2) * time.Second)
	}
	for _, s := range away {
		s.CreatedAt = snapT0
	}
	sm.mu.Unlock()

	order := func(list []*TunnelSession) []string {
		sorted := append([]*TunnelSession(nil), list...)
		sort.Slice(sorted, func(i, j int) bool {
			if !sorted[i].CreatedAt.Equal(sorted[j].CreatedAt) {
				return sorted[i].CreatedAt.Before(sorted[j].CreatedAt)
			}
			return sorted[i].ID < sorted[j].ID
		})
		ids := make([]string, len(sorted))
		for i, s := range sorted {
			ids[i] = s.ID
		}
		return ids
	}
	ids := func(views []SessionView) []string {
		out := make([]string, len(views))
		for i, v := range views {
			out[i] = v.SessionID
		}
		return out
	}
	wantOnline, wantAway := order(online), order(away)
	for i := 0; i < 20; i++ {
		views, aw := sm.SnapshotWithShareAway()
		if got := ids(views); !reflect.DeepEqual(got, wantOnline) {
			t.Fatalf("第 %d 次 sessions 顺序 = %v，期望 %v", i, got, wantOnline)
		}
		if got := ids(aw); !reflect.DeepEqual(got, wantAway) {
			t.Fatalf("第 %d 次 away 顺序 = %v，期望 %v", i, got, wantAway)
		}
	}
}

// 快照与会话之间没有共享指针：改快照不影响会话，会话之后的变化也不会出现在旧快照里。
func TestSnapshotIsDeepCopy(t *testing.T) {
	sm := NewSessionManager()
	share := snapPeer("c-share", "203.0.113.7:50001", "v1.3.1", "user@share-host linux amd64", snapT0)
	help := snapPeer("c-help", "198.51.100.20:50002", "v1.3.1", "user@help-host windows amd64", snapT0)
	session := snapCreate(t, sm, "SNAPCOPY", share)
	snapPair(t, sm, "SNAPCOPY", session.ID, share.ID, help)
	sm.UpdatePeerAddr(help.ID, "198.51.100.20:40002", "192.0.2.109:40002", "cone", "", 0, false)

	first := onlyView(t, sm.Snapshot())
	first.Help.ConnID = "mutated"
	first.Help.PublicAddr = "mutated"
	first.Share.Host = "mutated"

	second := onlyView(t, sm.Snapshot())
	if second.Help == first.Help {
		t.Fatal("两次快照的 Help 指向同一个对象")
	}
	if second.Help.ConnID != "c-help" || second.Help.PublicAddr != "198.51.100.20:40002" || second.Share.Host != "user@share-host linux amd64" {
		t.Fatalf("改旧快照影响了会话: %+v / %+v", second.Share, *second.Help)
	}
	if help.ID != "c-help" || share.Host != "user@share-host linux amd64" {
		t.Fatal("改快照影响了连接本身")
	}

	sm.UpdatePeerAddr(help.ID, "198.51.100.20:49999", "192.0.2.109:40002", "symmetric", "", 0, false)
	if second.Help.PublicAddr != "198.51.100.20:40002" || second.Help.NAT != "cone" {
		t.Fatalf("会话之后的变化出现在了旧快照里: %+v", *second.Help)
	}
}

// 快照与会话变更并发进行（-race 下检查快照只在锁内读会话状态）。
func TestSnapshotConcurrentWithMutations(t *testing.T) {
	sm := NewSessionManager()
	share := snapPeer("c-share", "203.0.113.7:50001", "v1.3.1", "", snapT0)
	session := snapCreate(t, sm, "SNAPRACE", share)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			views, away := sm.SnapshotWithShareAway()
			for _, v := range append(views, away...) {
				if v.Help != nil {
					_ = v.Help.PublicAddr
				}
			}
		}
	}()
	for i := 0; i < 200; i++ {
		help := snapPeer("c-help-"+string(rune('a'+i%26))+string(rune('a'+i/26)), "198.51.100.20:50002", "v1.3.1", "", snapT0)
		if _, err := sm.JoinSession("SNAPRACE", help); err != nil {
			t.Fatalf("第 %d 次 JoinSession: %v", i, err)
		}
		sm.ActivateDataPlane(session.ID, share.ID, help.ID)
		sm.UpdatePeerAddr(help.ID, "198.51.100.20:40002", "192.0.2.109:40002", "cone", "stun.example.test:3478", int64(i), i%2 == 0)
		sm.UpdatePeerAddr(share.ID, "203.0.113.7:40001", "192.0.2.105:40001", "cone", "", 0, false)
		sm.DisconnectClient(help.ID)
	}
	close(stop)
	wg.Wait()
}
