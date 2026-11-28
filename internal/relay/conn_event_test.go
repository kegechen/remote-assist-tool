package relay

import (
	"net"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/relay/blocklist"
	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/pkg/relayext"
)

// 连接结果事件：每条连接断开时产生一条事件，取该连接上出现过的最高级结果
// （scanned < failed < registered/joined < activated < rejected）。

// TestConnOutcomePriority 同一条连接上结果按优先级只升不降：低级的失败不覆盖已推进的
// 状态；registered/joined/activated 属正常推进，detail 清空。
func TestConnOutcomePriority(t *testing.T) {
	c := &ClientConn{}
	if c.eventOutcome != "" {
		t.Fatalf("初始 outcome 应为空串，实际 %q", c.eventOutcome)
	}
	c.setConnOutcome(relayext.ConnOutcomeScanned, "")
	if c.eventOutcome != relayext.ConnOutcomeScanned || c.eventDetail != "" {
		t.Fatalf("scanned: got %q/%q", c.eventOutcome, c.eventDetail)
	}
	c.setConnOutcome(relayext.ConnOutcomeFailed, "proto_decode")
	if c.eventOutcome != relayext.ConnOutcomeFailed || c.eventDetail != "proto_decode" {
		t.Fatalf("failed: got %q/%q", c.eventOutcome, c.eventDetail)
	}
	// 已推进到 registered：更早阶段的失败（带 detail）不得覆盖。
	c.setConnOutcome(relayext.ConnOutcomeRegistered, "")
	c.setConnOutcome(relayext.ConnOutcomeFailed, "proto_state")
	if c.eventOutcome != relayext.ConnOutcomeRegistered || c.eventDetail != "" {
		t.Fatalf("registered 之后的 failed 不应覆盖: got %q/%q", c.eventOutcome, c.eventDetail)
	}
	c.setConnOutcome(relayext.ConnOutcomeActivated, "")
	if c.eventOutcome != relayext.ConnOutcomeActivated || c.eventDetail != "" {
		t.Fatalf("activated: got %q/%q", c.eventOutcome, c.eventDetail)
	}
	// rejected 优先级最高：设备封禁/黑名单拒绝最终可见。
	c.setConnOutcome(relayext.ConnOutcomeRejected, "device_blocked")
	if c.eventOutcome != relayext.ConnOutcomeRejected || c.eventDetail != "device_blocked" {
		t.Fatalf("rejected: got %q/%q", c.eventOutcome, c.eventDetail)
	}
}

// TestConnEventRegisteredAndActivated 一轮 share 注册 → help 加入 → 断开：share 连接的
// 结果事件为 registered，help 连接为 activated。
func TestConnEventRegisteredAndActivated(t *testing.T) {
	host := newRecordingExtHost()
	_, addr, cancel, stopped := startRelayForShutdown(t, nil, func(x *Server) {
		x.SetExtHost(host)
		x.eventSink = host.sink
	})

	share := dialLine(t, addr, false)
	share.send(t, proto.MsgRegisterRequest, proto.RegisterRequest{ClientID: "cid-ce-1", Version: "v1.3.1", Host: "u@pc-linux x86_64"})
	m := share.recv(t)
	if m == nil || m.Type != proto.MsgRegisterResponse {
		t.Fatal("注册失败")
	}
	var reg proto.RegisterResponse
	if err := proto.DecodePayload(m, &reg); err != nil {
		t.Fatal(err)
	}
	help := dialLine(t, addr, false)
	help.send(t, proto.MsgJoinRequest, proto.JoinRequest{Code: reg.Code, Version: "v1.3.1"})
	if m = help.recv(t); m == nil || m.Type != proto.MsgJoinResponse {
		t.Fatal("加入失败")
	}
	share.c.Close()
	help.c.Close()
	// 结果事件在 serveConn 的 defer 里、清掉 clients 表之后投递：直接等事件到达。
	waitFor(t, func() bool {
		_, conns, _, _ := host.sink.snapshot()
		return len(conns) == 2
	}, "两条连接的结果事件应投递")

	_, conns, _, _ := host.sink.snapshot()
	if len(conns) != 2 {
		t.Fatalf("应收到 2 条连接事件，实际 %d: %v", len(conns), conns)
	}
	byOutcome := map[string]bool{}
	for _, ev := range conns {
		byOutcome[ev.Outcome] = true
		switch ev.Outcome {
		case relayext.ConnOutcomeRegistered, relayext.ConnOutcomeActivated:
			if ev.Detail != "" {
				t.Errorf("outcome=%s 的 detail 应为空，实际 %q", ev.Outcome, ev.Detail)
			}
		default:
			t.Errorf("一轮正常会话不应产生 outcome=%s（detail=%q）", ev.Outcome, ev.Detail)
		}
		if ev.IP == "" {
			t.Error("连接事件缺少来源 IP")
		}
	}
	if !byOutcome[relayext.ConnOutcomeRegistered] || !byOutcome[relayext.ConnOutcomeActivated] {
		t.Errorf("缺少 registered/activated: %v", conns)
	}

	cancel()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Serve 未在取消后返回")
	}
}

// TestConnEventRejectedOnSlotExhaustion 连接名额不足：新连接被拒时产生 rejected 事件，
// detail 标明按 IP 限流。
func TestConnEventRejectedOnSlotExhaustion(t *testing.T) {
	host := newRecordingExtHost()
	srv, addr, cancel, stopped := startRelayForShutdown(t, func(cfg *Config) {
		cfg.Limits.MaxConnectionsPerIP = 1
	}, func(x *Server) {
		x.SetExtHost(host)
		x.eventSink = host.sink
	})

	first, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	waitFor(t, func() bool {
		srv.connMu.Lock()
		defer srv.connMu.Unlock()
		return srv.connTotal == 1
	}, "第一条连接应占名额")

	second, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	second.Close()
	waitFor(t, func() bool {
		_, conns, _, _ := host.sink.snapshot()
		return len(conns) == 1
	}, "被拒连接应产生连接事件")

	_, conns, _, _ := host.sink.snapshot()
	if conns[0].Outcome != relayext.ConnOutcomeRejected || conns[0].Detail != "rate_limited_ip" {
		t.Fatalf("名额不足应为 rejected/rate_limited_ip，实际 %q/%q", conns[0].Outcome, conns[0].Detail)
	}

	cancel()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Serve 未在取消后返回")
	}
}

// TestConnEventBlockedByBlocklist 黑名单拦截（accept 处查表，连接尚未登记）：
// 产生 rejected/blocked。
func TestConnEventBlockedByBlocklist(t *testing.T) {
	host := newRecordingExtHost()
	_, addr, cancel, stopped := startRelayForShutdown(t, func(cfg *Config) {
		cfg.Blocklist = bannedLocalhost(t)
	}, func(x *Server) {
		x.SetExtHost(host)
		x.eventSink = host.sink
	})

	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	waitFor(t, func() bool {
		_, conns, _, _ := host.sink.snapshot()
		return len(conns) == 1
	}, "被拦连接应产生连接事件")

	_, conns, _, _ := host.sink.snapshot()
	if conns[0].Outcome != relayext.ConnOutcomeRejected || conns[0].Detail != "blocked" {
		t.Fatalf("黑名单拦截应为 rejected/blocked，实际 %q/%q", conns[0].Outcome, conns[0].Detail)
	}

	cancel()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Serve 未在取消后返回")
	}
}

// TestConnEventDeviceBlocked 被封设备的 join：结果事件为 rejected/device_blocked。
// 设备封禁在 serveConn 的 defer 统一投递，走真实网络而不是直调 handleMessage。
func TestConnEventDeviceBlocked(t *testing.T) {
	host := newRecordingExtHost()
	devCfg := blocklist.DefaultConfig()
	devCfg.Keyer = blocklist.DeviceKeyer
	devl, err := blocklist.Open(devCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = devl.Close() })
	if _, err := devl.Ban(devl.DeviceKey(blocklist.DeviceByClientID, "cid-dev-block"), time.Hour, false, "admin", "test"); err != nil {
		t.Fatal(err)
	}
	// NewServer 要求设备名单与 IP 名单一起开（后者是兜底）：这里配一个无封禁的 IP 名单。
	_, addr, cancel, stopped := startRelayForShutdown(t, func(cfg *Config) {
		cfg.Blocklist = newTestBlocklist(t)
		cfg.DeviceBlocklist = devl
	}, func(x *Server) {
		x.SetExtHost(host)
		x.eventSink = host.sink
	})

	help := dialLine(t, addr, false)
	help.send(t, proto.MsgJoinRequest, proto.JoinRequest{Code: "NOPECODE1", ClientID: "cid-dev-block", Version: "v1.3.1", Host: "u@dev-win amd64"})
	m := help.recv(t)
	if m == nil || m.Type != proto.MsgJoinResponse {
		t.Fatal("应收到加入响应")
	}
	var jr proto.JoinResponse
	if err := proto.DecodePayload(m, &jr); err != nil {
		t.Fatal(err)
	}
	if jr.Error != proto.BlockedMessage {
		t.Fatalf("应回访问受限，实际 %q", jr.Error)
	}
	help.c.Close()
	// 结果事件在 serveConn 的 defer 里、清掉 clients 表之后投递：直接等事件到达。
	waitFor(t, func() bool {
		_, conns, _, _ := host.sink.snapshot()
		return len(conns) == 1
	}, "被封设备连接的结果事件应投递")

	_, conns, _, _ := host.sink.snapshot()
	if len(conns) != 1 {
		t.Fatalf("应收到 1 条连接事件，实际 %d: %v", len(conns), conns)
	}
	if conns[0].Outcome != relayext.ConnOutcomeRejected || conns[0].Detail != "device_blocked" {
		t.Fatalf("设备封禁应为 rejected/device_blocked，实际 %q/%q", conns[0].Outcome, conns[0].Detail)
	}

	cancel()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Serve 未在取消后返回")
	}
}
