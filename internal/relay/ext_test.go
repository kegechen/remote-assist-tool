package relay

import (
	"context"
	"sync"
	"testing"
	"time"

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

// TestSetExtHostRegistersOnly SetExtHost 只登记，不改变任何行为：登记宿主后启动 relay、
// 跑一轮会话再关停，宿主的 Open / Shutdown 不被调用、sink 没有收到任何事件——装配
// （Open 成功才装 sink、登记关停排空）在后续步骤接入。
func TestSetExtHostRegistersOnly(t *testing.T) {
	host := newRecordingExtHost()
	srv, addr, cancel, stopped := startRelayForShutdown(t, nil, func(x *Server) { x.SetExtHost(host) })

	share := dialLine(t, addr, false)
	share.send(t, proto.MsgRegisterRequest, proto.RegisterRequest{ClientID: "cid-ext-1", Version: "v1.3.1", Host: "u@pc-linux x86_64"})
	m := share.recv(t)
	if m == nil || m.Type != proto.MsgRegisterResponse {
		t.Fatal("注册失败")
	}
	share.c.Close()
	waitFor(t, func() bool {
		srv.clientsMu.RLock()
		defer srv.clientsMu.RUnlock()
		return len(srv.clients) == 0
	}, "连接应退出")

	cancel()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Serve 未在取消后返回")
	}

	if host.wasOpened() {
		t.Error("宿主的 Open 被调用：SetExtHost 应只登记、不装配")
	}
	if calls := host.shutdownCalls(); len(calls) != 0 {
		t.Errorf("宿主的 Shutdown 被调用了 %d 次", len(calls))
	}
	sessions, conns, traffic, finals := host.sink.snapshot()
	if len(sessions)+len(conns)+len(traffic)+len(finals) != 0 {
		t.Errorf("sink 收到了事件：session=%d conn=%d traffic=%d final=%d",
			len(sessions), len(conns), len(traffic), len(finals))
	}
}
