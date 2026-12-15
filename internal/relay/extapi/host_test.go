package extapi

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/relay"
	"github.com/remote-assist/tool/internal/relay/blocklist"
	"github.com/remote-assist/tool/internal/version"
	"github.com/remote-assist/tool/pkg/relayext"
)

// hostResp 是经真实 HTTP 拿到的一个响应；signed 表示响应签名校验通过。
type hostResp struct {
	status int
	body   []byte
	signed bool
}

func (r hostResp) decode(t *testing.T, v any) {
	t.Helper()
	if err := json.Unmarshal(r.body, v); err != nil {
		t.Fatalf("decode %q: %v", r.body, err)
	}
}

// hostClient 用密钥文件里的密钥给请求签名，经 loopback 访问 Host。
type hostClient struct {
	t    *testing.T
	addr string
	key  relayext.Key
	boot string // 空 = 不带启动标识（boot=-）
	hc   *http.Client
}

func newHostClient(t *testing.T, h *Host, keyFile string) *hostClient {
	t.Helper()
	addr := h.Addr()
	if addr == nil {
		t.Fatal("Host 还没有在监听")
	}
	return &hostClient{t: t, addr: addr.String(), key: readTestKey(t, keyFile), hc: &http.Client{Timeout: 40 * time.Second}}
}

func readTestKey(t *testing.T, path string) relayext.Key {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read key file: %v", err)
	}
	k, err := relayext.ParseKeyFile(data)
	if err != nil {
		t.Fatalf("parse key file: %v", err)
	}
	return k
}

func (c *hostClient) do(method, uri, body string) hostResp {
	c.t.Helper()
	req, err := http.NewRequest(method, "http://"+c.addr+uri, strings.NewReader(body))
	if err != nil {
		c.t.Fatalf("new request: %v", err)
	}
	boot := c.boot
	if boot == "" {
		boot = relayext.NoBoot
	}
	a, err := relayext.SignRequest(c.key, method, uri, []byte(body), boot, time.Now())
	if err != nil {
		c.t.Fatalf("sign: %v", err)
	}
	req.Header.Set(relayext.HeaderAuthorization, a.Header())
	resp, err := c.hc.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, uri, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatalf("read body: %v", err)
	}
	sigErr := relayext.VerifyResponse(c.key, a.Nonce, resp.StatusCode, b, resp.Header.Get(relayext.HeaderResponseSig))
	return hostResp{status: resp.StatusCode, body: b, signed: sigErr == nil}
}

// info 取 /v1/info（不带启动标识），并记下 boot_id 供之后的请求使用。
func (c *hostClient) info() relayext.Info {
	c.t.Helper()
	c.boot = ""
	r := c.do(http.MethodGet, relayext.PathInfo, "")
	if r.status != http.StatusOK || !r.signed {
		c.t.Fatalf("/v1/info: status=%d signed=%v body=%s", r.status, r.signed, r.body)
	}
	var info relayext.Info
	r.decode(c.t, &info)
	c.boot = info.BootID
	return info
}

// newTestServer 构造一个不启动监听的 relay.Server。
func newTestServer(t *testing.T, cfg *relay.Config) *relay.Server {
	t.Helper()
	if cfg == nil {
		cfg = &relay.Config{}
	}
	srv, err := relay.NewServer(cfg)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	return srv
}

// testHostConfig 返回测试用的宿主配置：空闲的 loopback 端口、t.TempDir() 里的状态目录与
// 密钥文件、调短的端口重试与等确认时长。
func testHostConfig(t *testing.T) HostConfig {
	t.Helper()
	dir := t.TempDir()
	return HostConfig{
		Listen:         freeLoopbackAddr(t),
		KeyFile:        filepath.Join(dir, "ext-api.key"),
		Events:         Config{StateDir: dir, BufferBytes: 1 << 20, AckWait: 50 * time.Millisecond},
		ListenInfo:     relayext.ListenInfo{TCP: ":8443", QUIC: ":8443"},
		NodeMode:       true,
		ListenRetry:    20 * time.Millisecond,
		ListenRetryMax: 20 * time.Millisecond,
	}
}

// openTestHost 构造并打开宿主，测试结束时关停。
func openTestHost(t *testing.T, srv *relay.Server, cfg HostConfig) *Host {
	t.Helper()
	if srv == nil {
		srv = newTestServer(t, nil)
	}
	h, err := NewHost(srv, cfg)
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Open(context.Background()); err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = h.Shutdown(ctx, relay.FinalBatch{})
	})
	return h
}

// dialFails 断言地址上已经没有服务在监听。
func dialFails(t *testing.T, addr string) {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err == nil {
		_ = c.Close()
		t.Fatalf("%s 仍在监听", addr)
	}
}

// TestCheckListen 只接受 loopback IP 字面量 + 1–65535 的端口；不是 loopback 的报
// ErrListenNotLoopback（扩展接口不启用、relay 照常），端口越界等是配置错误。
func TestCheckListen(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:18080", "[::1]:18080", "127.0.0.2:1", "127.0.0.1:65535"} {
		if err := CheckListen(addr); err != nil {
			t.Errorf("CheckListen(%q) = %v，应接受", addr, err)
		}
	}
	for _, addr := range []string{"0.0.0.0:18080", "192.0.2.1:18080", "localhost:18080", ":18080", "[::]:18080"} {
		if err := CheckListen(addr); !errors.Is(err, ErrListenNotLoopback) {
			t.Errorf("CheckListen(%q) = %v，应为 ErrListenNotLoopback", addr, err)
		}
	}
	for _, addr := range []string{"127.0.0.1:0", "127.0.0.1:65536", "127.0.0.1:x", "127.0.0.1", ""} {
		err := CheckListen(addr)
		if err == nil || errors.Is(err, ErrListenNotLoopback) {
			t.Errorf("CheckListen(%q) = %v，应为配置错误", addr, err)
		}
	}
}

// TestNewHostRejectsBadConfig 缺 relay、监听地址不合格、没有密钥文件路径时构造失败。
func TestNewHostRejectsBadConfig(t *testing.T) {
	srv := newTestServer(t, nil)
	if _, err := NewHost(nil, testHostConfig(t)); err == nil {
		t.Error("没有 relay.Server 应报错")
	}
	cfg := testHostConfig(t)
	cfg.Listen = "192.0.2.1:18080"
	if _, err := NewHost(srv, cfg); !errors.Is(err, ErrListenNotLoopback) {
		t.Errorf("非 loopback 监听：err = %v", err)
	}
	cfg = testHostConfig(t)
	cfg.Listen = "127.0.0.1:0"
	if _, err := NewHost(srv, cfg); err == nil {
		t.Error("端口 0 应报错")
	}
	cfg = testHostConfig(t)
	cfg.KeyFile = ""
	if _, err := NewHost(srv, cfg); err == nil {
		t.Error("没有密钥文件路径应报错")
	}
}

// TestNewHostDefaults 版本串缺省取 version.Info()（与 relay 自报的版本同源），启动标识缺省
// 随机生成，启动时刻缺省取构造时刻；显式给出的原样保留。
func TestNewHostDefaults(t *testing.T) {
	srv := newTestServer(t, nil)
	fc := newFakeClock()
	cfg := testHostConfig(t)
	cfg.Events.Clock = fc.Now
	h, err := NewHost(srv, cfg)
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if h.cfg.Events.Version != version.Info() {
		t.Errorf("Version = %q，应为 version.Info() = %q", h.cfg.Events.Version, version.Info())
	}
	if b, err := hex.DecodeString(h.BootID()); err != nil || len(b) != 16 || strings.ToLower(h.BootID()) != h.BootID() {
		t.Errorf("BootID = %q，应为 32 个小写十六进制字符", h.BootID())
	}
	if h.cfg.Events.StartedAtMs != fc.Now().UnixMilli() {
		t.Errorf("StartedAtMs = %d，应为 %d", h.cfg.Events.StartedAtMs, fc.Now().UnixMilli())
	}
	h2, _ := NewHost(srv, cfg)
	if h2.BootID() == h.BootID() {
		t.Error("每个宿主应生成不同的启动标识")
	}

	cfg.Events.Version, cfg.Events.BootID, cfg.Events.StartedAtMs = "v9.9.9-test", testBootID, 1732770000000
	h, err = NewHost(srv, cfg)
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if h.cfg.Events.Version != "v9.9.9-test" || h.BootID() != testBootID || h.cfg.Events.StartedAtMs != 1732770000000 {
		t.Errorf("显式值被改写：%+v", h.cfg.Events)
	}
	if h.Sink() != nil || h.Addr() != nil {
		t.Error("Open 之前 Sink、Addr 应为 nil")
	}
}

// TestHostServesSignedAPI Open 生成密钥文件、开事件日志、起 HTTP：签名请求经真实 loopback
// 拿到签名响应；/v1/info 报配置的监听、节点模式与事件日志；Sink 投递的事件能读到；关停后端口
// 释放、事件日志干净收尾（同一状态目录再打开沿用 log_id）；重复关停无害。
func TestHostServesSignedAPI(t *testing.T) {
	cfg := testHostConfig(t)
	srv := newTestServer(t, nil)
	h, err := NewHost(srv, cfg)
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Open(context.Background()); err != nil {
		t.Fatalf("Open: %v", err)
	}
	if h.Sink() == nil {
		t.Fatal("Open 之后 Sink 不应为 nil")
	}
	c := newHostClient(t, h, cfg.KeyFile)
	info := c.info()
	wantCaps := []string{relayext.CapStatus, relayext.CapSessions, relayext.CapCertificates, relayext.CapJoinsPause, relayext.CapEvents, relayext.CapClientUpdate}
	if strings.Join(info.Capabilities, ",") != strings.Join(wantCaps, ",") {
		t.Errorf("capabilities = %v，应为 %v（黑名单关闭）", info.Capabilities, wantCaps)
	}
	if info.API != relayext.APIVersion || info.BootID != h.BootID() || info.RelayVersion != version.Info() ||
		info.Listen != cfg.ListenInfo || !info.NodeMode || info.StartedAtMs == 0 {
		t.Errorf("info = %+v", info)
	}
	if info.Events.LogID == "" || info.Events.Head == 0 {
		t.Fatalf("事件日志 = %+v，应已写入 relay_started", info.Events)
	}

	for _, uri := range []string{relayext.PathStatus, relayext.PathSessions, relayext.PathCertificates, relayext.PathJoins} {
		if r := c.do(http.MethodGet, uri, ""); r.status != http.StatusOK || !r.signed {
			t.Errorf("GET %s: status=%d signed=%v body=%s", uri, r.status, r.signed, r.body)
		}
	}

	h.Sink().Conn(relayext.ConnEventData{IP: "192.0.2.30", Outcome: relayext.ConnOutcomeScanned})
	r := c.do(http.MethodGet, eventsURI("log_id", info.Events.LogID, "after", u64(info.Events.Head), "wait", "5"), "")
	var page relayext.EventsPage
	r.decode(t, &page)
	if r.status != http.StatusOK || len(page.Events) != 1 || page.Events[0].Type != relayext.EventConn {
		t.Fatalf("经 Sink 投递的事件：status=%d page=%+v", r.status, page)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := h.Shutdown(ctx, relay.FinalBatch{}); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	dialFails(t, cfg.Listen)
	if err := h.Shutdown(ctx, relay.FinalBatch{}); err != nil {
		t.Fatalf("重复 Shutdown: %v", err)
	}

	l, err := Open(ctx, Config{StateDir: cfg.Events.StateDir, BufferBytes: 1 << 20, BootID: testBootID})
	if err != nil {
		t.Fatalf("重新打开事件日志: %v", err)
	}
	defer l.Close()
	if l.LogID() != info.Events.LogID {
		t.Errorf("正常关停后再打开 log_id = %s，应沿用 %s", l.LogID(), info.Events.LogID)
	}
}

// TestHostBlocklistCapability relay 开着黑名单时能力列表报 blocklist 与 blocklist.manage，
// 黑名单接口可用。
func TestHostBlocklistCapability(t *testing.T) {
	bl, err := blocklist.Open(blocklist.DefaultConfig())
	if err != nil {
		t.Fatalf("open blocklist: %v", err)
	}
	t.Cleanup(func() { _ = bl.Close() })
	cfg := testHostConfig(t)
	h := openTestHost(t, newTestServer(t, &relay.Config{Blocklist: bl}), cfg)
	c := newHostClient(t, h, cfg.KeyFile)
	info := c.info()
	want := []string{relayext.CapStatus, relayext.CapSessions, relayext.CapCertificates,
		relayext.CapBlocklist, relayext.CapBlocklistManage, relayext.CapJoinsPause, relayext.CapEvents, relayext.CapClientUpdate}
	if strings.Join(info.Capabilities, ",") != strings.Join(want, ",") {
		t.Fatalf("capabilities = %v，应为 %v", info.Capabilities, want)
	}
	if r := c.do(http.MethodGet, relayext.PathBlocklist, ""); r.status != http.StatusOK || !r.signed {
		t.Fatalf("GET /v1/blocklist: status=%d body=%s", r.status, r.body)
	}
}

// TestHostOpenFailureLeavesNothing 事件日志打不开（配置缺陷）时 Open 报错：不生成密钥文件、
// 不监听、Sink 为 nil，之后的 Shutdown 是无操作——relay 照常服务、扩展接口保持关闭。
func TestHostOpenFailureLeavesNothing(t *testing.T) {
	cfg := testHostConfig(t)
	cfg.Events.BufferBytes = 0
	h, err := NewHost(newTestServer(t, nil), cfg)
	if err != nil {
		t.Fatalf("NewHost: %v", err)
	}
	if err := h.Open(context.Background()); err == nil {
		t.Fatal("事件日志打不开时 Open 应报错")
	}
	if h.Sink() != nil || h.Addr() != nil {
		t.Error("Open 失败后 Sink、Addr 应为 nil")
	}
	if _, err := os.Lstat(cfg.KeyFile); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Open 失败不应生成密钥文件：%v", err)
	}
	dialFails(t, cfg.Listen)
	if err := h.Shutdown(context.Background(), relay.FinalBatch{}); err != nil {
		t.Errorf("Open 失败后的 Shutdown = %v", err)
	}
}

// TestHostKeyFileUnusableStillServes 密钥文件生成失败不致命：HTTP 照常起，所有请求 401；
// 修好密钥文件后热换生效，不用重启。
func TestHostKeyFileUnusableStillServes(t *testing.T) {
	cfg := testHostConfig(t)
	cfg.KeyFile = filepath.Join(t.TempDir(), "missing", "ext-api.key") // 目录不存在：生成失败
	cfg.KeyReload = time.Millisecond
	h := openTestHost(t, nil, cfg)
	if h.Addr() == nil {
		t.Fatal("密钥文件生成失败时 HTTP 仍应起来")
	}
	key := mustKey(t)
	c := &hostClient{t: t, addr: h.Addr().String(), key: key, hc: &http.Client{Timeout: 10 * time.Second}}
	r := c.do(http.MethodGet, relayext.PathInfo, "")
	var e relayext.ErrorResponse
	r.decode(t, &e)
	if r.status != http.StatusUnauthorized || e.Code != relayext.CodeUnauthorized {
		t.Fatalf("没有可用密钥：status=%d body=%s", r.status, r.body)
	}

	if err := os.MkdirAll(filepath.Dir(cfg.KeyFile), 0o700); err != nil {
		t.Fatal(err)
	}
	writeKeyFile(t, cfg.KeyFile, relayext.EncodeKeyFile(key))
	time.Sleep(5 * time.Millisecond)
	c.info()
}

// TestHostListenBusyRetries 监听端口被占不致命：Open 成功、后台重试，端口空出来后接上。
func TestHostListenBusyRetries(t *testing.T) {
	addr, release := occupy(t)
	cfg := testHostConfig(t)
	cfg.Listen = addr
	h := openTestHost(t, nil, cfg)
	if h.Addr() != nil {
		t.Fatal("端口被占时不应已在监听")
	}
	release()
	deadline := time.Now().Add(5 * time.Second)
	for h.Addr() == nil {
		if time.Now().After(deadline) {
			t.Fatal("端口空出来后没有接上")
		}
		time.Sleep(10 * time.Millisecond)
	}
	newHostClient(t, h, cfg.KeyFile).info()
}

// TestHostShutdownServesTailBeforeClosing 关停时先收尾事件日志、再关 HTTP：挂起的长轮询
// 拿到 relay_stopping 正常返回；确认追到 head 后等确认立即结束；之后端口关闭。
func TestHostShutdownServesTailBeforeClosing(t *testing.T) {
	cfg := testHostConfig(t)
	cfg.Events.AckWait = 10 * time.Second
	h := openTestHost(t, nil, cfg)
	c := newHostClient(t, h, cfg.KeyFile)
	info := c.info()
	id, head := info.Events.LogID, info.Events.Head

	polled := make(chan hostResp, 1)
	go func() {
		polled <- c.do(http.MethodGet, eventsURI("log_id", id, "after", u64(head), "wait", "30"), "")
	}()
	time.Sleep(100 * time.Millisecond)

	shut := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		shut <- h.Shutdown(ctx, relay.FinalBatch{})
	}()

	var page relayext.EventsPage
	select {
	case r := <-polled:
		r.decode(t, &page)
		if r.status != http.StatusOK || len(page.Events) == 0 || page.Events[len(page.Events)-1].Type != relayext.EventRelayStopping {
			t.Fatalf("挂起的长轮询：status=%d page=%+v", r.status, page)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("关停时挂起的长轮询应拿到 relay_stopping 返回")
	}

	last := page.Events[len(page.Events)-1].Seq
	if r := c.do(http.MethodPost, relayext.PathEventsAck, `{"log_id":"`+id+`","seq":`+u64(last)+`}`); r.status != http.StatusOK {
		t.Fatalf("关停期间确认：status=%d body=%s", r.status, r.body)
	}
	select {
	case err := <-shut:
		if err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("确认追到 head 后 Shutdown 应很快返回")
	}
	dialFails(t, cfg.Listen)
}
