package relay

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/proto"
)

// 低版本客户端策略：不禁止 P2P，只在「走中继转发」时限制单次会话时长，超时主动断开并
// 记入冷却；冷却期内拒绝新的中继会话。全程不计 join 失败次数、不计封禁分。

// bytesContainsErrorCode 在捕获缓冲里查找指定 ErrorMessage.Code 的 MsgError。
func bytesContainsErrorCode(t *testing.T, buf *bytes.Buffer, code string) bool {
	t.Helper()
	for _, line := range bytes.Split(bytes.TrimRight(buf.Bytes(), "\n"), []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var msg proto.Message
		if err := json.Unmarshal(line, &msg); err != nil || msg.Type != proto.MsgError {
			continue
		}
		var errMsg proto.ErrorMessage
		if err := proto.DecodePayload(&msg, &errMsg); err == nil && errMsg.Code == code {
			return true
		}
	}
	return false
}

// newOutdatedTestServer 起一个可以用注入时钟推进的 Server。
func newOutdatedTestServer(t *testing.T, limit, cooldown time.Duration) (*Server, *time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	cfg := &Config{
		CodeTTL:               30 * time.Minute,
		CodeLength:            10,
		MinClientVersion:      "v1.3.0",
		OutdatedRelayLimit:    limit,
		OutdatedCooldown:      cooldown,
		OutdatedCooldownSet:   true,
		outdatedCheckInterval: time.Millisecond,
		outdatedNow:           func() time.Time { return now },
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	close(srv.outdatedStart)
	return srv, &now
}

// TestIsOutdatedClientVersion 锁定版本比较的边界：空门槛不启用、dev 放行、空版本视为过低。
func TestIsOutdatedClientVersion(t *testing.T) {
	cases := []struct {
		clientVer, minVer string
		want              bool
	}{
		{"v1.2.0", "v1.3.0", true},
		{"v1.3.0", "v1.3.0", false},
		{"v1.4.1", "v1.3.0", false},
		{"v1.2.0", "", false},
		{"dev", "v1.3.0", false},
		{"v1.4.1-3-gabc1234", "v1.3.0", false},
		{"", "v1.3.0", true},
	}
	for _, c := range cases {
		if got := isOutdatedClientVersion(c.clientVer, c.minVer); got != c.want {
			t.Errorf("isOutdatedClientVersion(%q, %q) = %v, want %v", c.clientVer, c.minVer, got, c.want)
		}
	}
}

// TestOutdatedUpdateInfoNotice 低版本会在注册/加入响应里拿到醒目提醒，新版本拿不到。
func TestOutdatedUpdateInfoNotice(t *testing.T) {
	srv, _ := newOutdatedTestServer(t, 30*time.Minute, 5*time.Minute)

	old := srv.updateInfoFor("v1.2.0")
	if old.DeprecatedNotice == "" {
		t.Fatal("低版本应收到 DeprecatedNotice")
	}
	// 必须写明限制规则与升级目标，避免用户只看到「请升级」却不知道影响面。
	for _, want := range []string{"v1.3.0", "30 分钟", "5 分钟", "P2P 直连不受影响"} {
		if !contains(old.DeprecatedNotice, want) {
			t.Errorf("提醒缺少关键信息 %q: %s", want, old.DeprecatedNotice)
		}
	}

	if fresh := srv.updateInfoFor("v1.3.0"); fresh.DeprecatedNotice != "" {
		t.Fatalf("新版本不应收到提醒: %q", fresh.DeprecatedNotice)
	}
	if dev := srv.updateInfoFor("dev"); dev.DeprecatedNotice != "" {
		t.Fatalf("dev 构建不应收到提醒: %q", dev.DeprecatedNotice)
	}

	// help 端是新版、share 端是旧版时，协助端仍要看到对方过低的提醒。
	pair := srv.updateInfoForPair("v1.4.1", "v1.2.0")
	if pair.DeprecatedNotice == "" || !contains(pair.DeprecatedNotice, "被协助端") {
		t.Fatalf("对端低版本应给出提醒: %q", pair.DeprecatedNotice)
	}
	if both := srv.updateInfoForPair("v1.2.0", "v1.2.0"); !contains(both.DeprecatedNotice, "当前客户端版本") {
		t.Fatalf("两端都低时应优先提示本端: %q", both.DeprecatedNotice)
	}
}

func contains(s, sub string) bool {
	if sub == "" {
		return true
	}
	return indexOf(s, sub) >= 0
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// TestOutdatedCooldownTracker 冷却记忆按 key 独立、到期惰性清除、容量有界。
func TestOutdatedCooldownTracker(t *testing.T) {
	tr := newOutdatedCooldownTracker()
	now := time.Now()
	tr.record("a", 5*time.Minute, now)
	if rem := tr.remaining("a", now.Add(time.Minute)); rem < 3*time.Minute || rem > 5*time.Minute {
		t.Fatalf("冷却剩余时长异常: %v", rem)
	}
	if rem := tr.remaining("b", now); rem != 0 {
		t.Fatalf("无关 key 不应被冷却: %v", rem)
	}
	if rem := tr.remaining("a", now.Add(6*time.Minute)); rem != 0 {
		t.Fatalf("过期后应解除冷却: %v", rem)
	}
	// 容量上限：塞满后仍可继续写入，且不会无限增长。
	for i := 0; i < maxOutdatedCooldownKeys+10; i++ {
		tr.record(string(rune('A'+i%26))+itoa(i), time.Minute, now)
	}
	tr.mu.Lock()
	size := len(tr.until)
	tr.mu.Unlock()
	if size > maxOutdatedCooldownKeys {
		t.Fatalf("冷却表超出上限: %d", size)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [8]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// TestOutdatedCooldownRejectsJoinWithoutCounting 冷却期内 join 被拒、且不计失败次数。
func TestOutdatedCooldownRejectsJoinWithoutCounting(t *testing.T) {
	srv, now := newOutdatedTestServer(t, 30*time.Minute, 5*time.Minute)

	share := &ClientConn{ID: "share", Version: "v1.3.0", ClientID: "cid-share", Conn: &capturingConn{remoteAddr: "10.0.0.2:5000"}}
	if _, err := srv.sessions.CreateSession("OUTDATED01", share, 30*time.Minute, "", "10.0.0.2", 100, 1000); err != nil {
		t.Fatal(err)
	}
	// 让 help 端进入冷却（等价于它刚刚中继超时被断开）。
	help := &ClientConn{ID: "help", Version: "v1.2.0", ClientID: "cid-help", Conn: &capturingConn{remoteAddr: "10.0.0.3:5000"}}
	srv.recordOutdatedCooldown(help, *now)

	conn := &capturingConn{remoteAddr: "10.0.0.3:6000"}
	rejected := &ClientConn{ID: "help-again", Version: "v1.2.0", ClientID: "cid-help", Conn: conn}
	if closeConn := srv.handleJoin(rejected, proto.JoinRequest{Code: "OUTDATED01", ClientID: "cid-help"}); closeConn {
		t.Fatal("冷却期的拒绝不应要求断开连接")
	}
	if rejected.joinFailures != 0 || rejected.realJoinFailures != 0 {
		t.Fatalf("冷却拒绝不应计失败：joinFailures=%d real=%d", rejected.joinFailures, rejected.realJoinFailures)
	}
	if rejected.eventDetail != outdatedCooldownReason {
		t.Fatalf("拒绝原因 = %q，应为 %q", rejected.eventDetail, outdatedCooldownReason)
	}
	resp := parseLastJoinResponse(t, &conn.buf)
	if resp.Success || !contains(resp.Error, "v1.3.0") {
		t.Fatalf("拒绝响应应带升级提示：%+v", resp)
	}

	// 冷却结束后同一客户端可以重新加入。
	*now = now.Add(6 * time.Minute)
	conn2 := &capturingConn{remoteAddr: "10.0.0.3:6001"}
	after := &ClientConn{ID: "help-after", Version: "v1.2.0", ClientID: "cid-help", Conn: conn2}
	srv.handleJoin(after, proto.JoinRequest{Code: "OUTDATED01", ClientID: "cid-help"})
	if resp := parseLastJoinResponse(t, &conn2.buf); !resp.Success {
		t.Fatalf("冷却结束后应可加入：%+v", resp)
	}
}

// TestOutdatedCooldownZeroDisables 显式把冷却设为 0 时只断开、不限制重连。
func TestOutdatedCooldownZeroDisables(t *testing.T) {
	srv, now := newOutdatedTestServer(t, 30*time.Minute, 0)
	help := &ClientConn{ID: "help", Version: "v1.2.0", ClientID: "cid-help", Conn: &capturingConn{remoteAddr: "10.0.0.3:5000"}}
	srv.recordOutdatedCooldown(help, *now)
	if rem := srv.outdatedCooldown.remaining(outdatedCooldownKey(help), *now); rem != 0 {
		t.Fatalf("冷却为 0 时不应记录: %v", rem)
	}
}

// TestSessionRelayStateDistinguishesP2PDirect 中继计时只在非 P2P 直连时累计：
// SessionRelayState 必须在 P2P 直连时报 true，在 UDP 中继时报 false。
func TestSessionRelayStateDistinguishesP2PDirect(t *testing.T) {
	sm := NewSessionManager()
	share := &ClientConn{ID: "share", Conn: &capturingConn{remoteAddr: "10.0.0.2:5000"}}
	if _, err := sm.CreateSession("RELAYSTATE1", share, 30*time.Minute, "", "10.0.0.2", 100, 1000); err != nil {
		t.Fatal(err)
	}
	help := &ClientConn{ID: "help", Conn: &capturingConn{remoteAddr: "10.0.0.3:5000"}}
	join, err := sm.JoinSession("RELAYSTATE1", help)
	if err != nil {
		t.Fatal(err)
	}
	if !sm.ActivateDataPlane(join.SessionID, join.ShareID, help.ID) {
		t.Fatal("激活数据面失败")
	}
	if active, direct := sm.SessionRelayState(join.SessionID, join.ShareID, help.ID); !active || direct {
		t.Fatalf("刚激活应视为中继: active=%v direct=%v", active, direct)
	}

	// P2P 直连上报后应判定为直连（不计时）。
	sm.MarkP2PConnected(help.ID, time.Now().Unix(), proto.P2PPathDirect)
	if active, direct := sm.SessionRelayState(join.SessionID, join.ShareID, help.ID); !active || !direct {
		t.Fatalf("P2P 直连应判定为直连: active=%v direct=%v", active, direct)
	}

	// 换一对连接 ID 应视为不活跃。
	if active, _ := sm.SessionRelayState(join.SessionID, "other-share", help.ID); active {
		t.Fatal("连接 ID 不匹配时不应视为活跃")
	}
}

// TestOutdatedWatcherDisconnectsAfterLimit 走中继的低版本会话达到时长上限后被主动断开，
// 并向两端下发 ErrCodeOutdatedRelayLimit。用真实时钟 + 很小的时限，避免与注入时钟竞争。
func TestOutdatedWatcherDisconnectsAfterLimit(t *testing.T) {
	srv, err := NewServer(&Config{
		CodeTTL:               30 * time.Minute,
		CodeLength:            10,
		MinClientVersion:      "v1.3.0",
		OutdatedRelayLimit:    40 * time.Millisecond,
		OutdatedCooldown:      5 * time.Minute,
		OutdatedCooldownSet:   true,
		outdatedCheckInterval: 2 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	close(srv.outdatedStart)

	shareConn := &capturingConn{remoteAddr: "10.0.0.2:5000"}
	helpConn := &capturingConn{remoteAddr: "10.0.0.3:5000"}
	share := &ClientConn{ID: "share", Version: "v1.3.0", ClientID: "cid-share", Conn: shareConn}
	help := &ClientConn{ID: "help", Version: "v1.2.0", ClientID: "cid-help", Conn: helpConn}

	if _, err := srv.sessions.CreateSession("OUTDATED02", share, 30*time.Minute, "", "10.0.0.2", 100, 1000); err != nil {
		t.Fatal(err)
	}
	join, err := srv.sessions.JoinSession("OUTDATED02", help)
	if err != nil {
		t.Fatal(err)
	}
	if !srv.sessions.ActivateDataPlane(join.SessionID, join.ShareID, help.ID) {
		t.Fatal("激活数据面失败")
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.watchOutdatedRelayLimit(join.SessionID, share, help, false, true)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("低版本中继计时器未在超时后退出")
	}

	if !bytesContainsErrorCode(t, &shareConn.buf, proto.ErrCodeOutdatedRelayLimit) {
		t.Fatal("share 端应收到 ErrCodeOutdatedRelayLimit")
	}
	if !bytesContainsErrorCode(t, &helpConn.buf, proto.ErrCodeOutdatedRelayLimit) {
		t.Fatal("help 端应收到 ErrCodeOutdatedRelayLimit")
	}
	if rem := srv.outdatedCooldown.remaining(outdatedCooldownKey(help), time.Now()); rem <= 0 {
		t.Fatal("超时后低版本 help 应进入冷却")
	}
}

// TestOutdatedWatcherIgnoresP2PDirect P2P 直连期间不计时、不断开。
func TestOutdatedWatcherIgnoresP2PDirect(t *testing.T) {
	srv, err := NewServer(&Config{
		CodeTTL:               30 * time.Minute,
		CodeLength:            10,
		MinClientVersion:      "v1.3.0",
		OutdatedRelayLimit:    20 * time.Millisecond,
		OutdatedCooldown:      5 * time.Minute,
		OutdatedCooldownSet:   true,
		outdatedCheckInterval: 2 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	close(srv.outdatedStart)

	shareConn := &capturingConn{remoteAddr: "10.0.0.2:5000"}
	helpConn := &capturingConn{remoteAddr: "10.0.0.3:5000"}
	share := &ClientConn{ID: "share", Version: "v1.3.0", Conn: shareConn}
	help := &ClientConn{ID: "help", Version: "v1.2.0", Conn: helpConn}

	if _, err := srv.sessions.CreateSession("OUTDATED03", share, 30*time.Minute, "", "10.0.0.2", 100, 1000); err != nil {
		t.Fatal(err)
	}
	join, err := srv.sessions.JoinSession("OUTDATED03", help)
	if err != nil {
		t.Fatal(err)
	}
	if !srv.sessions.ActivateDataPlane(join.SessionID, join.ShareID, help.ID) {
		t.Fatal("激活数据面失败")
	}
	// 立刻声明 P2P 直连：watcher 必须暂停计时。
	srv.sessions.MarkP2PConnected(help.ID, time.Now().Unix(), proto.P2PPathDirect)

	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.watchOutdatedRelayLimit(join.SessionID, share, help, false, true)
	}()

	select {
	case <-done:
		t.Fatal("P2P 直连期间不应因中继时限断开")
	case <-time.After(300 * time.Millisecond):
	}

	// 结束会话后 watcher 应自行退出（不再写任何帧）。
	srv.sessions.CloseSession(join.SessionID)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("会话结束后 watcher 未退出")
	}
	if bytesContainsErrorCode(t, &helpConn.buf, proto.ErrCodeOutdatedRelayLimit) {
		t.Fatal("P2P 直连期间不应下发超时错误")
	}
}
