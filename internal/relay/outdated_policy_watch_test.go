package relay

import (
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/proto"
)

// 低版本中继限时策略的失效缺口：watcher 生命周期（share 重连保留协助端）、P2P 租约与
// 直连判定、冷却对自报版本的依赖、面向协助端的消息措辞。
// watcher 计时相关用例用真实时钟 + 很小的时限（与 TestOutdatedWatcherDisconnectsAfterLimit
// 一致），避免与注入时钟竞争。

// newOutdatedWatchServer 起一个真实时钟、可注入冷却参数的 Server（不含注入时钟）。
func newOutdatedWatchServer(t *testing.T, limit, cooldown time.Duration) *Server {
	t.Helper()
	srv, err := NewServer(&Config{
		CodeTTL:               30 * time.Minute,
		CodeLength:            10,
		MinClientVersion:      "v1.3.0",
		OutdatedRelayLimit:    limit,
		OutdatedCooldown:      cooldown,
		OutdatedCooldownSet:   true,
		outdatedCheckInterval: 2 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	close(srv.outdatedStart)
	return srv
}

// lastErrorText 返回连接上最后一条 MsgError 的 (code, message)；没有则返回空串。
func lastErrorText(t *testing.T, conn *reuseProtocolConn) (string, string) {
	t.Helper()
	var code, text string
	for _, msg := range conn.messages(t) {
		if msg.Type != proto.MsgError {
			continue
		}
		var errMsg proto.ErrorMessage
		if err := proto.DecodePayload(&msg, &errMsg); err != nil {
			t.Fatalf("解析 MsgError: %v", err)
		}
		code, text = errMsg.Code, errMsg.Message
	}
	return code, text
}

// waitForHelpDisconnect 等待 help 连接被关闭并收到指定错误码；超时 fatal。
func waitForHelpDisconnect(t *testing.T, helpConn *reuseProtocolConn, wantCode string) (string, string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if helpConn.isClosed() {
			if code, text := lastErrorText(t, helpConn); code == wantCode {
				return code, text
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	code, text := lastErrorText(t, helpConn)
	t.Fatalf("3 秒内未看到 %s 断开+错误（closed=%v, lastError=%q/%q）", wantCode, helpConn.isClosed(), code, text)
	return "", ""
}

// TestSessionRelayStateCountsAfterP2PLeaseDies P2P 直连中途断开后必须回到中继计时：
// share 心跳上报 p2p_alive=false 后 relay 已在为这对会话转发回落流量，若 watcher
// 仍按换代标记把会话当直连，限时就会静默失效。
func TestSessionRelayStateCountsAfterP2PLeaseDies(t *testing.T) {
	srv := newOutdatedWatchServer(t, 40*time.Millisecond, 5*time.Minute)

	shareConn := &reuseProtocolConn{remoteAddr: "10.0.0.2:5000"}
	share := &ClientConn{ID: "share", Version: "v1.4.0", ClientID: "cid-share", Conn: shareConn}
	if _, err := srv.sessions.CreateSession("OUTDATED03", share, 30*time.Minute, "", "10.0.0.2", 100, 1000); err != nil {
		t.Fatal(err)
	}
	// share 上报过 P2P 状态（租约有效），随后这一代打通直连。
	srv.sessions.UpdateP2PStatus(share.ID, true, time.Now())
	helpConn := &reuseProtocolConn{remoteAddr: "10.0.0.3:5000"}
	help := &ClientConn{ID: "help", Version: "v1.2.0", ClientID: "cid-help", Conn: helpConn}
	if closeConn := srv.handleJoin(help, proto.JoinRequest{Code: "OUTDATED03", ClientID: "cid-help"}); closeConn {
		t.Fatal("join 不应断开")
	}
	sid := srv.sessions.sessionIDByShareConn(share.ID)
	srv.sessions.MarkP2PConnected(help.ID, time.Now().Unix(), proto.P2PPathDirect)
	if active, direct := srv.sessions.SessionRelayState(sid, share.ID, help.ID); !active || !direct {
		t.Fatalf("租约有效期间应视为直连: active=%v direct=%v", active, direct)
	}

	// 租约有效期间不计时：远超时限也不得断开。
	time.Sleep(300 * time.Millisecond)
	if helpConn.isClosed() {
		t.Fatal("P2P 直连期间不应被限时断开")
	}

	// P2P 断开：share 心跳上报 p2p_alive=false，租约清零；流量回落中继，计时必须恢复。
	srv.sessions.UpdateP2PStatus(share.ID, false, time.Now())
	if _, direct := srv.sessions.SessionRelayState(sid, share.ID, help.ID); direct {
		t.Fatal("P2P 断开后不应再视为直连")
	}
	_, text := waitForHelpDisconnect(t, helpConn, proto.ErrCodeOutdatedRelayLimit)
	if rem := srv.outdatedCooldown.remaining(outdatedCooldownKey(help), time.Now()); rem <= 0 {
		t.Fatalf("断开后应把 help 记入冷却，实际剩余 %v", rem)
	}
	if text == "" {
		t.Fatal("断开错误应带提示文案")
	}
}

// TestSessionRelayStateKeepsDirectForSilentOldShare 老客户端（v1.2.x/v1.3.x）的心跳不带
// p2p_alive 字段，协议上无法区分「无上报能力」与「报告断开」：这类心跳绝不能清掉租约或
// 记为「已上报」，否则真实 P2P 直连会被误判成中继而限时断开。
func TestSessionRelayStateKeepsDirectForSilentOldShare(t *testing.T) {
	srv := newOutdatedWatchServer(t, 40*time.Millisecond, 5*time.Minute)

	// 经 handleMessage 注册，share.Type 才会是 connStateShare，后续心跳走真实处理路径。
	shareConn := &reuseProtocolConn{remoteAddr: "10.0.0.2:5000"}
	share := &ClientConn{ID: "share", Conn: shareConn}
	regMsg, _ := proto.NewMessage(proto.MsgRegisterRequest, &proto.RegisterRequest{
		Version: "v1.2.3", ClientID: "cid-share",
	})
	if srv.handleMessage(share, regMsg) {
		t.Fatal("share 注册不应断开")
	}
	var code string
	for _, m := range shareConn.messages(t) {
		if m.Type == proto.MsgRegisterResponse {
			var resp proto.RegisterResponse
			if err := proto.DecodePayload(&m, &resp); err != nil {
				t.Fatal(err)
			}
			code = resp.Code
		}
	}
	if code == "" {
		t.Fatal("share 应收到 RegisterResponse")
	}
	helpConn := &reuseProtocolConn{remoteAddr: "10.0.0.3:5000"}
	help := &ClientConn{ID: "help", Conn: helpConn}
	joinMsg, _ := proto.NewMessage(proto.MsgJoinRequest, &proto.JoinRequest{Code: code, Version: "v1.2.0"})
	if srv.handleMessage(help, joinMsg) {
		t.Fatal("join 不应断开")
	}
	sid := srv.sessions.sessionIDByShareConn(share.ID)
	srv.sessions.MarkP2PConnected(help.ID, time.Now().Unix(), proto.P2PPathDirect)

	// 老式心跳：payload 只有 timestamp，没有 p2p_alive 字段（v1.3.1 及更早的线上格式）。
	oldHB := &proto.Message{Type: proto.MsgHeartbeat, Payload: []byte(`{"timestamp":1700000000}`)}
	if srv.handleMessage(share, oldHB) {
		t.Fatal("老式心跳不应断开连接")
	}
	if _, direct := srv.sessions.SessionRelayState(sid, share.ID, help.ID); !direct {
		t.Fatal("不带 p2p_alive 的老式心跳不得把真实直连改判为中继")
	}

	// 老客户端没有后续上报可用：直连期间必须一直暂停计时。
	time.Sleep(300 * time.Millisecond)
	if helpConn.isClosed() {
		t.Fatal("老客户端真实直连不应被限时断开")
	}
	if _, direct := srv.sessions.SessionRelayState(sid, share.ID, help.ID); !direct {
		t.Fatal("未上报 P2P 状态的老客户端应按 p2p_connected 推断直连")
	}
}

// TestNewClientExplicitFalseHeartbeatStopsDirectCount 新客户端（v1.4.0+）P2P 断开时心跳
// 显式带 p2p_alive:false：必须清租约并按中继计时，watcher 在限时内断开。
func TestNewClientExplicitFalseHeartbeatStopsDirectCount(t *testing.T) {
	srv := newOutdatedWatchServer(t, 40*time.Millisecond, 5*time.Minute)

	shareConn := &reuseProtocolConn{remoteAddr: "10.0.0.2:5000"}
	share := &ClientConn{ID: "share", Conn: shareConn}
	regMsg, _ := proto.NewMessage(proto.MsgRegisterRequest, &proto.RegisterRequest{
		Version: "v1.4.0", ClientID: "cid-share", P2PAlive: boolPtr(true),
	})
	if srv.handleMessage(share, regMsg) {
		t.Fatal("share 注册不应断开")
	}
	var code string
	for _, m := range shareConn.messages(t) {
		if m.Type == proto.MsgRegisterResponse {
			var resp proto.RegisterResponse
			if err := proto.DecodePayload(&m, &resp); err != nil {
				t.Fatal(err)
			}
			code = resp.Code
		}
	}
	helpConn := &reuseProtocolConn{remoteAddr: "10.0.0.3:5000"}
	help := &ClientConn{ID: "help", Conn: helpConn}
	joinMsg, _ := proto.NewMessage(proto.MsgJoinRequest, &proto.JoinRequest{Code: code, Version: "v1.2.0"})
	if srv.handleMessage(help, joinMsg) {
		t.Fatal("join 不应断开")
	}
	sid := srv.sessions.sessionIDByShareConn(share.ID)
	srv.sessions.MarkP2PConnected(help.ID, time.Now().Unix(), proto.P2PPathDirect)

	// 新客户端明确上报 P2P 已断开（字段存在且为 false）：租约清零、恢复计时。
	hb, _ := proto.NewMessage(proto.MsgHeartbeat, &proto.Heartbeat{Timestamp: time.Now().Unix(), P2PAlive: boolPtr(false)})
	if srv.handleMessage(share, hb) {
		t.Fatal("心跳不应断开连接")
	}
	if _, direct := srv.sessions.SessionRelayState(sid, share.ID, help.ID); direct {
		t.Fatal("明确上报 p2p_alive=false 后不应再视为直连")
	}
	waitForHelpDisconnect(t, helpConn, proto.ErrCodeOutdatedRelayLimit)
}

// TestKeptHelpRespawnsOutdatedWatcher share 重连保留协助端后，低版本中继限时监督必须
// 按新 share 连接重启：旧 watcher 以旧连接 ID 为键，换代后查不到配对即退出；若不重启，
// 这对会话之后回落中继转发（P2P 断开）就永远不受限时约束。
func TestKeptHelpRespawnsOutdatedWatcher(t *testing.T) {
	srv := newOutdatedWatchServer(t, 500*time.Millisecond, 5*time.Minute)

	// share 注册（v1.4.0，会带 P2P 上报能力）、低版本 help 加入：watcher 随 join 启动。
	shareConn := &reuseProtocolConn{remoteAddr: "203.0.113.7:1"}
	share := &ClientConn{ID: "share-1", Conn: shareConn}
	regMsg, _ := proto.NewMessage(proto.MsgRegisterRequest, &proto.RegisterRequest{
		Version: "v1.4.0", ClientID: "cid-share", KeepHelp: "",
	})
	if srv.handleMessage(share, regMsg) {
		t.Fatal("share 注册不应断开")
	}
	var code string
	for _, m := range shareConn.messages(t) {
		if m.Type == proto.MsgRegisterResponse {
			var resp proto.RegisterResponse
			if err := proto.DecodePayload(&m, &resp); err != nil {
				t.Fatal(err)
			}
			code = resp.Code
		}
	}
	if code == "" {
		t.Fatal("share 应收到 RegisterResponse")
	}
	helpConn := &reuseProtocolConn{remoteAddr: "198.51.100.9:2"}
	help := &ClientConn{ID: "help", Conn: helpConn}
	joinMsg, _ := proto.NewMessage(proto.MsgJoinRequest, &proto.JoinRequest{Code: code, Version: "v1.2.0"})
	if srv.handleMessage(help, joinMsg) {
		t.Fatal("join 不应断开")
	}
	var helpTag string
	for _, m := range shareConn.messages(t) {
		if m.Type == proto.MsgSessionReady {
			var ready proto.SessionReady
			if err := proto.DecodePayload(&m, &ready); err != nil {
				t.Fatal(err)
			}
			helpTag = ready.HelpTag
		}
	}
	if len(helpTag) != 26 {
		t.Fatalf("应拿到协助端标识，实际 %q", helpTag)
	}

	// share 的 relay 连接闪断，随后带着「直连一直通着」声明重连：配对保留。
	srv.sessions.DisconnectClient("share-1")
	share2 := &ClientConn{ID: "share-2", Conn: shareConn}
	regMsg2, _ := proto.NewMessage(proto.MsgRegisterRequest, &proto.RegisterRequest{
		Version: "v1.4.0", ClientID: "cid-share", KeepHelp: helpTag, P2PAlive: boolPtr(true),
	})
	if srv.handleMessage(share2, regMsg2) {
		t.Fatal("share 重连不应断开")
	}
	if !srv.sessions.IsPaired(srv.sessions.sessionIDByShareConn("share-2"), "share-2", help.ID) {
		t.Fatal("前提不成立：重连后配对应被保留")
	}

	// P2P 中途断开：share 心跳上报 p2p_alive=false，流量回落中继转发。
	srv.sessions.UpdateP2PStatus("share-2", false, time.Now())

	// 重启后的 watcher 必须在时限内断开 help 并记冷却；不重启则永远等不到。
	_, text := waitForHelpDisconnect(t, helpConn, proto.ErrCodeOutdatedRelayLimit)
	if rem := srv.outdatedCooldown.remaining(outdatedCooldownKey(help), time.Now()); rem <= 0 {
		t.Fatalf("断开后应把 help 记入冷却，实际剩余 %v", rem)
	}
	if text == "" {
		t.Fatal("断开错误应带提示文案")
	}
}

// TestOutdatedCooldownHitsRegardlessOfClaimedVersion 冷却表命中就拒，不看自报版本：
// 版本号是客户端自报的，被冷却端把版本号改大就能同时绕过冷却检查和升级提示。
func TestOutdatedCooldownHitsRegardlessOfClaimedVersion(t *testing.T) {
	srv, now := newOutdatedTestServer(t, 30*time.Minute, 5*time.Minute)

	help := &ClientConn{ID: "help", Version: "v1.2.0", ClientID: "cid-help", Conn: &reuseProtocolConn{remoteAddr: "10.0.0.3:5000"}}
	srv.recordOutdatedCooldown(help, *now)

	// 同一来源重连时谎报高版本：仍必须命中冷却表被拒，且不叫新版用户去升级。
	conn := &reuseProtocolConn{remoteAddr: "10.0.0.3:6000"}
	forged := &ClientConn{ID: "help-forged", Version: "v9.9.9", ClientID: "cid-help", Conn: conn}
	if closeConn := srv.handleJoin(forged, proto.JoinRequest{Code: "WHATEVER01", ClientID: "cid-help"}); closeConn {
		t.Fatal("冷却拒绝不应断开连接")
	}
	if forged.joinFailures != 0 || forged.realJoinFailures != 0 {
		t.Fatalf("冷却拒绝不应计失败：joinFailures=%d real=%d", forged.joinFailures, forged.realJoinFailures)
	}
	resp := parseLastJoinResponse(t, &conn.buf)
	if resp.Success {
		t.Fatal("谎报高版本也应命中冷却表被拒")
	}
	if !contains(resp.Error, "冷却") {
		t.Fatalf("拒绝响应应说明冷却中: %q", resp.Error)
	}
	if contains(resp.Error, "过低") || contains(resp.Error, "升级") {
		t.Fatalf("自报版本已不低时不应叫用户升级: %q", resp.Error)
	}
}

// TestLimitReachedMessageUsesPairWordingForFreshHelp 只有 share 过低、watcher 超时断开时，
// 发给（版本正常）协助端的消息必须说明是「被协助端」的版本，不能让协助端以为是自己该升级。
func TestLimitReachedMessageUsesPairWordingForFreshHelp(t *testing.T) {
	srv := newOutdatedWatchServer(t, 40*time.Millisecond, 5*time.Minute)

	shareConn := &reuseProtocolConn{remoteAddr: "10.0.0.2:5000"}
	share := &ClientConn{ID: "share", Version: "v1.2.0", ClientID: "cid-share", Conn: shareConn}
	if _, err := srv.sessions.CreateSession("OUTDATED05", share, 30*time.Minute, "", "10.0.0.2", 100, 1000); err != nil {
		t.Fatal(err)
	}
	helpConn := &reuseProtocolConn{remoteAddr: "10.0.0.3:5000"}
	help := &ClientConn{ID: "help", Version: "v1.4.1", ClientID: "cid-help", Conn: helpConn}
	if closeConn := srv.handleJoin(help, proto.JoinRequest{Code: "OUTDATED05", ClientID: "cid-help"}); closeConn {
		t.Fatal("join 不应断开")
	}

	_, helpText := waitForHelpDisconnect(t, helpConn, proto.ErrCodeOutdatedRelayLimit)
	if !contains(helpText, "被协助端") || !contains(helpText, "v1.2.0") {
		t.Fatalf("协助端应看到「被协助端」措辞与对方版本: %q", helpText)
	}
	_, shareText := lastErrorText(t, shareConn)
	if contains(shareText, "被协助端") || !contains(shareText, "v1.2.0") {
		t.Fatalf("share 端应看到自身措辞: %q", shareText)
	}
}

// TestShareCooldownRejectUsesPairWording share 处于冷却、被拒的是协助端时，拒绝消息
// 必须说明是「被协助端」在冷却，不能写成「当前客户端版本过低」让协助端去升级。
func TestShareCooldownRejectUsesPairWording(t *testing.T) {
	srv, now := newOutdatedTestServer(t, 30*time.Minute, 5*time.Minute)

	shareConn := &reuseProtocolConn{remoteAddr: "10.0.0.2:5000"}
	share := &ClientConn{ID: "share", Version: "v1.2.0", ClientID: "cid-share", Conn: shareConn}
	if _, err := srv.sessions.CreateSession("OUTDATED06", share, 30*time.Minute, "", "10.0.0.2", 100, 1000); err != nil {
		t.Fatal(err)
	}
	srv.recordOutdatedCooldown(share, *now)

	helpConn := &reuseProtocolConn{remoteAddr: "10.0.0.3:5000"}
	help := &ClientConn{ID: "help", Version: "v1.4.1", ClientID: "cid-help", Conn: helpConn}
	if closeConn := srv.handleJoin(help, proto.JoinRequest{Code: "OUTDATED06", ClientID: "cid-help"}); closeConn {
		t.Fatal("冷却拒绝不应断开连接")
	}
	resp := parseLastJoinResponse(t, &helpConn.buf)
	if resp.Success {
		t.Fatal("share 冷却期内 join 应被拒")
	}
	if !contains(resp.Error, "被协助端") {
		t.Fatalf("协助端应看到「被协助端」措辞: %q", resp.Error)
	}
	if contains(resp.Error, "当前客户端") {
		t.Fatalf("不应写成协助端自己的版本过低: %q", resp.Error)
	}
}

// TestSessionRelayStateCountsAfterHonestFalseAcrossShareGeneration share 换代（非
// kept-help）后，新代 share 诚实上报 p2p_alive=false 必须让直连判定落回中继计时：
// 旧代残留的 reportedBy 不得让本代上报被当成「从未上报」而退回旧推断逃过计时。
func TestSessionRelayStateCountsAfterHonestFalseAcrossShareGeneration(t *testing.T) {
	srv := newOutdatedWatchServer(t, 40*time.Millisecond, 5*time.Minute)

	share1 := &ClientConn{ID: "share-1", Version: "v1.4.0", ClientID: "cid-share", Conn: &reuseProtocolConn{remoteAddr: "10.0.0.2:5000"}}
	if _, err := srv.sessions.CreateSession("OUTDATED07", share1, 30*time.Minute, "cid-share", "10.0.0.2", 100, 1000); err != nil {
		t.Fatal(err)
	}
	// 上一代 share 上报过 P2P 存活；随后连接换代（普通重连，不声明保留协助端）。
	srv.sessions.UpdateP2PStatus("share-1", true, time.Now())
	share2 := &ClientConn{ID: "share-2", Version: "v1.4.0", ClientID: "cid-share", Conn: &reuseProtocolConn{remoteAddr: "10.0.0.2:5001"}}
	if _, ok := srv.sessions.ReuseSessionByClientID("cid-share", share2); !ok {
		t.Fatal("share 重连复用会话失败")
	}
	sid := srv.sessions.sessionIDByShareConn("share-2")
	if !srv.sessions.MarkShareReady(sid, "share-2") {
		t.Fatal("MarkShareReady 失败")
	}
	helpConn := &reuseProtocolConn{remoteAddr: "10.0.0.3:5000"}
	help := &ClientConn{ID: "help", Version: "v1.2.0", ClientID: "cid-help", Conn: helpConn}
	if closeConn := srv.handleJoin(help, proto.JoinRequest{Code: "OUTDATED07", ClientID: "cid-help"}); closeConn {
		t.Fatal("join 不应断开")
	}
	// 旧版协助端只报得出无路径的 p2p_connected；流量计数默认关闭，推断不出 udp_relay。
	srv.sessions.MarkP2PConnected(help.ID, time.Now().Unix(), "")
	// 本代 share 诚实上报 P2P 已断开：必须恢复中继计时。
	srv.sessions.UpdateP2PStatus("share-2", false, time.Now())
	if _, direct := srv.sessions.SessionRelayState(sid, "share-2", help.ID); direct {
		t.Fatal("换代后诚实上报 false 不应再视为直连")
	}
	waitForHelpDisconnect(t, helpConn, proto.ErrCodeOutdatedRelayLimit)
}

// sessionIDByShareConn 测试辅助：按 share 连接 ID 找会话 ID。
func (sm *SessionManager) sessionIDByShareConn(shareConnID string) string {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	session := sm.byConnID[shareConnID]
	if session == nil {
		return ""
	}
	return session.ID
}
