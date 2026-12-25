// Package webclient 实现纯传输无关的 remote-assist 协助端（help）协议内核：
// 零 net / os / cgo 依赖，既可被 cmd/webwasm 编译进浏览器 WebAssembly（底层走 WebSocket），
// 也可在标准 Go 环境中直接进行单元测试与端到端联调。
package webclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/remote-assist/tool/internal/mcp"
	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/version"
)

const (
	defaultJoinTimeout      = 15 * time.Second
	defaultHandshakeTimeout = 15 * time.Second
	defaultHeartbeatPeriod  = 25 * time.Second
	defaultProbeTimeout     = 8 * time.Second
)

// Transport 抽象一条到 relay 的消息传输通道（浏览器侧为 WebSocket，测试侧可为内存管道）。
type Transport interface {
	SendText(msg string) error
	Close() error
}

// EventHandler 接收连接生命周期事件（语义与 gui.Server 的 SSE 事件对齐）。
type EventHandler func(event, data string)

// ConnectRequest 发起一次浏览器应急连接的参数。
type ConnectRequest struct {
	Code        string `json:"code"`
	Server      string `json:"server,omitempty"`
	Host        string `json:"host,omitempty"`
	NoAuth      bool   `json:"no_auth,omitempty"`
	MinProto    string `json:"min_proto,omitempty"`
	AllowLegacy bool   `json:"allow_legacy,omitempty"`
}

// ConnectResult 连接成功后的会话元数据（字段与 gui.Server /api/connect 保持兼容）。
type ConnectResult struct {
	Connected    bool   `json:"connected"`
	SessionID    string `json:"session_id"`
	Server       string `json:"server"`
	PeerHost     string `json:"peer_host"`
	PeerVersion  string `json:"peer_version"`
	HelpVersion  string `json:"help_version"`
	ProtoVersion    string `json:"proto_version"`
	Datagram        bool   `json:"datagram"`
	DesktopReadOnly bool   `json:"desktop_readonly,omitempty"`
	P2P             bool   `json:"p2p"`
	P2PPath      string `json:"p2p_path"`
	Warning      string `json:"warning,omitempty"`
	Fallback     bool   `json:"fallback,omitempty"`
}

// ConnectError 带结构化错误码的连接失败（前端据此渲染准确提示与旧版确认弹窗）。
type ConnectError struct {
	Code         string `json:"code"`
	Reason       string `json:"reason"`
	Detail       string `json:"error"`
	NeedsConfirm bool   `json:"needs_confirm,omitempty"`
}

func (e *ConnectError) Error() string {
	if e.Detail != "" {
		return e.Detail
	}
	return e.Reason
}

// StatusSnapshot 对齐 /api/status 返回结构。
type StatusSnapshot struct {
	OK               bool   `json:"ok"`
	Connected        bool   `json:"connected"`
	Server           string `json:"server"`
	DefaultServer    string `json:"default_server"`
	SessionID        string `json:"session_id"`
	PeerHost         string `json:"peer_host"`
	PeerVersion      string `json:"peer_version"`
	HelpVersion      string `json:"help_version"`
	CLIVersion       string `json:"cli_version"`
	WebUIVersion     string `json:"webui_version"`
	P2P              bool   `json:"p2p"`
	P2PPath          string `json:"p2p_path"`
	ProtoVersion     string `json:"proto_version"`
	Datagram         bool   `json:"datagram"`
	DesktopReadOnly  bool   `json:"desktop_readonly,omitempty"`
	Mode             string `json:"mode"`
	ConnectedSeconds int64  `json:"connected_seconds,omitempty"`
	LatencyMs        *int64 `json:"latency_ms,omitempty"`
	LatencyError     string `json:"latency_error,omitempty"`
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

// Client 管理单条浏览器 WASM 到 relay 的协助端会话。
type Client struct {
	tr      Transport
	msgConn *transportMsgConn
	onEvent EventHandler

	mu          sync.RWMutex
	connected   bool
	closed      bool
	bridge      *mcp.Bridge
	sessionID   string
	server      string
	peerHost        string
	peerVersion     string
	protoVer        string
	desktopReadOnly bool
	connectedAt     time.Time
	hbCancel    context.CancelFunc

	// 握手阶段同步接收通道（连接建立后置 nil）
	waitMu sync.Mutex
	joinCh chan proto.JoinResponse
	ackCh  chan proto.HelloAck
	errCh  chan proto.ErrorMessage

	lastRxUnix atomic.Int64
	hbPeriod   time.Duration
}

// New 创建客户端实例；tr 必须是已打开的到 relay 的 WebSocket 传输。
func New(tr Transport, onEvent EventHandler) *Client {
	return &Client{
		tr:       tr,
		msgConn:  &transportMsgConn{tr: tr},
		onEvent:  onEvent,
		hbPeriod: defaultHeartbeatPeriod,
	}
}

func (c *Client) emit(event, data string) {
	if c.onEvent != nil {
		c.onEvent(event, data)
	}
}

// Connect 在已建连的 Transport 上执行 Join → ToolHello/HelloAck → AEAD Session → Bridge 就绪。
func (c *Client) Connect(ctx context.Context, req ConnectRequest) (*ConnectResult, error) {
	c.mu.RLock()
	alreadyClosed := c.closed
	c.mu.RUnlock()
	if alreadyClosed {
		return nil, &ConnectError{Code: "canceled", Reason: "连接已关闭", Detail: "client closed"}
	}

	code := strings.TrimSpace(req.Code)
	if req.NoAuth {
		code = proto.NoAuthCode
	} else {
		code = normalizeCode(code)
	}
	if code == "" {
		return nil, &ConnectError{Code: "bad_code", Reason: "请输入协助码", Detail: "missing assist code"}
	}
	minProto := strings.TrimSpace(req.MinProto)
	if req.AllowLegacy {
		minProto = proto.ToolProtocolVersionV1
	}
	normalizedMin, err := proto.NormalizeMinProto(minProto)
	if err != nil {
		return nil, &ConnectError{Code: "other", Reason: "协议版本参数无效", Detail: err.Error()}
	}

	joinCh := make(chan proto.JoinResponse, 1)
	ackCh := make(chan proto.HelloAck, 4)
	errCh := make(chan proto.ErrorMessage, 4)
	c.waitMu.Lock()
	c.joinCh = joinCh
	c.ackCh = ackCh
	c.errCh = errCh
	c.waitMu.Unlock()
	defer func() {
		c.waitMu.Lock()
		c.joinCh = nil
		c.ackCh = nil
		c.errCh = nil
		c.waitMu.Unlock()
	}()

	// 安装等待通道后二次检查 closed，消除与并发 Disconnect/OnTransportClosed 的 TOCTOU 窗口。
	c.mu.RLock()
	closedAfterInstall := c.closed
	c.mu.RUnlock()
	if closedAfterInstall {
		return nil, &ConnectError{Code: "canceled", Reason: "连接已关闭", Detail: "client closed"}
	}

	helpVer := version.Info() + "-wasm"
	joinReq := proto.JoinRequest{
		Code:                  code,
		Version:               helpVer,
		Host:                  sanitizeClientHost(req.Host),
		SupportsUpdateNotice:  true,
		SupportsCanonicalCode: true,
	}
	if err := c.msgConn.SendMessage(proto.MsgJoinRequest, &joinReq); err != nil {
		return nil, &ConnectError{Code: "unreachable", Reason: "发送加入请求失败", Detail: err.Error()}
	}

	joinCtx, joinCancel := context.WithTimeout(ctx, defaultJoinTimeout)
	defer joinCancel()

	var joinResp proto.JoinResponse
	select {
	case joinResp = <-joinCh:
	case em := <-errCh:
		return nil, classifyRelayError(em.Code, em.Message)
	case <-joinCtx.Done():
		if errors.Is(ctx.Err(), context.Canceled) {
			return nil, &ConnectError{Code: "canceled", Reason: "已取消", Detail: "canceled"}
		}
		return nil, &ConnectError{Code: "timeout", Reason: "等待中继响应超时", Detail: "join timeout"}
	}

	if !joinResp.Success {
		return nil, classifyJoinFailure(joinResp.Error)
	}
	if returned := strings.TrimSpace(joinResp.Code); returned != "" && returned != code {
		if req.NoAuth {
			code = returned
		} else {
			if !strings.EqualFold(returned, code) {
				return nil, &ConnectError{
					Code:   "other",
					Reason: "中继返回的规范协助码与输入不一致，已拒绝建立加密会话",
					Detail: "relay returned mismatched canonical code",
				}
			}
			code = returned
		}
	}

	// 工具通道握手：声明支持独立光标帧 RATC 与光标缓存，显式不声明 CapDeskDatagram（WSS 可靠流）。
	frontendCaps := []string{proto.CapDeskCursor, proto.CapDeskCursorCache}
	sess, err := c.handshakeTool(ctx, code, normalizedMin, frontendCaps, ackCh, errCh)
	if err != nil {
		var ce *ConnectError
		if errors.As(err, &ce) {
			return nil, ce
		}
		return nil, &ConnectError{Code: "other", Reason: "工具通道握手失败", Detail: err.Error()}
	}

	bridge := mcp.NewBridge(c.msgConn, sess)
	hbCtx, hbCancel := context.WithCancel(context.Background())

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		hbCancel()
		bridge.Disconnect(errors.New("client closed"))
		return nil, &ConnectError{Code: "canceled", Reason: "连接已关闭", Detail: "client closed"}
	}
	c.bridge = bridge
	c.connected = true
	c.sessionID = joinResp.SessionID
	c.server = req.Server
	c.peerHost = joinResp.PeerHost
	c.peerVersion = joinResp.PeerVersion
	c.protoVer = sess.Version
	c.desktopReadOnly = sess.PeerInputDisabled
	c.connectedAt = time.Now()
	c.hbCancel = hbCancel
	c.mu.Unlock()

	c.lastRxUnix.Store(time.Now().Unix())
	go c.heartbeatLoop(hbCtx)

	res := &ConnectResult{
		Connected:    true,
		SessionID:    joinResp.SessionID,
		Server:       req.Server,
		PeerHost:     joinResp.PeerHost,
		PeerVersion:  joinResp.PeerVersion,
		HelpVersion:  helpVer,
		ProtoVersion:    sess.Version,
		Datagram:        false,
		DesktopReadOnly: sess.PeerInputDisabled,
		P2P:             false,
		P2PPath:      "",
		Fallback:     sess.Version == proto.ToolProtocolVersionV1 && req.AllowLegacy,
	}
	if sess.Version == proto.ToolProtocolVersionV1 {
		res.Warning = "工具通道已降级到 v1 兼容模式（对端为旧版本）：AAD 绑定、强制密文参数、抗重放均已关闭，仅应在可信网络中使用"
	}
	c.emit("connected", "1")
	return res, nil
}

func (c *Client) handshakeTool(
	ctx context.Context,
	code, minProto string,
	frontendCaps []string,
	ackCh <-chan proto.HelloAck,
	errCh <-chan proto.ErrorMessage,
) (proto.Session, error) {
	hello := proto.WithRelayDatagram(proto.NewHello(minProto, frontendCaps...), false)
	ack, err := c.sendHelloAwaitAck(ctx, hello, ackCh, errCh)
	if err != nil {
		return proto.Session{}, err
	}
	if proto.ShouldRetryWithFallbackAnchor(ack, minProto) {
		for _, anchor := range proto.FallbackAnchorVersions(minProto) {
			hello = proto.WithRelayDatagram(proto.NewAnchorHello(anchor, minProto, frontendCaps...), false)
			ack, err = c.sendHelloAwaitAck(ctx, hello, ackCh, errCh)
			if err != nil {
				return proto.Session{}, err
			}
			if ack.Accept || !proto.ShouldRetryWithFallbackAnchor(ack, minProto) {
				break
			}
		}
	}

	ver, err := proto.InterpretHelloAck(ack, minProto, proto.SideHelp, proto.SideShare)
	if err != nil {
		var incompat *proto.IncompatibleVersionError
		if errors.As(err, &incompat) {
			needsConfirm := incompat.Got == proto.ToolProtocolVersionV1 && incompat.Want != proto.ToolProtocolVersionV1
			return proto.Session{}, &ConnectError{
				Code:         "peer_legacy",
				Reason:       "对端协议版本过旧（v1）",
				Detail:       incompat.LocalHint(),
				NeedsConfirm: needsConfirm,
			}
		}
		return proto.Session{}, err
	}

	return proto.Session{
		Key:               proto.DeriveSessionKey(code, ack.NonceB64, hello.NonceB64, ver),
		Version:           ver,
		StreamLanes:       proto.HasCapability(ack.Capabilities, proto.CapStreamLanes),
		DeskCursor:        proto.HasCapability(ack.Capabilities, proto.CapDeskCursor),
		DeskDatagram:      false,
		PeerInputDisabled: len(ack.Capabilities) > 0 && !proto.HasCapability(ack.Capabilities, "input"),
	}, nil
}

func (c *Client) sendHelloAwaitAck(
	ctx context.Context,
	hello proto.Hello,
	ackCh <-chan proto.HelloAck,
	errCh <-chan proto.ErrorMessage,
) (proto.HelloAck, error) {
	if err := c.msgConn.SendMessage(proto.MsgToolHello, &hello); err != nil {
		return proto.HelloAck{}, err
	}
	waitCtx, cancel := context.WithTimeout(ctx, defaultHandshakeTimeout)
	defer cancel()
	select {
	case ack := <-ackCh:
		return ack, nil
	case em := <-errCh:
		return proto.HelloAck{}, classifyRelayError(em.Code, em.Message)
	case <-waitCtx.Done():
		if errors.Is(ctx.Err(), context.Canceled) {
			return proto.HelloAck{}, &ConnectError{Code: "canceled", Reason: "已取消", Detail: "canceled"}
		}
		return proto.HelloAck{}, &ConnectError{Code: "timeout", Reason: "工具通道握手超时", Detail: "tool handshake timeout"}
	}
}

func (c *Client) heartbeatLoop(ctx context.Context) {
	period := c.hbPeriod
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
			if err := c.msgConn.SendMessage(proto.MsgHeartbeat, &proto.Heartbeat{
				Timestamp: time.Now().Unix(),
			}); err != nil {
				return
			}
		}
	}
}

// Feed 处理从 WebSocket 收到的单条 JSON 文本帧。
func (c *Client) Feed(raw []byte) {
	if len(raw) == 0 {
		return
	}
	c.lastRxUnix.Store(time.Now().Unix())

	var msg proto.Message
	if err := json.Unmarshal(raw, &msg); err != nil {
		return
	}

	switch msg.Type {
	case proto.MsgJoinResponse:
		var jr proto.JoinResponse
		if proto.DecodePayload(&msg, &jr) == nil {
			c.waitMu.Lock()
			ch := c.joinCh
			c.waitMu.Unlock()
			if ch != nil {
				select {
				case ch <- jr:
				default:
				}
			}
		}
		return

	case proto.MsgToolHelloAck:
		var ack proto.HelloAck
		if proto.DecodePayload(&msg, &ack) == nil {
			c.waitMu.Lock()
			ch := c.ackCh
			c.waitMu.Unlock()
			if ch != nil {
				select {
				case ch <- ack:
				default:
				}
				return
			}
		}

	case proto.MsgHeartbeat, proto.MsgPeerAddrReady, proto.MsgSessionReady:
		// 心跳回包 / 忽略 P2P 寻址通知（浏览器应急模式走 WSS 单路中继）
		return

	case proto.MsgError:
		var em proto.ErrorMessage
		if proto.DecodePayload(&msg, &em) == nil {
			c.waitMu.Lock()
			ch := c.errCh
			c.waitMu.Unlock()
			if ch != nil {
				select {
				case ch <- em:
				default:
				}
				return
			}
			if em.Code == proto.ErrCodePeerDisconnected || em.Code == proto.ErrCodePeerReconnected {
				reason := "被协助端已断开连接"
				if em.Code == proto.ErrCodePeerReconnected {
					reason = "被协助端连接已更新（重启或热升级）"
				}
				c.handleDrop("peer_gone", reason, "请确认对方程序仍在运行后重新连接", fmt.Errorf("peer_gone: %s", reason))
				return
			}
		}
		return
	}

	c.mu.RLock()
	bridge := c.bridge
	c.mu.RUnlock()
	if bridge != nil {
		bridge.HandleInbound(&msg)
	}
}

// OnTransportClosed 底层 WebSocket 断开时调用。
func (c *Client) OnTransportClosed(reason string) {
	if reason == "" {
		reason = "WebSocket 隧道已断开"
	}
	c.handleDrop("tunnel_lost", "中继隧道已断开", reason, fmt.Errorf("tunnel_lost: %s", reason))
}

func (c *Client) handleDrop(code, text, hint string, err error) {
	c.mu.Lock()
	c.closed = true
	wasConnected := c.connected
	c.connected = false
	bridge := c.bridge
	c.bridge = nil
	hbCancel := c.hbCancel
	c.hbCancel = nil
	c.mu.Unlock()

	if hbCancel != nil {
		hbCancel()
	}
	if bridge != nil {
		bridge.Disconnect(err)
	}
	_ = c.tr.Close()

	c.waitMu.Lock()
	if c.errCh != nil {
		select {
		case c.errCh <- proto.ErrorMessage{Code: code, Message: text}:
		default:
		}
	}
	c.waitMu.Unlock()

	if wasConnected {
		payload, _ := json.Marshal(map[string]string{
			"reason": code,
			"text":   text,
			"hint":   hint,
		})
		c.emit("lost", string(payload))
		c.emit("disconnected", "1")
	}
}

// Disconnect 主动断开当前会话并关闭底层传输。
func (c *Client) Disconnect() {
	c.mu.Lock()
	c.closed = true
	wasConnected := c.connected
	c.connected = false
	bridge := c.bridge
	c.bridge = nil
	hbCancel := c.hbCancel
	c.hbCancel = nil
	c.mu.Unlock()

	if hbCancel != nil {
		hbCancel()
	}
	if bridge != nil {
		bridge.Disconnect(errors.New("not_connected: 用户主动断开"))
	}
	c.waitMu.Lock()
	if c.errCh != nil {
		select {
		case c.errCh <- proto.ErrorMessage{Code: "canceled", Message: "用户主动断开"}:
		default:
		}
	}
	c.waitMu.Unlock()
	_ = c.tr.Close()
	if wasConnected {
		c.emit("disconnected", "1")
	}
}

// CallTool 执行一次普通远端工具调用。
func (c *Client) CallTool(ctx context.Context, tool string, args json.RawMessage) (json.RawMessage, error) {
	c.mu.RLock()
	bridge := c.bridge
	connected := c.connected
	c.mu.RUnlock()
	if !connected || bridge == nil {
		return nil, errors.New("not_connected: 未连接对端，请先连接")
	}
	return bridge.CallTool(ctx, tool, args)
}

// CallToolStream 执行一次流式远端工具调用（desktop_stream / exec / pty_open 等）。
func (c *Client) CallToolStream(
	ctx context.Context,
	tool string,
	args json.RawMessage,
	onChunk func(stream string, data []byte),
) (json.RawMessage, error) {
	c.mu.RLock()
	bridge := c.bridge
	connected := c.connected
	c.mu.RUnlock()
	if !connected || bridge == nil {
		return nil, errors.New("not_connected: 未连接对端，请先连接")
	}
	return bridge.CallToolStream(ctx, tool, args, onChunk)
}

// Status 返回当前会话状态；probe=true 时执行一次轻量 stat "." 探测 RTT。
func (c *Client) Status(ctx context.Context, probe bool) StatusSnapshot {
	c.mu.RLock()
	snap := StatusSnapshot{
		OK:           c.connected,
		Connected:    c.connected,
		Server:       c.server,
		SessionID:    c.sessionID,
		PeerHost:     c.peerHost,
		PeerVersion:  c.peerVersion,
		HelpVersion:  version.Info() + "-wasm",
		CLIVersion:   version.Info() + "-wasm",
		WebUIVersion: version.Info() + "-web",
		P2P:          false,
		P2PPath:      "",
		ProtoVersion:    c.protoVer,
		Datagram:        false,
		DesktopReadOnly: c.desktopReadOnly,
		Mode:            "web-wasm",
	}
	if c.connected && !c.connectedAt.IsZero() {
		snap.ConnectedSeconds = int64(time.Since(c.connectedAt).Seconds())
	}
	bridge := c.bridge
	c.mu.RUnlock()

	if !probe || !snap.Connected || bridge == nil {
		return snap
	}
	pctx, cancel := context.WithTimeout(ctx, defaultProbeTimeout)
	defer cancel()
	t0 := time.Now()
	_, err := bridge.CallTool(pctx, "stat", json.RawMessage(`{"path":"."}`))
	if err != nil && pctx.Err() == nil && strings.Contains(err.Error(), "path_outside_root") {
		err = nil
	}
	if err != nil && pctx.Err() == nil {
		_, err = bridge.CallTool(pctx, "process_list", json.RawMessage(`{"max_count":1}`))
	}
	if err == nil {
		ms := time.Since(t0).Milliseconds()
		if ms < 1 {
			ms = 1
		}
		snap.LatencyMs = &ms
	} else {
		snap.LatencyError = err.Error()
	}
	return snap
}

func normalizeCode(code string) string {
	return strings.Map(func(r rune) rune {
		if r == '-' || r == ' ' || r == '_' {
			return -1
		}
		return r
	}, code)
}

func sanitizeClientHost(raw string) string {
	var b strings.Builder
	prevSpace := true
	for _, r := range strings.TrimSpace(raw) {
		if r < 0x20 || r == 0x7f {
			r = ' '
		}
		if r == ' ' || r == '\t' {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		b.WriteRune(r)
		prevSpace = false
		if b.Len() >= 128 {
			break
		}
	}
	s := strings.TrimSpace(b.String())
	if s == "" {
		return "web-browser"
	}
	return s
}

func classifyJoinFailure(msg string) *ConnectError {
	low := strings.ToLower(msg)
	switch {
	case strings.Contains(low, "already") || strings.Contains(low, "occupied") || strings.Contains(msg, "已有"):
		return &ConnectError{Code: "already_connected", Reason: "该协助码已被其他协助端连接", Detail: msg}
	case strings.Contains(low, "invalid") || strings.Contains(low, "not found") || strings.Contains(low, "expired") || strings.Contains(msg, "不存在") || strings.Contains(msg, "无效") || strings.Contains(msg, "过期"):
		return &ConnectError{Code: "bad_code", Reason: "协助码无效或已过期", Detail: msg}
	case strings.Contains(low, "rate") || strings.Contains(low, "pause") || strings.Contains(low, "draining") || strings.Contains(low, "disabled"):
		return &ConnectError{Code: "relay_unavailable", Reason: "中继服务暂时不可用或已限流", Detail: msg}
	case strings.Contains(low, "ban") || strings.Contains(low, "block") || strings.Contains(msg, "封禁"):
		return &ConnectError{Code: "blocked", Reason: "当前来源已被中继限制", Detail: msg}
	default:
		if msg == "" {
			msg = "加入会话失败"
		}
		return &ConnectError{Code: "other", Reason: msg, Detail: msg}
	}
}

func classifyRelayError(code, msg string) *ConnectError {
	switch code {
	case "canceled":
		return &ConnectError{Code: "canceled", Reason: "已取消", Detail: msg}
	case proto.ErrCodeNodeDraining, proto.ErrCodeNodeDisabled, "RATE_LIMITED":
		return &ConnectError{Code: "relay_unavailable", Reason: "中继服务暂时不可用", Detail: code + ": " + msg}
	case proto.ErrCodePeerDisconnected, proto.ErrCodePeerReconnected:
		return &ConnectError{Code: "bad_code", Reason: "被协助端已断开连接", Detail: code + ": " + msg}
	default:
		return classifyJoinFailure(msg)
	}
}
