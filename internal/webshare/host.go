// Package webshare 实现纯传输无关的 remote-assist 被协助端（share）协议内核：
// 零 net / os / cgo 依赖，既可被 cmd/webwasm 编译进浏览器 WebAssembly（通过 WebSocket 接入 Relay），
// 也可在标准 Go 环境中直接进行单元测试与与 webclient 的端到端联调。
package webshare

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/remote-assist/tool/internal/agent"
	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/version"
)

const (
	defaultRegisterTimeout = 15 * time.Second
	defaultHeartbeatPeriod = 25 * time.Second
)

// Transport 抽象一条到 relay 的消息传输通道（浏览器侧为 WebSocket，测试侧可为内存管道）。
type Transport interface {
	SendText(msg string) error
	Close() error
}

// EventHandler 接收 share 会话生命周期与审计事件。
type EventHandler func(event, data string)

// ToolInvoker 由宿主环境（浏览器 JS / 单测桩）实现具体的浏览器能力调用：
//   - 屏幕：screen_capture / desktop_stream
//   - 文件：list_dir / stat / glob / read_file / write_file / tail_log / grep / file_md5
type ToolInvoker interface {
	Invoke(ctx context.Context, tool string, args json.RawMessage, sink agent.StreamSink) (json.RawMessage, error)
}

// ToolInvokerFunc 允许用函数适配 ToolInvoker。
type ToolInvokerFunc func(ctx context.Context, tool string, args json.RawMessage, sink agent.StreamSink) (json.RawMessage, error)

func (f ToolInvokerFunc) Invoke(ctx context.Context, tool string, args json.RawMessage, sink agent.StreamSink) (json.RawMessage, error) {
	return f(ctx, tool, args, sink)
}

// SharePolicy 控制浏览器共享端当前开放的能力边界，可随时热更新。
type SharePolicy struct {
	ScreenEnabled bool `json:"screen_enabled"`
	FilesEnabled  bool `json:"files_enabled"`
	AllowWrite    bool `json:"allow_write"`
}

// StartRequest 发起浏览器共享端注册的参数。
type StartRequest struct {
	Server      string `json:"server,omitempty"`
	Host        string `json:"host,omitempty"`
	ClientID    string `json:"client_id,omitempty"`
	RequestCode string `json:"request_code,omitempty"`
	ReuseToken  string `json:"reuse_token,omitempty"`
	MinProto    string `json:"min_proto,omitempty"`
}

// RegisterResult 注册成功后返回给前端的协助码与会话元信息。
type RegisterResult struct {
	Code       string `json:"code"`
	ExpiresAt  int64  `json:"expires_at"`
	CodeSticky bool   `json:"code_sticky"`
	Server     string `json:"server"`
	ClientID   string `json:"client_id"`
	Version    string `json:"version"`
}

// StatusSnapshot 当前共享端状态快照。
type StatusSnapshot struct {
	Active       bool        `json:"active"`
	Code         string      `json:"code,omitempty"`
	ExpiresAt    int64       `json:"expires_at,omitempty"`
	CodeSticky   bool        `json:"code_sticky,omitempty"`
	Server       string      `json:"server,omitempty"`
	PeerJoined   bool        `json:"peer_joined"`
	PeerGen      uint64      `json:"peer_gen,omitempty"`
	SessionID    string      `json:"session_id,omitempty"`
	PeerHost     string      `json:"peer_host,omitempty"`
	PeerVersion  string      `json:"peer_version,omitempty"`
	ProtoVersion string      `json:"proto_version,omitempty"`
	P2PAlive     bool        `json:"p2p_alive,omitempty"`
	P2PPath      string      `json:"p2p_path,omitempty"`
	Policy       SharePolicy `json:"policy"`
	Version      string      `json:"version"`
}

type transportMsgConn struct {
	mu sync.Mutex
	tr Transport
}

func (c *transportMsgConn) SendMessage(t proto.MessageType, payload interface{}) error {
	var raw json.RawMessage
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		raw = b
	}
	wire, err := json.Marshal(proto.Message{
		Type:    t,
		Payload: raw,
	})
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tr.SendText(string(wire))
}

// Host 管理单条浏览器 WASM 到 relay 的被协助端（share）会话。
type Host struct {
	tr      Transport
	msgConn *transportMsgConn
	invoker ToolInvoker
	onEvent EventHandler

	mu           sync.RWMutex
	active       bool
	closed       bool
	code         string
	expiresAt    int64
	codeSticky   bool
	reuseToken   string
	clientID     string
	server       string
	minProto     string
	peerJoined   bool
	peerGen      uint64
	sessionID    string
	peerHost     string
	peerVersion  string
	protoVersion string
	p2pAlive     bool
	p2pPath      string
	policy       SharePolicy
	daemon       *agent.Daemon
	daemonCancel context.CancelFunc
	hbCancel     context.CancelFunc

	// p2pReportMu 串行化向 relay 上报 p2p_connected / heartbeat(p2p_alive) 的状态读取与发帧，
	// 防止并发切换或周期心跳乱序覆盖直连租约。锁序恒为 p2pReportMu -> mu / msgConn.mu。
	p2pReportMu sync.Mutex

	activeMu   sync.Mutex
	screenCanc map[uint64]context.CancelFunc
	filesCanc  map[uint64]context.CancelFunc
	writeCanc  map[uint64]context.CancelFunc
	webrtcCanc map[uint64]context.CancelFunc
	activeSeq  uint64

	waitMu sync.Mutex
	regCh  chan proto.RegisterResponse
	errCh  chan proto.ErrorMessage

	lastRxUnix atomic.Int64
	hbPeriod   time.Duration
}

// New 创建浏览器 share 会话宿主；tr 必须是已打开的到 relay 的 WebSocket 传输。
func New(tr Transport, invoker ToolInvoker, onEvent EventHandler) *Host {
	return &Host{
		tr:       tr,
		msgConn:  &transportMsgConn{tr: tr},
		invoker:  invoker,
		onEvent:  onEvent,
		hbPeriod: defaultHeartbeatPeriod,
	}
}

func (h *Host) emit(event, data string) {
	if h.onEvent != nil {
		h.onEvent(event, data)
	}
}

func (h *Host) emitJSON(event string, v any) {
	b, _ := json.Marshal(v)
	h.emit(event, string(b))
}

// SetPolicy 热更新浏览器共享端的能力权限（屏幕共享 / 授权目录 / 写入开关）。
// 关闭屏幕、文件授权或写入权限时，立即取消对应的在途调用（如持续推流中的 desktop_stream 或 write_file）。
func (h *Host) SetPolicy(p SharePolicy) {
	h.mu.Lock()
	prev := h.policy
	h.policy = p
	h.mu.Unlock()

	if prev.ScreenEnabled && !p.ScreenEnabled {
		h.cancelCategory("screen")
	}
	if prev.FilesEnabled && !p.FilesEnabled {
		h.cancelCategory("files")
		h.cancelCategory("write")
	} else if prev.AllowWrite && !p.AllowWrite {
		h.cancelCategory("write")
	}
}

func (h *Host) trackCall(category string, parent context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	h.activeMu.Lock()
	h.activeSeq++
	id := h.activeSeq
	switch category {
	case "screen":
		if h.screenCanc == nil {
			h.screenCanc = map[uint64]context.CancelFunc{}
		}
		h.screenCanc[id] = cancel
	case "write":
		if h.writeCanc == nil {
			h.writeCanc = map[uint64]context.CancelFunc{}
		}
		h.writeCanc[id] = cancel
	case "webrtc":
		if h.webrtcCanc == nil {
			h.webrtcCanc = map[uint64]context.CancelFunc{}
		}
		h.webrtcCanc[id] = cancel
	default:
		if h.filesCanc == nil {
			h.filesCanc = map[uint64]context.CancelFunc{}
		}
		h.filesCanc[id] = cancel
	}
	h.activeMu.Unlock()
	return ctx, func() {
		cancel()
		h.activeMu.Lock()
		switch category {
		case "screen":
			delete(h.screenCanc, id)
		case "write":
			delete(h.writeCanc, id)
		case "webrtc":
			delete(h.webrtcCanc, id)
		default:
			delete(h.filesCanc, id)
		}
		h.activeMu.Unlock()
	}
}

func (h *Host) cancelCategory(category string) {
	h.activeMu.Lock()
	var list []context.CancelFunc
	var target map[uint64]context.CancelFunc
	switch category {
	case "screen":
		target = h.screenCanc
	case "write":
		target = h.writeCanc
	case "webrtc":
		target = h.webrtcCanc
	default:
		target = h.filesCanc
	}
	for id, fn := range target {
		list = append(list, fn)
		delete(target, id)
	}
	h.activeMu.Unlock()
	for _, fn := range list {
		fn()
	}
}

// replaceCategoryCall 在单次 activeMu 持锁内清空旧分类调用并登记新调用，消除并发 Offer 交错覆盖窗口。
func (h *Host) replaceCategoryCall(category string, parent context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	var old []context.CancelFunc
	h.activeMu.Lock()
	h.activeSeq++
	id := h.activeSeq
	var target *map[uint64]context.CancelFunc
	switch category {
	case "screen":
		target = &h.screenCanc
	case "write":
		target = &h.writeCanc
	case "webrtc":
		target = &h.webrtcCanc
	default:
		target = &h.filesCanc
	}
	for oldID, fn := range *target {
		old = append(old, fn)
		delete(*target, oldID)
	}
	if *target == nil {
		*target = map[uint64]context.CancelFunc{}
	}
	(*target)[id] = cancel
	h.activeMu.Unlock()
	for _, fn := range old {
		fn()
	}
	return ctx, func() {
		cancel()
		h.activeMu.Lock()
		delete(*target, id)
		h.activeMu.Unlock()
	}
}

// Policy 返回当前生效的权限快照。
func (h *Host) Policy() SharePolicy {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.policy
}

// ReuseCredentials 返回可用于短断线重连复用协助码的 (code, reuseToken, clientID)。
func (h *Host) ReuseCredentials() (code, reuseToken, clientID string) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.code, h.reuseToken, h.clientID
}

// Status 返回当前共享端状态快照。
func (h *Host) Status() StatusSnapshot {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return StatusSnapshot{
		Active:       h.active && !h.closed,
		Code:         h.code,
		ExpiresAt:    h.expiresAt,
		CodeSticky:   h.codeSticky,
		Server:       h.server,
		PeerJoined:   h.peerJoined,
		PeerGen:      h.peerGen,
		SessionID:    h.sessionID,
		PeerHost:     h.peerHost,
		PeerVersion:  h.peerVersion,
		ProtoVersion: h.protoVersion,
		P2PAlive:     h.p2pAlive,
		P2PPath:      h.p2pPath,
		Policy:       h.policy,
		Version:      version.Info() + "-webshare",
	}
}

// SetP2PStatus 将浏览器侧 WebRTC 直连状态同步到 Relay，使中继看板可准确识别 P2P 直连并维护租约。
// 当 alive=true 时上报 MsgP2PConnected（默认 path="direct"）并立即发送一次 p2p_alive=true 心跳；
// 当 alive=false 时立即发送一次 p2p_alive=false 心跳以清掉租约（注：在不改 Relay 的前提下，若协助端仍在线，
// Relay 的 p2pDirectLocked 租约判定会立刻感知回退中继，看板 ConnMode 则沿用既有逻辑至协助端离场/换代后复位）。
// peerGen > 0 时会校验当前协助端代数（同协助码换协助端时 SessionID 不变，故必须按单调 peerGen 防跨代串台）。
func (h *Host) SetP2PStatus(alive bool, path string, peerGen uint64) {
	normPath := ""
	if alive {
		switch strings.TrimSpace(path) {
		case "", proto.P2PPathDirect:
			normPath = proto.P2PPathDirect
		case proto.P2PPathUDPRelay:
			normPath = proto.P2PPathUDPRelay
		default:
			normPath = proto.P2PPathDirect
		}
	}

	h.p2pReportMu.Lock()
	defer h.p2pReportMu.Unlock()

	h.mu.Lock()
	if !h.active || h.closed {
		h.mu.Unlock()
		return
	}
	if alive && !h.peerJoined {
		h.mu.Unlock()
		return
	}
	if peerGen > 0 && h.peerGen != peerGen {
		h.mu.Unlock()
		return
	}
	if h.p2pAlive == alive && h.p2pPath == normPath {
		h.mu.Unlock()
		return
	}
	h.p2pAlive = alive
	h.p2pPath = normPath
	curSID := h.sessionID
	h.mu.Unlock()

	if alive && curSID != "" {
		_ = h.msgConn.SendMessage(proto.MsgP2PConnected, &proto.P2PConnected{
			SessionID: curSID,
			Path:      normPath,
		})
	}
	p2pAlive := alive
	_ = h.msgConn.SendMessage(proto.MsgHeartbeat, &proto.Heartbeat{
		Timestamp: time.Now().Unix(),
		P2PAlive:  &p2pAlive,
	})
}

func (h *Host) currentP2PAlive() bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.active && !h.closed && h.peerJoined && h.p2pAlive
}

// sendP2PFalseIfIdle 在会话切换或协助端离开清空 p2pAlive 后，立即向 relay 上报一次 p2p_alive=false，
// 避免中继看板在下一轮 25s 心跳前仍因租约未过期而继续显示 P2P。
func (h *Host) sendP2PFalseIfIdle() {
	h.p2pReportMu.Lock()
	defer h.p2pReportMu.Unlock()
	h.mu.RLock()
	stillOff := h.active && !h.closed && (!h.peerJoined || !h.p2pAlive)
	h.mu.RUnlock()
	if !stillOff {
		return
	}
	p2pAlive := false
	_ = h.msgConn.SendMessage(proto.MsgHeartbeat, &proto.Heartbeat{
		Timestamp: time.Now().Unix(),
		P2PAlive:  &p2pAlive,
	})
}

// Start 在已建连的 Transport 上发送 RegisterRequest 并等待 relay 下发协助码。
func (h *Host) Start(ctx context.Context, req StartRequest) (*RegisterResult, error) {
	h.mu.RLock()
	alreadyClosed := h.closed
	h.mu.RUnlock()
	if alreadyClosed {
		return nil, errors.New("share host closed")
	}

	minProto, err := proto.NormalizeMinProto(strings.TrimSpace(req.MinProto))
	if err != nil {
		return nil, err
	}
	clientID := strings.TrimSpace(req.ClientID)
	if clientID == "" {
		clientID = randomClientID()
	}

	regCh := make(chan proto.RegisterResponse, 1)
	errCh := make(chan proto.ErrorMessage, 4)
	h.waitMu.Lock()
	h.regCh = regCh
	h.errCh = errCh
	h.waitMu.Unlock()
	defer func() {
		h.waitMu.Lock()
		h.regCh = nil
		h.errCh = nil
		h.waitMu.Unlock()
	}()

	h.mu.RLock()
	closedAfterInstall := h.closed
	h.mu.RUnlock()
	if closedAfterInstall {
		return nil, errors.New("share host closed")
	}

	shareVer := version.Info() + "-webshare"
	p2pAlive := false
	regReq := &proto.RegisterRequest{
		ClientID:             clientID,
		Version:              shareVer,
		Host:                 sanitizeHost(req.Host),
		SupportsUpdateNotice: true,
		SupportsStickyCode:   true,
		RequestCode:          strings.TrimSpace(req.RequestCode),
		ReuseToken:           strings.TrimSpace(req.ReuseToken),
		P2PAlive:             &p2pAlive,
	}
	if err := h.msgConn.SendMessage(proto.MsgRegisterRequest, regReq); err != nil {
		return nil, fmt.Errorf("发送注册请求失败: %w", err)
	}

	regCtx, regCancel := context.WithTimeout(ctx, defaultRegisterTimeout)
	defer regCancel()

	var resp proto.RegisterResponse
	select {
	case resp = <-regCh:
	case em := <-errCh:
		if em.Message != "" {
			return nil, fmt.Errorf("中继拒绝注册 (%s): %s", em.Code, em.Message)
		}
		return nil, fmt.Errorf("中继拒绝注册 (%s)", em.Code)
	case <-regCtx.Done():
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, errors.New("已取消注册")
		}
		return nil, errors.New("等待中继分配协助码超时")
	}

	if strings.TrimSpace(resp.Code) == "" {
		return nil, errors.New("中继未返回有效协助码")
	}

	hbCtx, hbCancel := context.WithCancel(context.Background())

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		hbCancel()
		return nil, errors.New("share host closed")
	}
	h.active = true
	h.code = resp.Code
	h.expiresAt = resp.ExpiresAt
	h.codeSticky = resp.CodeSticky
	h.reuseToken = resp.ReuseToken
	h.clientID = clientID
	h.server = strings.TrimSpace(req.Server)
	h.minProto = minProto
	h.hbCancel = hbCancel
	h.mu.Unlock()

	h.lastRxUnix.Store(time.Now().Unix())
	go h.heartbeatLoop(hbCtx)

	out := &RegisterResult{
		Code:       resp.Code,
		ExpiresAt:  resp.ExpiresAt,
		CodeSticky: resp.CodeSticky,
		Server:     strings.TrimSpace(req.Server),
		ClientID:   clientID,
		Version:    shareVer,
	}
	h.emitJSON("registered", out)
	return out, nil
}

func (h *Host) heartbeatLoop(ctx context.Context) {
	period := h.hbPeriod
	if period <= 0 {
		period = defaultHeartbeatPeriod
	}
	t := time.NewTicker(period)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			h.p2pReportMu.Lock()
			p2pAlive := h.currentP2PAlive()
			err := h.msgConn.SendMessage(proto.MsgHeartbeat, &proto.Heartbeat{
				Timestamp: time.Now().Unix(),
				P2PAlive:  &p2pAlive,
			})
			h.p2pReportMu.Unlock()
			if err != nil {
				h.OnTransportClosed("心跳发送失败: " + err.Error())
				return
			}
		}
	}
}

// Feed 由 WebSocket onmessage 投递一条完整文本消息。
func (h *Host) Feed(raw []byte) {
	h.lastRxUnix.Store(time.Now().Unix())
	var msg proto.Message
	if err := json.Unmarshal(raw, &msg); err != nil {
		return
	}

	switch msg.Type {
	case proto.MsgRegisterResponse:
		var resp proto.RegisterResponse
		if proto.DecodePayload(&msg, &resp) == nil {
			h.waitMu.Lock()
			ch := h.regCh
			h.waitMu.Unlock()
			if ch != nil {
				select {
				case ch <- resp:
				default:
				}
			}
		}

	case proto.MsgSessionReady:
		var ready proto.SessionReady
		if proto.DecodePayload(&msg, &ready) == nil {
			h.mu.Lock()
			wasP2P := h.p2pAlive
			h.peerGen++
			gen := h.peerGen
			h.peerJoined = true
			h.sessionID = ready.SessionID
			h.peerHost = ready.PeerHost
			h.peerVersion = ready.PeerVersion
			h.p2pAlive = false
			h.p2pPath = ""
			h.mu.Unlock()
			if wasP2P {
				h.sendP2PFalseIfIdle()
			}
			h.emitJSON("peer_joined", map[string]any{
				"session_id":   ready.SessionID,
				"peer_gen":     gen,
				"peer_host":    ready.PeerHost,
				"peer_version": ready.PeerVersion,
			})
		}

	case proto.MsgToolHello:
		h.handleToolHello(&msg)

	case proto.MsgToolReq, proto.MsgToolCancel, proto.MsgDeskReport:
		h.mu.RLock()
		d := h.daemon
		h.mu.RUnlock()
		if d != nil {
			m := msg
			d.Inject(&m)
		}

	case proto.MsgError:
		var em proto.ErrorMessage
		if proto.DecodePayload(&msg, &em) != nil {
			return
		}
		h.waitMu.Lock()
		ch := h.errCh
		h.waitMu.Unlock()
		if ch != nil {
			select {
			case ch <- em:
			default:
			}
			return
		}
		if em.Code == proto.ErrCodePeerDisconnected {
			h.handlePeerDisconnected(em.Message)
			return
		}
		h.emitJSON("log", map[string]any{
			"level": "warn",
			"text":  fmt.Sprintf("中继提示 (%s): %s", em.Code, em.Message),
		})

	case proto.MsgHeartbeat:
		// 心跳回包：仅刷新 lastRxUnix 即可。
	}
}

func (h *Host) handlePeerDisconnected(reason string) {
	h.mu.Lock()
	d := h.daemon
	wasJoined := h.peerJoined
	wasP2P := h.p2pAlive
	h.peerJoined = false
	h.sessionID = ""
	h.peerHost = ""
	h.peerVersion = ""
	h.protoVersion = ""
	h.p2pAlive = false
	h.p2pPath = ""
	h.mu.Unlock()

	if wasP2P {
		h.sendP2PFalseIfIdle()
	}

	// 取消旧协助端的全部在途工具/推流，等待下一个协助端重新握手。
	h.cancelCategory("webrtc")
	if d != nil {
		d.RotateSession(proto.Session{})
	}
	if wasJoined {
		if strings.TrimSpace(reason) == "" {
			reason = "协助端已断开连接"
		}
		h.emitJSON("peer_left", map[string]any{"reason": reason})
	}
}

func (h *Host) handleToolHello(msg *proto.Message) {
	var hello proto.Hello
	if err := proto.DecodePayload(msg, &hello); err != nil {
		h.emitJSON("log", map[string]any{"level": "warn", "text": "收到无效工具握手帧: " + err.Error()})
		return
	}

	h.mu.RLock()
	code := h.code
	minProto := h.minProto
	h.mu.RUnlock()
	if code == "" {
		return
	}

	ver, err := proto.NegotiateToolVersion(hello.Version, hello.Versions, minProto, proto.SideShare, proto.SideHelp)
	if err != nil {
		errText := err.Error()
		var incompat *proto.IncompatibleVersionError
		if errors.As(err, &incompat) {
			errText = incompat.Message()
		}
		ack := proto.HelloAck{
			Version:  proto.ToolProtocolVersion,
			Versions: proto.SupportedVersionsDownTo(minProto),
			Accept:   false,
			ErrorMsg: errText,
		}
		_ = h.msgConn.SendMessage(proto.MsgToolHelloAck, &ack)
		h.emitJSON("log", map[string]any{"level": "warn", "text": "拒绝不兼容的工具握手: " + errText})
		return
	}

	ack := proto.HelloAck{
		Version:      ver,
		Versions:     proto.SupportedVersionsDownTo(minProto),
		Capabilities: webShareCapabilities(),
		NonceB64:     proto.NewNonceB64(),
		Accept:       true,
	}
	sess := proto.Session{
		Key:          proto.DeriveSessionKey(code, ack.NonceB64, hello.NonceB64, ver),
		Version:      ver,
		StreamLanes:  false, // 单路 WebSocket 不启用双 lane，且与 webShareCapabilities 不声明 CapStreamLanes 保持对称
		DeskCursor:   false,
		DeskDatagram: false,
	}

	// 先创建/轮换 daemon 再发送 HelloAck，避免对端收到 Ack 后紧随其后的首条 MsgToolReq
	// 在 daemon 尚未就绪或仍持旧密钥时到达而被丢弃/解密失败。
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.protoVersion = ver
	if h.daemon == nil {
		reg := h.buildRegistry()
		d := agent.NewDaemon(reg, h.msgConn, sess)
		d.OnActivity = func(line string) {
			h.emitJSON("audit", map[string]any{
				"time":   time.Now().Format("15:04:05"),
				"detail": line,
			})
		}
		d.OnDesktopUse = func(tool string) {
			h.emitJSON("desktop_notice", map[string]any{
				"tool": tool,
				"time": time.Now().Format("15:04:05"),
			})
		}
		dctx, dcancel := context.WithCancel(context.Background())
		h.daemon = d
		h.daemonCancel = dcancel
		go d.RunLoop(dctx)
	} else {
		h.daemon.RotateSession(sess)
	}
	h.mu.Unlock()

	if err := h.msgConn.SendMessage(proto.MsgToolHelloAck, &ack); err != nil {
		h.emitJSON("log", map[string]any{"level": "error", "text": "发送握手应答失败: " + err.Error()})
		return
	}

	h.emitJSON("log", map[string]any{
		"level": "info",
		"text":  fmt.Sprintf("已建立加密工具通道（协议 v%s）", ver),
	})
}

// OnTransportClosed 底层 WebSocket 断开时调用。
func (h *Host) OnTransportClosed(reason string) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	wasActive := h.active
	h.active = false
	h.peerJoined = false
	h.p2pAlive = false
	h.p2pPath = ""
	hbCancel := h.hbCancel
	h.hbCancel = nil
	daemonCancel := h.daemonCancel
	h.daemonCancel = nil
	d := h.daemon
	h.daemon = nil
	h.mu.Unlock()

	if hbCancel != nil {
		hbCancel()
	}
	if daemonCancel != nil {
		daemonCancel()
	}
	if d != nil {
		d.RotateSession(proto.Session{})
	}
	h.cancelCategory("webrtc")
	h.waitMu.Lock()
	errCh := h.errCh
	h.waitMu.Unlock()
	if errCh != nil {
		msg := strings.TrimSpace(reason)
		if msg == "" {
			msg = "与中继服务器的 WebSocket 连接已断开"
		}
		select {
		case errCh <- proto.ErrorMessage{Code: "TRANSPORT_CLOSED", Message: msg}:
		default:
		}
	}

	if wasActive {
		if strings.TrimSpace(reason) == "" {
			reason = "与中继服务器的连接已断开"
		}
		h.emitJSON("stopped", map[string]any{"reason": reason})
	}
}

// Stop 主动停止共享会话并关闭底层传输。
func (h *Host) Stop() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	h.active = false
	h.peerJoined = false
	h.p2pAlive = false
	h.p2pPath = ""
	hbCancel := h.hbCancel
	h.hbCancel = nil
	daemonCancel := h.daemonCancel
	h.daemonCancel = nil
	d := h.daemon
	h.daemon = nil
	h.mu.Unlock()

	if hbCancel != nil {
		hbCancel()
	}
	if daemonCancel != nil {
		daemonCancel()
	}
	if d != nil {
		d.RotateSession(proto.Session{})
	}
	h.cancelCategory("webrtc")
	h.waitMu.Lock()
	errCh := h.errCh
	h.waitMu.Unlock()
	if errCh != nil {
		select {
		case errCh <- proto.ErrorMessage{Code: "STOPPED", Message: "已手动停止共享"}:
		default:
		}
	}
	if h.tr != nil {
		_ = h.tr.Close()
	}
	h.emitJSON("stopped", map[string]any{"reason": "已手动停止共享"})
}

func webShareCapabilities() []string {
	return []string{
		"screen_capture",
		"desktop_stream",
		"webrtc_signal",
		"list_dir",
		"stat",
		"glob",
		"read_file",
		"write_file",
		"tail_log",
		"grep",
		"file_md5",
	}
}

type policyTool struct {
	name string
	run  func(ctx context.Context, args json.RawMessage, sink agent.StreamSink) (json.RawMessage, error)
}

func (t *policyTool) Name() string { return t.name }
func (t *policyTool) Run(ctx context.Context, args json.RawMessage, sink agent.StreamSink) (json.RawMessage, error) {
	return t.run(ctx, args, sink)
}

func (h *Host) buildRegistry() *agent.Registry {
	reg := agent.NewRegistry()

	// 1. 屏幕共享工具（受 ScreenEnabled 门控；登记 trackCall 后二次复检消除 TOCTOU）
	for _, name := range []string{"screen_capture", "desktop_stream"} {
		toolName := name
		reg.Register(&policyTool{
			name: toolName,
			run: func(ctx context.Context, args json.RawMessage, sink agent.StreamSink) (json.RawMessage, error) {
				if h.invoker == nil {
					return nil, errors.New("desktop_unsupported: 浏览器共享桥接未就绪")
				}
				cctx, done := h.trackCall("screen", ctx)
				defer done()
				if !h.Policy().ScreenEnabled {
					return nil, errors.New("desktop_disabled: 浏览器共享端尚未开启屏幕或摄像头共享")
				}
				return h.invoker.Invoke(cctx, toolName, args, sink)
			},
		})
	}

	// 2. 只读文件工具（受 FilesEnabled 门控；登记 trackCall 后二次复检消除 TOCTOU）
	for _, name := range []string{"list_dir", "stat", "glob", "read_file", "tail_log", "grep", "file_md5"} {
		toolName := name
		reg.Register(&policyTool{
			name: toolName,
			run: func(ctx context.Context, args json.RawMessage, sink agent.StreamSink) (json.RawMessage, error) {
				if h.invoker == nil {
					return nil, errors.New("internal_error: 浏览器文件桥接未就绪")
				}
				cctx, done := h.trackCall("files", ctx)
				defer done()
				if !h.Policy().FilesEnabled {
					return nil, errors.New("permission denied: 浏览器共享端尚未授权文件或目录")
				}
				return h.invoker.Invoke(cctx, toolName, args, sink)
			},
		})
	}

	// 3. 写入文件工具（同时受 FilesEnabled 与 AllowWrite 门控，默认只读；独立 write 分类便于撤销写入时立刻取消）
	reg.Register(&policyTool{
		name: "write_file",
		run: func(ctx context.Context, args json.RawMessage, sink agent.StreamSink) (json.RawMessage, error) {
			if h.invoker == nil {
				return nil, errors.New("internal_error: 浏览器文件桥接未就绪")
			}
			cctx, done := h.trackCall("write", ctx)
			defer done()
			p := h.Policy()
			if !p.FilesEnabled {
				return nil, errors.New("permission denied: 浏览器共享端尚未授权文件或目录")
			}
			if !p.AllowWrite {
				return nil, errors.New("permission denied: 浏览器共享端当前为只读模式，未开启允许写入")
			}
			return h.invoker.Invoke(cctx, "write_file", args, sink)
		},
	})

	// 4. 浏览器沙箱不可用的 OS 级工具：返回明确且结构化的错误码，便于 help 端友好提示。
	reg.Register(&policyTool{
		name: "input",
		run: func(context.Context, json.RawMessage, agent.StreamSink) (json.RawMessage, error) {
			return nil, errors.New("desktop_unsupported: 纯浏览器共享端仅支持查看屏幕，不支持远程键鼠操控")
		},
	})
	for _, name := range []string{"list_windows", "focus_window"} {
		toolName := name
		reg.Register(&policyTool{
			name: toolName,
			run: func(context.Context, json.RawMessage, agent.StreamSink) (json.RawMessage, error) {
				return nil, errors.New("window_unsupported: 纯浏览器共享端不支持系统窗口枚举与聚焦")
			},
		})
	}
	for _, name := range []string{"exec", "pty_open", "pty_write", "pty_resize", "pty_close", "process_list", "process_kill"} {
		toolName := name
		reg.Register(&policyTool{
			name: toolName,
			run: func(context.Context, json.RawMessage, agent.StreamSink) (json.RawMessage, error) {
				return nil, errors.New("exec_denied: 纯浏览器沙箱不支持执行本机命令或进程管理，请使用本地客户端")
			},
		})
	}

	// 5. WebRTC P2P 局域网直连信令（经已建立的 E2EE 工具通道交换 SDP/ICE，无需中继改动）
	reg.Register(&policyTool{
		name: "webrtc_signal",
		run: func(ctx context.Context, args json.RawMessage, sink agent.StreamSink) (json.RawMessage, error) {
			if h.invoker == nil {
				return nil, errors.New("webrtc_unsupported: 浏览器共享桥接未就绪")
			}
			if len(args) > 64*1024 {
				return nil, errors.New("invalid_args: webrtc_signal payload too large")
			}
			// 单次持锁内取消旧在途信令并登记新调用，避免并发 Offer 交错覆盖
			cctx, done := h.replaceCategoryCall("webrtc", ctx)
			defer done()
			return h.invoker.Invoke(cctx, "webrtc_signal", args, sink)
		},
	})

	return reg
}

func randomClientID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "webshare-" + hex.EncodeToString(b[:8])
}

func sanitizeHost(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "webshare@browser"
	}
	if len(s) > 120 {
		s = s[:120]
	}
	return s
}
