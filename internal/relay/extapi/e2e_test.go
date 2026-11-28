package extapi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/relay"
	"github.com/remote-assist/tool/pkg/relayext"
)

// 进程内端到端：真实 relay（loopback 随机端口）+ Host + relayext.Client。外部工具经 SDK
// 读 info / 会话 / 事件、暂停与恢复 join，协助端经 relay 的线路协议看到效果；最后关停时
// 消费方读到 relay_stopping 并确认，扩展接口随 relay 一起关闭。

// lineConn 是测试用的线路协议客户端（一行一条 JSON 消息，明文 TCP）。
type lineConn struct {
	c  net.Conn
	sc *bufio.Scanner
}

func dialLineConn(t *testing.T, addr string) *lineConn {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial relay: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	sc := bufio.NewScanner(c)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	return &lineConn{c: c, sc: sc}
}

func (l *lineConn) send(t *testing.T, typ proto.MessageType, payload any) {
	t.Helper()
	msg, err := proto.NewMessage(typ, payload)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.c.Write(append(data, '\n')); err != nil {
		t.Fatalf("write: %v", err)
	}
}

// recvType 读消息直到拿到 typ 类型的一条，解码进 out。
func (l *lineConn) recvType(t *testing.T, typ proto.MessageType, out any) {
	t.Helper()
	_ = l.c.SetReadDeadline(time.Now().Add(5 * time.Second))
	for i := 0; i < 10; i++ {
		if !l.sc.Scan() {
			t.Fatalf("等 %s 时连接结束：%v", typ, l.sc.Err())
		}
		var m proto.Message
		if err := json.Unmarshal(l.sc.Bytes(), &m); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if m.Type == typ {
			if err := proto.DecodePayload(&m, out); err != nil {
				t.Fatalf("decode %s: %v", typ, err)
			}
			return
		}
	}
	t.Fatalf("10 条消息内没有 %s", typ)
}

// pollEvent 从 cursor 之后长轮询，直到出现满足 match 的事件；cursor 推进到该事件。
func pollEvent(t *testing.T, ctx context.Context, c *relayext.Client, logID string, cursor *uint64, match func(relayext.Event) bool) relayext.Event {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		page, err := c.Events(ctx, logID, *cursor, 0, 5*time.Second)
		if err != nil {
			t.Fatalf("events after %d: %v", *cursor, err)
		}
		for _, ev := range page.Events {
			*cursor = ev.Seq
			if match(ev) {
				return ev
			}
		}
	}
	t.Fatalf("15 秒内没有等到期望的事件（cursor=%d）", *cursor)
	return relayext.Event{}
}

func ofType(typ string) func(relayext.Event) bool {
	return func(ev relayext.Event) bool { return ev.Type == typ }
}

// TestEndToEndRelayHostClient 一轮完整流程：relay 启动 → SDK 读 info 与 relay_started →
// share 注册后读到会话快照与会话事件 → 暂停 join（协助端收到「服务暂时不可用」标记，旧代次
// 的恢复被拒）→ 恢复后协助端正常加入 → 确认事件 → 关停时读到 relay_stopping 并确认，
// 之后扩展接口不再监听。
func TestEndToEndRelayHostClient(t *testing.T) {
	srv := newTestServer(t, &relay.Config{ListenAddr: "127.0.0.1:0", CodeTTL: time.Hour, CodeLength: 10})
	cfg := testHostConfig(t)
	cfg.Events.AckWait = 10 * time.Second // 关停时等消费方确认 relay_stopping
	h, err := NewHost(srv, cfg)
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	srv.SetExtHost(h)

	relayCtx, stopRelay := context.WithCancel(context.Background())
	defer stopRelay()
	ready := make(chan struct{})
	stopped := make(chan error, 1)
	go func() { stopped <- srv.StartWithContextReady(relayCtx, func() { close(ready) }) }()
	select {
	case <-ready:
	case err := <-stopped:
		t.Fatalf("relay 启动失败：%v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("relay 启动超时")
	}
	var apiAddr net.Addr
	waitFor(t, func() bool { apiAddr = h.Addr(); return apiAddr != nil }, "扩展接口应已监听")
	relayAddr := srv.Addr().String()

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	c, err := relayext.New("http://"+apiAddr.String(), cfg.KeyFile)
	if err != nil {
		t.Fatalf("relayext.New: %v", err)
	}

	// info 与第一页事件。
	info, err := c.Info(ctx)
	if err != nil {
		t.Fatalf("info: %v", err)
	}
	if info.BootID != h.BootID() || c.Boot() != h.BootID() || info.API != relayext.APIVersion {
		t.Fatalf("info = %+v，Host 的 boot = %s", info, h.BootID())
	}
	for _, capName := range []string{relayext.CapStatus, relayext.CapSessions, relayext.CapJoinsPause, relayext.CapEvents} {
		if !slices.Contains(info.Capabilities, capName) {
			t.Fatalf("能力 %v 缺少 %s", info.Capabilities, capName)
		}
	}
	page, err := c.Events(ctx, "", 0, 0, 0)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	if page.LogID != info.Events.LogID || len(page.Events) == 0 || page.Events[0].Type != relayext.EventRelayStarted || page.Events[0].Boot != info.BootID {
		t.Fatalf("第一页 = %+v，应以本进程的 relay_started 开头", page)
	}
	logID, cursor := page.LogID, page.Head

	// share 注册：会话快照与会话事件。
	share := dialLineConn(t, relayAddr)
	share.send(t, proto.MsgRegisterRequest, proto.RegisterRequest{ClientID: "cid-e2e-share", Version: "v1.3.1", Host: "u@pc-linux x86_64"})
	var reg proto.RegisterResponse
	share.recvType(t, proto.MsgRegisterResponse, &reg)
	if reg.Code == "" {
		t.Fatal("注册没有拿到协助码")
	}
	sessions, raw, err := c.Sessions(ctx, false)
	if err != nil {
		t.Fatalf("sessions: %v", err)
	}
	if len(sessions.Sessions) != 1 || !json.Valid(raw) {
		t.Fatalf("会话快照 = %+v", sessions)
	}
	pollEvent(t, ctx, c, logID, &cursor, ofType(relayext.EventSession))

	// 暂停 join：协助端收到固定标记；旧代次的恢复被拒，状态不变。
	st, err := c.JoinsPause(ctx, relayext.JoinsPauseRequest{Message: "maintenance", TTLSec: 60, Gen: 2})
	if err != nil || !st.Paused || st.MaxGen != 2 {
		t.Fatalf("pause = %+v, %v", st, err)
	}
	if status, err := c.Status(ctx); err != nil || !status.JoinsPaused {
		t.Fatalf("status = %+v, %v，应显示暂停中", status, err)
	}
	help := dialLineConn(t, relayAddr)
	help.send(t, proto.MsgJoinRequest, proto.JoinRequest{Code: reg.Code, Version: "v1.3.1"})
	var join proto.JoinResponse
	help.recvType(t, proto.MsgJoinResponse, &join)
	if join.Success || join.Error != proto.ErrJoinUnavailable {
		t.Fatalf("暂停期间的 join = %+v，应以 %q 拒绝", join, proto.ErrJoinUnavailable)
	}
	_, err = c.JoinsResume(ctx, 1)
	var stale *relayext.StaleGenError
	if !errors.As(err, &stale) || stale.MaxGen != 2 {
		t.Fatalf("旧代次的恢复：err = %v，应为 *StaleGenError{MaxGen:2}", err)
	}
	if j, err := c.Joins(ctx); err != nil || !j.Paused {
		t.Fatalf("旧代次的恢复不应生效：%+v, %v", j, err)
	}

	// 恢复：协助端正常加入。
	if st, err = c.JoinsResume(ctx, 3); err != nil || st.Paused || st.MaxGen != 3 {
		t.Fatalf("resume = %+v, %v", st, err)
	}
	help2 := dialLineConn(t, relayAddr)
	help2.send(t, proto.MsgJoinRequest, proto.JoinRequest{Code: reg.Code, Version: "v1.3.1"})
	help2.recvType(t, proto.MsgJoinResponse, &join)
	if !join.Success {
		t.Fatalf("恢复后的 join = %+v，应成功", join)
	}

	// 钉住旧 boot 的调用：ErrBootChanged，不动记下的 boot。
	if _, err := c.Status(ctx, relayext.WithBoot(strings.Repeat("0", relayext.BootIDHexLen))); !errors.Is(err, relayext.ErrBootChanged) {
		t.Fatalf("钉住别的 boot：err = %v，应为 ErrBootChanged", err)
	}
	if c.Boot() != info.BootID {
		t.Fatalf("Boot() = %q", c.Boot())
	}

	// 确认；记错 log_id 时是 *LogResetError。
	if ai, err := c.Ack(ctx, logID, cursor); err != nil || ai.Acked != cursor {
		t.Fatalf("ack %d = %+v, %v", cursor, ai, err)
	}
	var reset *relayext.LogResetError
	if _, err := c.Events(ctx, strings.Repeat("f", 32), 1, 0, 0); !errors.As(err, &reset) || reset.LogID != logID {
		t.Fatalf("记错 log_id：err = %v，应为 *LogResetError{LogID:%s}", err, logID)
	}

	// 关停：消费方读到 relay_stopping 并确认，relay 随即结束，扩展接口不再监听。
	stopRelay()
	last := pollEvent(t, ctx, c, logID, &cursor, ofType(relayext.EventRelayStopping))
	if last.Boot != info.BootID {
		t.Fatalf("relay_stopping 的 boot = %s", last.Boot)
	}
	if _, err := c.Ack(ctx, logID, last.Seq); err != nil {
		t.Fatalf("ack relay_stopping: %v", err)
	}
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("relay 应正常结束：%v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("relay 未在关停后结束")
	}
	dialFails(t, apiAddr.String())
}
