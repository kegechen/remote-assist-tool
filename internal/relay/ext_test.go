package relay

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/crypto"
	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/pkg/relayext"
)

// 扩展接口宿主的假实现：记录 Open / Shutdown 的调用与收到的 FinalBatch，供装配与
// 关停收尾的测试使用。真实宿主（事件日志、HTTP 服务）在后续步骤接入；这里固定的是
// relay 与宿主之间的调用契约。

// recordingSink 记录全部投递的事件。并发安全：投递来自多个连接协程。
type recordingSink struct {
	mu       sync.Mutex
	sessions []relayext.SessionEventData
	conns    []relayext.ConnEventData
	traffic  []relayext.TrafficEventData
	finals   []FinalBatch
}

func (r *recordingSink) Session(ev relayext.SessionEventData) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sessions = append(r.sessions, ev)
}

func (r *recordingSink) Conn(ev relayext.ConnEventData) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.conns = append(r.conns, ev)
}

func (r *recordingSink) Traffic(ev relayext.TrafficEventData) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.traffic = append(r.traffic, ev)
}

func (r *recordingSink) Final(final FinalBatch) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.finals = append(r.finals, final)
}

func (r *recordingSink) snapshot() (sessions []relayext.SessionEventData, conns []relayext.ConnEventData, traffic []relayext.TrafficEventData, finals []FinalBatch) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]relayext.SessionEventData(nil), r.sessions...),
		append([]relayext.ConnEventData(nil), r.conns...),
		append([]relayext.TrafficEventData(nil), r.traffic...),
		append([]FinalBatch(nil), r.finals...)
}

// recordingExtHost 假宿主：Open 可配置为失败；Sink 提供 recordingSink。
type recordingExtHost struct {
	mu       sync.Mutex
	sink     *recordingSink
	opened   bool
	openAt   time.Time
	openErr  error
	shutdown []shutdownCall
}

type shutdownCall struct {
	At    time.Time
	Final FinalBatch
}

func newRecordingExtHost() *recordingExtHost {
	return &recordingExtHost{sink: &recordingSink{}}
}

func (h *recordingExtHost) Sink() EventSink { return h.sink }

func (h *recordingExtHost) Open(ctx context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.opened = true
	h.openAt = time.Now()
	return h.openErr
}

func (h *recordingExtHost) Shutdown(ctx context.Context, final FinalBatch) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.shutdown = append(h.shutdown, shutdownCall{At: time.Now(), Final: final})
	return nil
}

func (h *recordingExtHost) wasOpened() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.opened
}

func (h *recordingExtHost) shutdownCalls() []shutdownCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]shutdownCall(nil), h.shutdown...)
}

// openTime 返回 Open 被调用的时刻（未调用过则为零值）。
func (h *recordingExtHost) openTime() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.openAt
}

// TestExtHostAssembledOnStart 登记宿主后启动：全部监听建立后 Open 一次，成功才装配
// sink 与关停收尾。一轮注册产生的会话事件经装配的 sink 投递；关停时宿主的 Shutdown
// 恰好被调用一次，FinalBatch 带该会话的最终事件（closed，close_reason="shutdown"）。
func TestExtHostAssembledOnStart(t *testing.T) {
	host := newRecordingExtHost()
	srv, addr, cancel, stopped := startRelayForShutdown(t, nil, func(x *Server) { x.SetExtHost(host) })

	if !host.wasOpened() {
		t.Fatal("启动后宿主的 Open 应已被调用")
	}
	if srv.eventSink == nil {
		t.Fatal("Open 成功后应装配 sink")
	}

	share := dialLine(t, addr, false)
	share.send(t, proto.MsgRegisterRequest, proto.RegisterRequest{ClientID: "cid-ext-2", Version: "v1.3.1", Host: "u@pc-linux x86_64"})
	m := share.recv(t)
	if m == nil || m.Type != proto.MsgRegisterResponse {
		t.Fatal("注册失败")
	}
	waitFor(t, func() bool {
		sessions, _, _, _ := host.sink.snapshot()
		return len(sessions) > 0
	}, "会话事件应经装配的 sink 投递")
	sessions, _, _, _ := host.sink.snapshot()
	if sessions[0].Kind != relayext.SessionKindCreated {
		t.Errorf("首条会话事件应为 created，实际 %s", sessions[0].Kind)
	}

	share.c.Close()
	cancel()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Serve 未在取消后返回")
	}

	calls := host.shutdownCalls()
	if len(calls) != 1 {
		t.Fatalf("宿主的 Shutdown 应恰好被调用一次，实际 %d 次", len(calls))
	}
	if len(calls[0].Final.Sessions) != 1 {
		t.Fatalf("FinalBatch 应带一条最终会话事件，实际 %d 条", len(calls[0].Final.Sessions))
	}
	final := calls[0].Final.Sessions[0]
	if final.Kind != relayext.SessionKindClosed || final.Session.CloseReason != "shutdown" {
		t.Errorf("最终事件应为 closed/shutdown，实际 %s/%s", final.Kind, final.Session.CloseReason)
	}
	if calls[0].Final.Traffic != nil {
		t.Errorf("未开计数时 FinalBatch 不应带流量样本: %+v", calls[0].Final.Traffic)
	}
}

// TestExtOpenBeforeReadyAndQUICServe 装配顺序：Open 在全部监听建立之后、onReady 与
// QUIC accept 循环之前；Open 成功后 QUIC 才开始服务。
func TestExtOpenBeforeReadyAndQUICServe(t *testing.T) {
	dir := t.TempDir()
	cert, key := filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key")
	if err := crypto.GenerateSelfSignedCert(cert, key); err != nil {
		t.Fatal(err)
	}
	host := newRecordingExtHost()
	srv, err := NewServer(&Config{
		ListenAddr: "127.0.0.1:0", QUICListenAddr: "127.0.0.1:0",
		UseTLS: true, TLSCertFile: cert, TLSKeyFile: key,
		CodeTTL: time.Minute, CodeLength: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv.SetExtHost(host)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	var readyAt time.Time
	errC := make(chan error, 1)
	go func() { errC <- srv.StartWithContextReady(ctx, func() { readyAt = time.Now(); close(ready) }) }()
	select {
	case <-ready:
	case err := <-errC:
		t.Fatalf("relay 启动失败: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("relay 启动超时")
	}
	if !host.wasOpened() {
		t.Fatal("onReady 前宿主的 Open 应已被调用")
	}
	if openAt := host.openTime(); openAt.After(readyAt) {
		t.Error("Open 应先于 onReady")
	}
	// serveQUIC 在装配之后才启动：此刻 QUIC 应已可连。
	if err := dialQUICRawForTest(srv.QUICAddr().String()); err != nil {
		t.Errorf("装配后 QUIC 应可连: %v", err)
	}
	if srv.shutdownHook == nil {
		t.Error("Open 成功后应登记关停收尾")
	}
	cancel()
	select {
	case err := <-errC:
		if err != nil {
			t.Fatalf("Serve 应正常返回: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve 未在取消后返回")
	}
	if calls := host.shutdownCalls(); len(calls) != 1 {
		t.Errorf("宿主的 Shutdown 应恰好被调用一次，实际 %d 次", len(calls))
	}
}

// TestExtOpenFailureKeepsRelayClosed Open 失败：扩展接口保持关闭（不装 sink、不登记
// 关停收尾），relay 照常服务与关停，宿主的 Shutdown 不被调用。
func TestExtOpenFailureKeepsRelayClosed(t *testing.T) {
	host := newRecordingExtHost()
	host.openErr = errors.New("open failed")
	srv, addr, cancel, stopped := startRelayForShutdown(t, nil, func(x *Server) { x.SetExtHost(host) })

	if srv.eventSink != nil {
		t.Error("Open 失败不应装配 sink")
	}
	if srv.shutdownHook != nil {
		t.Error("Open 失败不应登记关停收尾")
	}

	// relay 照常服务：一轮注册。
	share := dialLine(t, addr, false)
	share.send(t, proto.MsgRegisterRequest, proto.RegisterRequest{ClientID: "cid-ext-3", Version: "v1.3.1", Host: "u@pc-linux x86_64"})
	m := share.recv(t)
	if m == nil || m.Type != proto.MsgRegisterResponse {
		t.Fatal("Open 失败时注册应照常工作")
	}
	share.c.Close()

	cancel()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Serve 未在取消后返回")
	}
	if calls := host.shutdownCalls(); len(calls) != 0 {
		t.Errorf("Open 失败时宿主的 Shutdown 不应被调用，实际 %d 次", len(calls))
	}
}

// TestShutdownFinalBatchCarriesSessionsAndTraffic 关停 FinalBatch：各会话的最终事件
// （closed/shutdown、协助码只有指纹）与最后不足一分钟的流量样本（开了计数且有中转
// 字节时非空）。
func TestShutdownFinalBatchCarriesSessionsAndTraffic(t *testing.T) {
	host := newRecordingExtHost()
	_, addr, cancel, stopped := startRelayForShutdown(t, nil, func(x *Server) {
		x.SetExtHost(host)
		x.EnableTrafficCounters()
	})

	share := dialLine(t, addr, false)
	share.send(t, proto.MsgRegisterRequest, proto.RegisterRequest{ClientID: "cid-final-1", Version: "v1.3.1", Host: "u@pc-linux x86_64"})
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
	m = help.recv(t)
	if m == nil || m.Type != proto.MsgJoinResponse {
		t.Fatal("加入失败")
	}
	share.send(t, proto.MsgTunnelData, map[string]string{"data": "x"})
	fwd := help.recv(t)
	if fwd == nil || fwd.Type != proto.MsgTunnelData {
		t.Fatal("隧道帧未转发到对端")
	}
	share.c.Close()
	help.c.Close()
	cancel()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Serve 未在取消后返回")
	}

	calls := host.shutdownCalls()
	if len(calls) != 1 {
		t.Fatalf("宿主的 Shutdown 应恰好被调用一次，实际 %d 次", len(calls))
	}
	final := calls[0].Final
	if len(final.Sessions) != 1 {
		t.Fatalf("FinalBatch 应带一条最终会话事件，实际 %d 条", len(final.Sessions))
	}
	s0 := final.Sessions[0]
	if s0.Kind != relayext.SessionKindClosed || s0.Session.CloseReason != "shutdown" || s0.Session.CodeFP == "" {
		t.Errorf("最终事件应为 closed/shutdown 且带指纹: %s/%s/%q", s0.Kind, s0.Session.CloseReason, s0.Session.CodeFP)
	}
	if final.Traffic == nil || final.Traffic.Total.TCPUp == 0 {
		t.Fatalf("FinalBatch 应带最后的流量样本: %+v", final.Traffic)
	}
	if len(final.Traffic.Sessions) != 1 || final.Traffic.Sessions[0].Bytes.TCPUp == 0 {
		t.Fatalf("流量样本应带该会话的最终值: %+v", final.Traffic.Sessions)
	}
}

// TestShutdownHookRunsAfterDrainTimeout 排空超时不跳过后续收尾：deadline 到了仍有在途
// 连接协程时，关停钩子照常执行。
func TestShutdownHookRunsAfterDrainTimeout(t *testing.T) {
	old := shutdownTotalDeadline
	shutdownTotalDeadline = 300 * time.Millisecond
	defer func() { shutdownTotalDeadline = old }()

	hookDone := make(chan struct{})
	var srv *Server
	hook := func(ctx context.Context, final FinalBatch) {
		close(hookDone)
	}
	_, addr, cancel, stopped := startRelayForShutdown(t, func(cfg *Config) {
		cfg.UseTLS = true
		dir := t.TempDir()
		cfg.TLSCertFile = filepath.Join(dir, "server.crt")
		cfg.TLSKeyFile = filepath.Join(dir, "server.key")
		if err := crypto.GenerateSelfSignedCert(cfg.TLSCertFile, cfg.TLSKeyFile); err != nil {
			t.Fatal(err)
		}
		cfg.Blocklist = bannedLocalhost(t)
	}, func(x *Server) { srv = x; x.setShutdownHook(hook) })

	// 被封连接不在 clients 表里、回 alert 协程要等满 1 秒读超时：300ms 的 deadline
	// 必然先到，排空超时后钩子仍要执行。
	var held []net.Conn
	t.Cleanup(func() {
		for _, c := range held {
			c.Close()
		}
	})
	for i := 0; i < 2; i++ {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	waitFor(t, func() bool { return len(srv.blockedNotice) == 2 }, "回 alert 协程应在途")

	cancel()
	waitHookAndServe(t, hookDone, stopped)
}
