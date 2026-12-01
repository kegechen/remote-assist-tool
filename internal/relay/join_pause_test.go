package relay

import (
	"errors"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/pkg/relayext"
)

// 暂停新的 join：暂停判断在协助码查找与限流之前，对所有 join（有效码、无效码、已有
// 协助端）回同一个固定标记，不给外部猜测者增加枚举信号。拒绝不累计 joinFailures、
// 不计封禁分、不断连；到期惰性恢复，不起额外 goroutine。

// newPauseTestServer 起一个可以在测试里直接改时钟的 Server。
func newPauseTestServer(t *testing.T) *Server {
	t.Helper()
	srv, err := NewServer(&Config{CodeTTL: 30 * time.Minute, CodeLength: 10})
	if err != nil {
		t.Fatal(err)
	}
	return srv
}

// TestJoinPausedRejectsWithFixedMarker 暂停期间有效码 / 无效码 / 已有协助端的 join 都回
// 同一标记（proto.ErrJoinUnavailable），不是「join failed」；恢复后有效码正常加入。
func TestJoinPausedRejectsWithFixedMarker(t *testing.T) {
	srv := newPauseTestServer(t)
	share := &ClientConn{ID: "share", Conn: &capturingConn{remoteAddr: "10.0.0.2:5000"}}
	if _, err := srv.sessions.CreateSession("PAUSE00001", share, 30*time.Minute, "", "10.0.0.2", 100, 1000); err != nil {
		t.Fatal(err)
	}
	pausedHelp := &ClientConn{ID: "help-busy", Conn: &capturingConn{remoteAddr: "10.0.0.3:5000"}}
	if _, err := srv.sessions.JoinSession("PAUSE00001", pausedHelp); err != nil {
		t.Fatal(err)
	}

	if srv.JoinsPaused() {
		t.Fatal("新建的 Server 不应处于暂停状态")
	}
	srv.PauseJoins("维护窗口", 2*time.Minute, 0)
	if !srv.JoinsPaused() {
		t.Fatal("PauseJoins 之后应处于暂停状态")
	}

	cases := []struct {
		name string
		code string
	}{
		{"有效码", "PAUSE00001"}, // 已有协助端
		{"不存在的码", "NOSUCHCODE"},
		{"小写码", "pause00001"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conn := &capturingConn{remoteAddr: "10.0.0.9:6000"}
			help := &ClientConn{ID: "help-" + tc.name, Conn: conn}
			srv.handleJoin(help, proto.JoinRequest{Code: tc.code})
			resp := parseLastJoinResponse(t, &conn.buf)
			if resp.Success {
				t.Fatalf("暂停期间不应加入成功：%+v", resp)
			}
			if resp.Error != proto.ErrJoinUnavailable {
				t.Fatalf("暂停期间的拒绝标记 = %q，应为 proto.ErrJoinUnavailable（%q）", resp.Error, proto.ErrJoinUnavailable)
			}
			if help.realJoinFailures != 0 || help.Type == connStateHelp {
				t.Fatalf("暂停拒绝不应计真实失败或进入 help：realJoinFailures=%d type=%q", help.realJoinFailures, help.Type)
			}
		})
	}

	srv.ResumeJoins(0)
	if srv.JoinsPaused() {
		t.Fatal("ResumeJoins 之后不应再暂停")
	}
	// 恢复后 join 正常。用新会话验证：原会话已有协助端，加入被拒是既有的业务逻辑，
	// 与暂停无关。
	share2 := &ClientConn{ID: "share2", Conn: &capturingConn{remoteAddr: "10.0.0.2:5001"}}
	if _, err := srv.sessions.CreateSession("PAUSE00004", share2, 30*time.Minute, "", "10.0.0.2", 100, 1000); err != nil {
		t.Fatal(err)
	}
	conn := &capturingConn{remoteAddr: "10.0.0.10:6000"}
	srv.handleJoin(&ClientConn{ID: "help-after", Conn: conn}, proto.JoinRequest{Code: "PAUSE00004"})
	if resp := parseLastJoinResponse(t, &conn.buf); !resp.Success {
		t.Fatalf("恢复后有效码应能加入：%+v", resp)
	}
}

// TestJoinPausedDoesNotCountOrClose 暂停期间的拒绝不是对端的错：同一连接反复重试也不
// 累计 joinFailures、不被断开，也不计封禁分；恢复后照常加入。
func TestJoinPausedDoesNotCountOrClose(t *testing.T) {
	bl := newTestBlocklist(t)
	srv, err := NewServer(&Config{CodeTTL: 30 * time.Minute, CodeLength: 10, Blocklist: bl})
	if err != nil {
		t.Fatal(err)
	}
	share := &ClientConn{ID: "share", Conn: &capturingConn{remoteAddr: "10.0.0.2:5000"}}
	if _, err := srv.sessions.CreateSession("PAUSE00002", share, 30*time.Minute, "", "10.0.0.2", 100, 1000); err != nil {
		t.Fatal(err)
	}
	srv.PauseJoins("维护窗口", 2*time.Minute, 0)

	conn := &capturingConn{remoteAddr: "10.0.0.9:6000"}
	help := &ClientConn{ID: "help", Conn: conn}
	for i := 0; i < srv.limits.MaxJoinFailures+2; i++ {
		if closeConn := srv.handleJoin(help, proto.JoinRequest{Code: "PAUSE00002"}); closeConn {
			t.Fatalf("第 %d 次暂停拒绝就要求断开连接", i+1)
		}
	}
	if help.joinFailures != 0 {
		t.Fatalf("暂停拒绝不应累计失败次数：joinFailures=%d", help.joinFailures)
	}
	if help.realJoinFailures != 0 {
		t.Fatalf("暂停拒绝不应累计真实失败：realJoinFailures=%d", help.realJoinFailures)
	}
	if bl.IsBanned("10.0.0.9") {
		t.Fatal("暂停拒绝不应计入封禁分")
	}

	srv.ResumeJoins(0)
	conn.buf.Reset()
	srv.handleJoin(help, proto.JoinRequest{Code: "PAUSE00002"})
	if resp := parseLastJoinResponse(t, &conn.buf); !resp.Success {
		t.Fatalf("恢复后 join 应成功：%+v", resp)
	}
}

// TestJoinPausedConnEventDetail 暂停期间的拒绝在连接结果事件里记 joins_paused。
func TestJoinPausedConnEventDetail(t *testing.T) {
	srv := newPauseTestServer(t)
	srv.eventSink = &recordingSink{}
	srv.PauseJoins("维护窗口", time.Minute, 0)
	conn := &capturingConn{remoteAddr: "10.0.0.9:6000"}
	help := &ClientConn{ID: "help", Conn: conn}
	srv.handleJoin(help, proto.JoinRequest{Code: "WHATEVER01"})
	if help.eventOutcome != relayext.ConnOutcomeFailed || help.eventDetail != "joins_paused" {
		t.Fatalf("连接结果 = %q/%q，应为 failed/joins_paused", help.eventOutcome, help.eventDetail)
	}
}

// TestJoinsPauseExpiresLazily 到期后惰性恢复：不调用 ResumeJoins，只是时间过了就视为
// 未暂停；查询与 join 两条路径都要生效。
func TestJoinsPauseExpiresLazily(t *testing.T) {
	srv := newPauseTestServer(t)
	now := time.Unix(1_700_000_000, 0)
	srv.joinPause.now = func() time.Time { return now }

	srv.PauseJoins("维护窗口", 90*time.Second, 0)
	if !srv.JoinsPaused() {
		t.Fatal("刚暂停时应处于暂停状态")
	}
	if st := srv.JoinsState(); !st.Paused || st.Message != "维护窗口" || st.RemainingSec != 90 {
		t.Fatalf("JoinsState = %+v，应为暂停 90 秒", st)
	}

	now = now.Add(89 * time.Second)
	if st := srv.JoinsState(); !st.Paused || st.RemainingSec != 1 {
		t.Fatalf("剩余 1 秒时 = %+v", st)
	}
	now = now.Add(2 * time.Second)
	if srv.JoinsPaused() {
		t.Fatal("超过到期时间后应视为未暂停")
	}
	if st := srv.JoinsState(); st.Paused || st.RemainingSec != 0 {
		t.Fatalf("过期后 JoinsState = %+v", st)
	}
	// 过期后 join 立即恢复，不需要显式 ResumeJoins。
	conn := &capturingConn{remoteAddr: "10.0.0.9:6000"}
	share := &ClientConn{ID: "share", Conn: &capturingConn{remoteAddr: "10.0.0.2:5000"}}
	if _, err := srv.sessions.CreateSession("PAUSE00003", share, 30*time.Minute, "", "10.0.0.2", 100, 1000); err != nil {
		t.Fatal(err)
	}
	srv.handleJoin(&ClientConn{ID: "help", Conn: conn}, proto.JoinRequest{Code: "PAUSE00003"})
	if resp := parseLastJoinResponse(t, &conn.buf); !resp.Success {
		t.Fatalf("到期后 join 应成功：%+v", resp)
	}
}

// TestJoinsPauseRenewKeepsExpiry 重复暂停（续期）按最后一条为准，到期时间从这次算。
func TestJoinsPauseRenewKeepsExpiry(t *testing.T) {
	srv := newPauseTestServer(t)
	now := time.Unix(1_700_000_000, 0)
	srv.joinPause.now = func() time.Time { return now }

	srv.PauseJoins("第一段", 60*time.Second, 0)
	now = now.Add(50 * time.Second)
	srv.PauseJoins("续期", 120*time.Second, 0)
	if st := srv.JoinsState(); st.Message != "续期" || st.RemainingSec != 120 {
		t.Fatalf("续期后 = %+v", st)
	}
	now = now.Add(100 * time.Second)
	if !srv.JoinsPaused() {
		t.Fatal("续期后的到期时间应按最后一次计算")
	}
}

// TestJoinsPauseEmptyMessageFallsBackToGeneric 空备注统一成固定文案（只写日志）。
func TestJoinsPauseEmptyMessageFallsBackToGeneric(t *testing.T) {
	srv := newPauseTestServer(t)
	srv.PauseJoins("", time.Minute, 0)
	if st := srv.JoinsState(); st.Message != "join failed" {
		t.Fatalf("空备注应回落到固定文案，得到 %q", st.Message)
	}
}

// TestJoinsGenRules 代次规则：小于已见最大值返回 stale_gen 且状态不变；等于或大于就
// 执行并更新最大值；不带不检查也不更新；上限 2^53−1。
func TestJoinsGenRules(t *testing.T) {
	srv := newPauseTestServer(t)
	srv.joinPause.now = func() time.Time { return time.Unix(1_700_000_000, 0) }

	// 不带 gen：暂停成功，不更新最大值。
	if err := srv.PauseJoins("无代次", time.Minute, 0); err != nil {
		t.Fatal(err)
	}
	if st := srv.JoinsState(); st.MaxGen != 0 {
		t.Fatalf("不带 gen 不应更新最大值：%+v", st)
	}
	srv.ResumeJoins(0)
	if st := srv.JoinsState(); st.MaxGen != 0 {
		t.Fatalf("不带 gen 的恢复也不应更新最大值：%+v", st)
	}

	// 带 gen 暂停：执行并更新最大值。
	if err := srv.PauseJoins("带代次", time.Minute, 100); err != nil {
		t.Fatal(err)
	}
	if st := srv.JoinsState(); !st.Paused || st.MaxGen != 100 {
		t.Fatalf("带 gen 的暂停 = %+v", st)
	}

	// 更小的 gen：返回 stale_gen，带 max_gen，状态不变。
	err := srv.ResumeJoins(99)
	var sg *relayext.StaleGenError
	if !errors.Is(err, relayext.ErrStaleGen) || !errors.As(err, &sg) || sg.MaxGen != 100 {
		t.Fatalf("gen 过小应返回 *StaleGenError{MaxGen:100}，得到 %v", err)
	}
	if st := srv.JoinsState(); !st.Paused || st.RemainingSec == 0 || st.MaxGen != 100 {
		t.Fatalf("stale_gen 不应改变状态：%+v", st)
	}

	// 等于最大值：执行并（保持）最大值。
	if err := srv.ResumeJoins(100); err != nil {
		t.Fatalf("等于最大值应执行：%v", err)
	}
	if st := srv.JoinsState(); st.Paused || st.MaxGen != 100 {
		t.Fatalf("等于最大值的恢复 = %+v", st)
	}

	// 更大的 gen：执行并更新最大值。
	if err := srv.PauseJoins("更大", time.Minute, 200); err != nil {
		t.Fatal(err)
	}
	if st := srv.JoinsState(); !st.Paused || st.MaxGen != 200 {
		t.Fatalf("更大 gen 的暂停 = %+v", st)
	}
	// 此时滞留在途的旧恢复（gen=100）被拒，暂停保持。
	if err := srv.ResumeJoins(100); !errors.Is(err, relayext.ErrStaleGen) {
		t.Fatalf("旧恢复应被拒：%v", err)
	}
	if !srv.JoinsPaused() {
		t.Fatal("被拒的旧恢复不应撤掉暂停")
	}

	// 上限：MaxJoinsGen 可以，超过的一律拒绝（400 由 HTTP 层校验，这里只保证 API 不接受）。
	if err := srv.PauseJoins("上限", time.Minute, relayext.MaxJoinsGen); err != nil {
		t.Fatalf("上限值应接受：%v", err)
	}
	if err := srv.ResumeJoins(relayext.MaxJoinsGen + 1); !errors.Is(err, ErrJoinsGenOutOfRange) {
		t.Fatalf("超过上限的代次不应被接受（要么 stale，要么报参数错误），得到 %v", err)
	}
	if st := srv.JoinsState(); st.MaxGen != relayext.MaxJoinsGen {
		t.Fatalf("最大值不应超过上限：%+v", st)
	}
}

// TestJoinsPauseStaleGenKeepsExistingPause 暂停请求带过小的 gen：状态（含剩余时间与
// 备注）原样保持，不被覆盖。
func TestJoinsPauseStaleGenKeepsExistingPause(t *testing.T) {
	srv := newPauseTestServer(t)
	now := time.Unix(1_700_000_000, 0)
	srv.joinPause.now = func() time.Time { return now }

	if err := srv.PauseJoins("第一次", 10*time.Minute, 500); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if err := srv.PauseJoins("迟到的旧暂停", time.Minute, 400); !errors.Is(err, relayext.ErrStaleGen) {
		t.Fatalf("旧暂停应被拒：%v", err)
	}
	st := srv.JoinsState()
	if st.Message != "第一次" || st.RemainingSec != 9*60 || st.MaxGen != 500 {
		t.Fatalf("stale 请求不应改变状态：%+v", st)
	}
}

// TestJoinsPauseExpiryKeepsMaxGen 到期惰性恢复不重置代次最大值：调用方重启前的请求
// 到不了新进程，但同一进程里过期不能把 max_gen 清零，否则迟到的旧请求能翻回去。
func TestJoinsPauseExpiryKeepsMaxGen(t *testing.T) {
	srv := newPauseTestServer(t)
	now := time.Unix(1_700_000_000, 0)
	srv.joinPause.now = func() time.Time { return now }

	srv.PauseJoins("暂停", 10*time.Second, 300)
	now = now.Add(11 * time.Second)
	if srv.JoinsPaused() {
		t.Fatal("应已过期")
	}
	if st := srv.JoinsState(); st.MaxGen != 300 {
		t.Fatalf("过期不应重置最大值：%+v", st)
	}
	if err := srv.ResumeJoins(299); !errors.Is(err, relayext.ErrStaleGen) {
		t.Fatalf("过期后旧代次仍应被拒：%v", err)
	}
}

// TestJoinsPauseNotPersistedAcrossRestart 最大值只在内存里：新 Server 从 0 开始。
func TestJoinsPauseNotPersistedAcrossRestart(t *testing.T) {
	srv := newPauseTestServer(t)
	srv.PauseJoins("暂停", time.Minute, 999)
	fresh := newPauseTestServer(t)
	if st := fresh.JoinsState(); st.Paused || st.MaxGen != 0 {
		t.Fatalf("新进程应为未暂停、max_gen=0：%+v", st)
	}
	// 新进程上带旧/更小 gen 都能执行。
	if err := fresh.ResumeJoins(1); err != nil {
		t.Fatalf("新进程上小 gen 应直接执行：%v", err)
	}
}

// TestJoinPausedRateLimitedClosesConn 暂停期间仍受 join 限流约束：突发上限内不断连，
// 超出限流后应要求断开连接（防单连接高频刷请求），同时保持返回 proto.ErrJoinUnavailable
// 且不计封禁分。
func TestJoinPausedRateLimitedClosesConn(t *testing.T) {
	bl := newTestBlocklist(t)
	srv, err := NewServer(&Config{CodeTTL: 30 * time.Minute, CodeLength: 10, Blocklist: bl})
	if err != nil {
		t.Fatal(err)
	}
	srv.PauseJoins("维护窗口", 2*time.Minute, 0)

	conn := &capturingConn{remoteAddr: "192.0.2.50:6000"}
	help := &ClientConn{ID: "help-flood", Conn: conn}
	closedAt := -1
	burst := int(srv.limits.JoinBurstPerIP)
	for i := 0; i < burst+5; i++ {
		conn.buf.Reset()
		closeConn := srv.handleJoin(help, proto.JoinRequest{Code: "WHATEVER01"})
		resp := parseLastJoinResponse(t, &conn.buf)
		if resp.Success || resp.Error != proto.ErrJoinUnavailable {
			t.Fatalf("第 %d 次响应 = %+v，应为失败且 Error=%q", i+1, resp, proto.ErrJoinUnavailable)
		}
		if closeConn {
			closedAt = i + 1
			break
		}
	}
	if closedAt < 0 {
		t.Fatalf("连续发送 %d 次 join 均未触发限流断连", burst+5)
	}
	if closedAt <= burst {
		t.Fatalf("突发上限 %d 以内（第 %d 次）不应断连", burst, closedAt)
	}
	if help.realJoinFailures != 0 || bl.IsBanned("192.0.2.50") {
		t.Fatalf("暂停期触发限流不应计真实失败或封禁：realJoinFailures=%d banned=%v", help.realJoinFailures, bl.IsBanned("192.0.2.50"))
	}
}
