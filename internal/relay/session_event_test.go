package relay

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/logger"
	"github.com/remote-assist/tool/pkg/relayext"
)

// 会话事件：会话每次状态变化在锁内构造、锁外投递一条事件，携带整份会话状态与当前
// 配对时段。协助码只以进程内指纹出现，明文不进入事件。

// sessionEventKinds 取一组事件里的全部 kind（按顺序）。
func sessionEventKinds(events []relayext.SessionEventData) []string {
	kinds := make([]string, 0, len(events))
	for _, ev := range events {
		kinds = append(kinds, ev.Kind)
	}
	return kinds
}

// TestSessionEventLifecycle 一轮创建 → 加入 → 激活 → 断开 → 清理：每类 kind 各至少一条，
// 事件里的会话字段与当时状态一致。
func TestSessionEventLifecycle(t *testing.T) {
	srv, err := NewServer(&Config{CodeTTL: time.Minute, CodeLength: 10})
	if err != nil {
		t.Fatal(err)
	}
	sink := &recordingSink{}
	srv.eventSink = sink

	share := &ClientConn{ID: "share-ev-1", ClientID: "cid-share", Host: "u@share-host linux amd64", Version: "v1.3.1", Conn: &capturingConn{remoteAddr: "192.0.2.10:1000"}}
	session, err := srv.sessions.CreateSession("ABCDEFGH", share, time.Minute, "cid-share", "192.0.2.10", 10, 100)
	if err != nil {
		t.Fatal(err)
	}

	help := &ClientConn{ID: "help-ev-1", Host: "h@help-host linux amd64", Version: "v1.3.1", Conn: &capturingConn{remoteAddr: "198.51.100.20:1000"}}
	if _, err := srv.sessions.JoinSession("ABCDEFGH", help); err != nil {
		t.Fatal(err)
	}
	if !srv.sessions.ActivateDataPlane(session.ID, share.ID, help.ID) {
		t.Fatal("激活失败")
	}

	// 地址通告：NAT 类型变化触发 addr 事件。
	if u := srv.sessions.UpdatePeerAddr(help.ID, "198.51.100.20:5000", "10.0.0.2:5000", "symmetric", "stun.example.test:3478", 30, false); u == nil {
		t.Fatal("地址通告应返回对端信息")
	}

	// P2P 上报：租约更新递增 revision 但不单独发事件；MarkP2PConnected 发 p2p 事件。
	srv.sessions.UpdateP2PStatus(share.ID, true, time.Now())
	srv.sessions.MarkP2PConnected(help.ID, time.Now().Unix(), "direct")

	// 断开（协助端）：deactivated（配对时段结束）。
	if result := srv.sessions.DisconnectClient(help.ID); result == nil {
		t.Fatal("断开协助端应有结果")
	}

	// share 端已无 pending 断连、会话两端不全且已到期：过期清理产生 closed。
	srv.sessions.mu.Lock()
	session.Share = nil
	session.Help = nil
	session.ExpiresAt = time.Now().Add(-time.Second)
	srv.sessions.mu.Unlock()
	srv.sessions.CleanupExpired()

	sessions, _, _, _ := sink.snapshot()
	have := map[string]int{}
	for _, ev := range sessions {
		have[ev.Kind]++
	}
	for _, kind := range []string{
		relayext.SessionKindCreated, relayext.SessionKindJoined,
		relayext.SessionKindActivated, relayext.SessionKindAddr,
		relayext.SessionKindP2P, relayext.SessionKindDeactivated, relayext.SessionKindClosed,
	} {
		if have[kind] == 0 {
			t.Errorf("缺少 kind=%s 的事件，全部 kind: %v", kind, sessionEventKinds(sessions))
		}
	}

	// closed 事件带 close_reason；deactivated 事件带已结束的配对时段。
	for _, ev := range sessions {
		if ev.Kind == relayext.SessionKindClosed && ev.Session.CloseReason != "expired" {
			t.Errorf("closed 的 close_reason 应为 expired，实际 %q", ev.Session.CloseReason)
		}
		if ev.Kind == relayext.SessionKindDeactivated && ev.Span != nil {
			if ev.Span.DeactiveTS == nil {
				t.Error("deactivated 事件的配对时段应有结束时刻")
			}
			if ev.Span.DeactiveReason == "" {
				t.Error("deactivated 事件的配对时段应有结束原因")
			}
		}
		if ev.Kind == relayext.SessionKindActivated && (ev.Span == nil || ev.Span.DeactiveTS != nil) {
			t.Errorf("activated 事件的配对时段应进行中，实际 %+v", ev.Span)
		}
	}
}

// TestSessionEventReused share 重连复用会话产生 reused 事件，且新一代两端身份随之更新。
func TestSessionEventReused(t *testing.T) {
	srv, err := NewServer(&Config{CodeTTL: time.Minute, CodeLength: 10})
	if err != nil {
		t.Fatal(err)
	}
	sink := &recordingSink{}
	srv.eventSink = sink

	share := &ClientConn{ID: "share-r-1", ClientID: "cid-reuse", Host: "u@share-host linux amd64", Version: "v1.3.1", Conn: &capturingConn{remoteAddr: "192.0.2.10:1000"}}
	if _, err := srv.sessions.CreateSession("REUSEABC", share, time.Minute, "cid-reuse", "192.0.2.10", 10, 100); err != nil {
		t.Fatal(err)
	}
	help := &ClientConn{ID: "help-r-1", Host: "h@help-host linux amd64", Version: "v1.3.1", Conn: &capturingConn{remoteAddr: "198.51.100.20:1000"}}
	joined, err := srv.sessions.JoinSession("REUSEABC", help)
	if err != nil {
		t.Fatal(err)
	}
	if !srv.sessions.ActivateDataPlane(joined.SessionID, share.ID, help.ID) {
		t.Fatal("激活失败")
	}
	newShare := &ClientConn{ID: "share-r-2", ClientID: "cid-reuse", Host: "u@new-share linux amd64", Version: "v1.4.0", Conn: &capturingConn{remoteAddr: "192.0.2.10:1001"}}
	if _, ok := srv.sessions.ReuseSessionByClientID("cid-reuse", newShare); !ok {
		t.Fatal("复用失败")
	}

	sessions, _, _, _ := sink.snapshot()
	kinds := sessionEventKinds(sessions)
	if len(kinds) < 4 || kinds[0] != relayext.SessionKindCreated || kinds[len(kinds)-1] != relayext.SessionKindReused {
		t.Fatalf("应产生 created 起始、reused 收尾的事件序列，实际 %v", kinds)
	}
	ev := sessions[len(sessions)-1]
	if ev.Session.ShareConnID != newShare.ID || ev.Session.ShareHost != "u@new-share linux amd64" || ev.Session.ShareVersion != "v1.4.0" {
		t.Errorf("reused 事件应携带新一代 share 的身份：%+v", ev.Session)
	}
	if ev.Span == nil || ev.Span.DeactiveReason != "share_replaced" {
		t.Errorf("reused 事件应携带上一代配对时段的结束（share_replaced），实际 %+v", ev.Span)
	}
}

// TestSessionEventCodeFingerprint 事件里协助码只有指纹：与审计日志同款算法、恒为
// 24 个十六进制字符，序列化后不含明文。
func TestSessionEventCodeFingerprint(t *testing.T) {
	srv, err := NewServer(&Config{CodeTTL: time.Minute, CodeLength: 10})
	if err != nil {
		t.Fatal(err)
	}
	sink := &recordingSink{}
	srv.eventSink = sink

	share := &ClientConn{ID: "share-fp-1", Conn: &capturingConn{remoteAddr: "192.0.2.10:1000"}}
	const code = "PLAINCODE" // 全大写字母：不可能恰好出现在十六进制指纹里
	if _, err := srv.sessions.CreateSession(code, share, time.Minute, "", "192.0.2.10", 10, 100); err != nil {
		t.Fatal(err)
	}

	sessions, _, _, _ := sink.snapshot()
	if len(sessions) == 0 {
		t.Fatal("应收到 created 事件")
	}
	fp := sessions[0].Session.CodeFP
	if fp != logger.CodeFingerprint(code) {
		t.Errorf("code_fp 应与审计日志指纹一致，事件 %q != 审计 %q", fp, logger.CodeFingerprint(code))
	}
	if len(fp) != 24 {
		t.Fatalf("code_fp 应为 24 个十六进制字符，实际 %q", fp)
	}
	for _, r := range fp {
		if !strings.ContainsRune("0123456789abcdef", r) {
			t.Fatalf("code_fp 含非十六进制字符 %q", r)
		}
	}
	blob, err := json.Marshal(sessions[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(blob), code) {
		t.Fatalf("事件序列化含协助码明文: %s", blob)
	}
}

// TestSessionEventRevisionMonotonic 同一会话的事件 revision 单调递增；UpdateP2PStatus
// 只递增 revision 不投递事件。
func TestSessionEventRevisionMonotonic(t *testing.T) {
	srv, err := NewServer(&Config{CodeTTL: time.Minute, CodeLength: 10})
	if err != nil {
		t.Fatal(err)
	}
	sink := &recordingSink{}
	srv.eventSink = sink

	share := &ClientConn{ID: "share-rev-1", ClientID: "cid-rev", Conn: &capturingConn{remoteAddr: "192.0.2.10:1000"}}
	session, err := srv.sessions.CreateSession("REVCODE1", share, time.Minute, "cid-rev", "192.0.2.10", 10, 100)
	if err != nil {
		t.Fatal(err)
	}
	help := &ClientConn{ID: "help-rev-1", Conn: &capturingConn{remoteAddr: "198.51.100.20:1000"}}
	if _, err := srv.sessions.JoinSession("REVCODE1", help); err != nil {
		t.Fatal(err)
	}
	if !srv.sessions.ActivateDataPlane(session.ID, share.ID, help.ID) {
		t.Fatal("激活失败")
	}

	// UpdateP2PStatus：租约更新递增 revision、不发事件。
	srv.sessions.UpdateP2PStatus(share.ID, true, time.Now())
	sessions, _, _, _ := sink.snapshot()
	last := sessions[len(sessions)-1].Session.Revision

	srv.sessions.mu.RLock()
	rev := session.eventRevision
	srv.sessions.mu.RUnlock()
	if rev <= last {
		t.Fatalf("UpdateP2PStatus 应递增 revision：租约更新后 %d，最近事件 %d", rev, last)
	}

	// 下一次状态变化的事件 revision 必须比之前更大（变化被并入）。
	if u := srv.sessions.UpdatePeerAddr(help.ID, "198.51.100.20:5000", "10.0.0.2:5000", "symmetric", "stun.example.test:3478", 30, false); u == nil {
		t.Fatal("地址通告应返回对端信息")
	}
	sessions, _, _, _ = sink.snapshot()
	if sessions[len(sessions)-1].Session.Revision <= last {
		t.Fatalf("revision 应递增：前值 %d，新值 %d", last, sessions[len(sessions)-1].Session.Revision)
	}
}

// TestSessionEventShareIPRawConsistent 开启 IPv6 聚合后，限流配额键（CreatorIP）是 /64，
// 但会话事件的 ShareIP（创建与复用）必须与 HelpIP / SessionView / ConnEventData 保持同一
// 真实来源 IP 口径，且在未预填 remoteIP 时自动回退 Conn.RemoteAddr()。
func TestSessionEventShareIPRawConsistent(t *testing.T) {
	srv, err := NewServer(&Config{CodeTTL: time.Minute, CodeLength: 10, AggregateIPv6Limits: true})
	if err != nil {
		t.Fatal(err)
	}
	sink := &recordingSink{}
	srv.eventSink = sink

	const addr1 = "2001:db8:1:2:aaaa::1"
	const addr2 = "2001:db8:1:2:ffff::9"
	share := &ClientConn{ID: "share-k-1", ClientID: "cid-key", Host: "u@share-host linux amd64", Version: "v1.3.1", remoteIP: addr1, Conn: &capturingConn{remoteAddr: "[2001:db8:1:2:aaaa::1]:1000"}}
	created, err := srv.sessions.CreateSession("KEYCOD01", share, time.Minute, "cid-key", srv.limitKey(addr1), 10, 100)
	if err != nil {
		t.Fatal(err)
	}
	if wantKey := srv.limitKey(addr1); created.CreatorIP != wantKey {
		t.Fatalf("CreatorIP 应为 /64 限流键 %q，实际 %q", wantKey, created.CreatorIP)
	}
	if created.eventShareIP != addr1 {
		t.Fatalf("创建事件 ShareIP 应为真实来源 IP %q，实际 %q", addr1, created.eventShareIP)
	}

	// 复用：即使 newShare 未预填 remoteIP，也应从 Conn.RemoteAddr 提取真实来源 IP。
	newShare := &ClientConn{ID: "share-k-2", ClientID: "cid-key", Host: "u@new-share linux amd64", Version: "v1.4.0", Conn: &capturingConn{remoteAddr: "[2001:db8:1:2:ffff::9]:1001"}}
	if _, ok := srv.sessions.ReuseSessionByClientID("cid-key", newShare); !ok {
		t.Fatal("复用失败")
	}
	sessions, _, _, _ := sink.snapshot()
	last := sessions[len(sessions)-1]
	if last.Kind != relayext.SessionKindReused {
		t.Fatalf("最后一条事件应为 reused，实际 %q", last.Kind)
	}
	if last.Session.ShareIP != addr2 {
		t.Errorf("reused 事件 ShareIP 应为真实来源 IP %q，实际 %q", addr2, last.Session.ShareIP)
	}
}

// TestSessionEventNotDeliveredWithoutSink 未开启扩展接口（sink 为 nil）时状态变化
// 照常发生，只是不投递（投递点只多一次 nil 判断）。
func TestSessionEventNotDeliveredWithoutSink(t *testing.T) {
	srv, err := NewServer(&Config{CodeTTL: time.Minute, CodeLength: 10})
	if err != nil {
		t.Fatal(err)
	}
	share := &ClientConn{ID: "share-ns-1", Conn: &capturingConn{remoteAddr: "192.0.2.10:1000"}}
	if _, err := srv.sessions.CreateSession("NOSINKC1", share, time.Minute, "", "192.0.2.10", 10, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.sessions.GetSessionByCode("NOSINKC1"); err != nil {
		t.Fatal("会话应存在")
	}
}
