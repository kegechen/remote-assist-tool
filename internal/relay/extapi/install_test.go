package extapi

import (
	"context"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/relay"
)

// TestCheckBufferMB 事件内存缓冲上限：1–256 MiB，两端都含。
func TestCheckBufferMB(t *testing.T) {
	if DefaultBufferMB != 8 || MinBufferMB != 1 || MaxBufferMB != 256 {
		t.Fatalf("默认值与范围 = %d [%d, %d]，应为 8 [1, 256]", DefaultBufferMB, MinBufferMB, MaxBufferMB)
	}
	for _, mb := range []int{1, 8, 256} {
		if err := CheckBufferMB(mb); err != nil {
			t.Errorf("CheckBufferMB(%d) = %v，应接受", mb, err)
		}
	}
	for _, mb := range []int{-1, 0, 257, 1 << 20} {
		if err := CheckBufferMB(mb); err == nil {
			t.Errorf("CheckBufferMB(%d) 应报错", mb)
		}
	}
}

// TestCheckSpillMB 事件落盘上限：0 = 不落盘，否则 16–65536 MiB，两端都含。
func TestCheckSpillMB(t *testing.T) {
	if DefaultSpillMB != 256 || MinSpillMB != 16 || MaxSpillMB != 65536 {
		t.Fatalf("默认值与范围 = %d [%d, %d]，应为 256 [16, 65536]", DefaultSpillMB, MinSpillMB, MaxSpillMB)
	}
	for _, mb := range []int{0, 16, 256, 65536} {
		if err := CheckSpillMB(mb); err != nil {
			t.Errorf("CheckSpillMB(%d) = %v，应接受", mb, err)
		}
	}
	for _, mb := range []int{-1, 1, 15, 65537} {
		if err := CheckSpillMB(mb); err == nil {
			t.Errorf("CheckSpillMB(%d) 应报错", mb)
		}
	}
}

// TestInstallRejectsBadConfigWithoutTouchingServer NewHost 不接受的配置：Install 报错，srv
// 不登记宿主——relay 启动后扩展接口不存在，也不分配流量计数器。
func TestInstallRejectsBadConfigWithoutTouchingServer(t *testing.T) {
	srv := newTestServer(t, &relay.Config{ListenAddr: "127.0.0.1:0", CodeTTL: time.Hour, CodeLength: 10})
	cfg := testHostConfig(t)
	cfg.KeyFile = ""
	if h, err := Install(srv, cfg); err == nil || h != nil {
		t.Fatalf("Install(没有密钥文件路径) = %v, %v，应报错", h, err)
	}
	relayAddr, stop := startInstalledRelay(t, srv)
	defer stop()
	share, help, _ := pairOverRelay(t, relayAddr)
	relayTunnelData(t, help, share, []byte("hello"))
	if v := srv.SessionsSnapshot(); len(v) != 1 || v[0].RelayBytes != (relay.RelayBytesView{}) {
		t.Fatalf("Install 失败后不应计数：%+v", v)
	}
}

// TestInstallRegistersHostAndEnablesTrafficCounters Install 之后：relay 启动时打开扩展接口
// （HTTP 服务起来、事件日志可读），并给会话分配中转流量计数器（会话快照的 relay_bytes 随
// 转发增长）。relay 先把数据转给对端、再计数，对端收到数据时计数可能还没加上，所以要等。
func TestInstallRegistersHostAndEnablesTrafficCounters(t *testing.T) {
	srv := newTestServer(t, &relay.Config{ListenAddr: "127.0.0.1:0", CodeTTL: time.Hour, CodeLength: 10})
	h, err := Install(srv, testHostConfig(t))
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	relayAddr, stop := startInstalledRelay(t, srv)
	defer stop()
	waitFor(t, func() bool { return h.Addr() != nil }, "relay 启动后扩展接口应已监听")
	if h.Sink() == nil {
		t.Fatal("relay 启动后事件日志应已打开")
	}

	share, help, _ := pairOverRelay(t, relayAddr)
	relayTunnelData(t, help, share, []byte("hello"))
	waitFor(t, func() bool {
		v := srv.SessionsSnapshot()
		return len(v) == 1 && v[0].RelayBytes.Down > 0
	}, "help→share 的中转字节应计入会话快照的 relay_bytes.down")
}

// startInstalledRelay 在 loopback 随机端口上启动 srv，返回监听地址与停止函数（等 relay 结束）。
func startInstalledRelay(t *testing.T, srv *relay.Server) (string, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- srv.StartWithContextReady(ctx, func() { close(ready) }) }()
	select {
	case <-ready:
	case err := <-done:
		cancel()
		t.Fatalf("relay 启动失败：%v", err)
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("relay 启动超时")
	}
	return srv.Addr().String(), func() {
		cancel()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Error("relay 未在关停后结束")
		}
	}
}

// pairOverRelay 用线路协议让一个 share 注册、一个 help 加入，返回两端连接与协助码。
func pairOverRelay(t *testing.T, relayAddr string) (share, help *lineConn, code string) {
	t.Helper()
	share = dialLineConn(t, relayAddr)
	share.send(t, proto.MsgRegisterRequest, proto.RegisterRequest{ClientID: "cid-install-share", Version: "v1.3.1"})
	var reg proto.RegisterResponse
	share.recvType(t, proto.MsgRegisterResponse, &reg)
	if reg.Code == "" {
		t.Fatal("注册没有拿到协助码")
	}
	help = dialLineConn(t, relayAddr)
	help.send(t, proto.MsgJoinRequest, proto.JoinRequest{Code: reg.Code, Version: "v1.3.1"})
	var join proto.JoinResponse
	help.recvType(t, proto.MsgJoinResponse, &join)
	if !join.Success {
		t.Fatalf("join = %+v，应成功", join)
	}
	var ready proto.SessionReady
	share.recvType(t, proto.MsgSessionReady, &ready)
	return share, help, reg.Code
}

// relayTunnelData 从 from 发一段隧道数据，等 to 收到。
func relayTunnelData(t *testing.T, from, to *lineConn, data []byte) {
	t.Helper()
	from.send(t, proto.MsgTunnelData, proto.TunnelData{Data: data})
	var got proto.TunnelData
	to.recvType(t, proto.MsgTunnelData, &got)
	if string(got.Data) != string(data) {
		t.Fatalf("收到的隧道数据 = %q，应为 %q", got.Data, data)
	}
}
