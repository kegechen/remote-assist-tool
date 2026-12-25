// Package androidshare 实现 Android 原生被协助端（share）的 Go 协议宿主：
// 复用 internal/directory（官方签名节点列表自动选优）、internal/client（TCP/TLS + QUIC 自动竞速）、
// internal/proto（E2EE v2/v3）、internal/agent.Daemon 与 internal/agent/tools 原生文件/终端工具，
// 并通过 PlatformCallbacks 桥接 Android 侧 MediaProjection/MediaCodec（H.265/H.264/JPEG）投屏与无障碍触控。
package androidshare

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/remote-assist/tool/internal/adblocal"
	"github.com/remote-assist/tool/internal/agent"
	"github.com/remote-assist/tool/internal/agent/tools"
	"github.com/remote-assist/tool/internal/client"
	"github.com/remote-assist/tool/internal/p2p"
	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/version"
)

const (
	defaultHeartbeatPeriod   = 25 * time.Second
	defaultRegisterTimeout   = 15 * time.Second
	defaultReadIdleTimeout   = 90 * time.Second
	maxDesktopInputEvents    = 200
	maxDesktopTextBytes      = 64 * 1024
	maxScreenCaptureWidth    = 2560
	minScreenCaptureWidth    = 160
	androidRelayMaxFPS       = 30
	keyframeReqMinInterval   = 1200 * time.Millisecond
	pliKeyframeMinInterval   = 800 * time.Millisecond
	abrMinBitrateBps         = 350_000
	abrMaxBitrateBps         = 3_000_000
	abrStallThreshold        = 50 * time.Millisecond
	abrCutCooldown           = 1500 * time.Millisecond
	abrGrowCalmWindow        = 10 * time.Second
)

// Policy 控制 Android 共享端动态开放的能力边界，支持运行期热更新并立即取消在途受限任务。
type Policy struct {
	ScreenEnabled  bool `json:"screen_enabled"`
	ControlEnabled bool `json:"control_enabled"`
	FilesEnabled   bool `json:"files_enabled"`
	AllowWrite     bool `json:"allow_write"`
	ExecEnabled    bool `json:"exec_enabled"`
	AllowPTY       bool `json:"allow_pty"`
}

// Config Android 共享端启动配置。ServerAddr 留空时自动从官方节点列表测速选优。
type Config struct {
	ServerAddr   string `json:"server_addr,omitempty"`
	Transport    string `json:"transport,omitempty"` // auto / tcp / quic
	UseTLS       *bool  `json:"use_tls,omitempty"`
	InsecureSkip *bool  `json:"insecure_skip,omitempty"`
	HostName     string `json:"host_name,omitempty"`
	ClientID     string `json:"client_id,omitempty"`
	DataDir      string `json:"data_dir,omitempty"`
	CacheDir     string `json:"cache_dir,omitempty"`
	FileRoot     string `json:"file_root,omitempty"`
	MinProto     string      `json:"min_proto,omitempty"`
	DisableP2P   bool        `json:"disable_p2p,omitempty"`
	Policy       Policy      `json:"policy"`
	ADB          *ADBManager `json:"-"`
}

// StatusSnapshot 返回给 Android UI 的实时状态快照。
type StatusSnapshot struct {
	Running      bool      `json:"running"`
	State        string    `json:"state"`
	Code         string    `json:"code,omitempty"`
	ExpiresAt    int64     `json:"expires_at,omitempty"`
	CodeSticky   bool      `json:"code_sticky,omitempty"`
	Server       string    `json:"server,omitempty"`
	NodeLabel    string    `json:"node_label,omitempty"`
	Transport    string    `json:"transport,omitempty"`
	P2PDirect    bool      `json:"p2p_direct,omitempty"`
	PeerJoined   bool      `json:"peer_joined"`
	PeerHost     string    `json:"peer_host,omitempty"`
	PeerVersion  string    `json:"peer_version,omitempty"`
	ProtoVersion string    `json:"proto_version,omitempty"`
	Policy       Policy    `json:"policy"`
	ADB          ADBStatus `json:"adb"`
	Version      string    `json:"version"`
}

// ScreenCaptureFrame 表示 Android 侧抓取的一帧 JPEG 截图。
type ScreenCaptureFrame struct {
	JPEG    []byte
	Width   int
	Height  int
	ScreenW int
	ScreenH int
}

// PlatformCallbacks 抽象 Android 宿主层需要实现的平台回调（生产走 JNI，测试走内存桩）。
type PlatformCallbacks interface {
	OnEvent(eventName, dataJSON string)
	OnDesktopStreamControl(active bool, fps, maxWidth, quality int, codec string)
	OnRequestKeyframe()
	OnScreenCapture(maxWidth, quality int) (*ScreenCaptureFrame, error)
	OnDesktopInput(eventsJSON string, screenW, screenH int) (int, error)
}

// VideoBitrateCallbacks 可选扩展回调：支持运行期无缝热调整 Android MediaCodec 目标码率（零重启、无黑屏）。
type VideoBitrateCallbacks interface {
	OnSetVideoBitrate(bitrateBps int)
}

// RelayConn 抽象一条到 Relay 的长连接（默认由 internal/client.Client 实现，单测可注入内存连接）。
type RelayConn interface {
	SendMessage(msgType proto.MessageType, payload interface{}) error
	ReadMessage() (*proto.Message, error)
	SetReadDeadline(t time.Time)
	SendDatagram(data []byte) error
	SupportsDatagram() bool
	StartHeartbeatLoop(interval time.Duration)
	TransportName() string
	ServerAddr() string
	NodeLabel() string
	Close()
}

// Dialer 创建一条新的 RelayConn。
type Dialer func(ctx context.Context, cfg Config) (RelayConn, error)

type clientRelayConn struct {
	c         *client.Client
	transport string
	addr      string
	label     string
}

func (r *clientRelayConn) SendMessage(msgType proto.MessageType, payload interface{}) error {
	return r.c.SendMessage(msgType, payload)
}

func (r *clientRelayConn) ReadMessage() (*proto.Message, error) {
	return r.c.ReadMessage()
}

func (r *clientRelayConn) SetReadDeadline(t time.Time) {
	r.c.SetReadDeadline(t)
}

func (r *clientRelayConn) SendDatagram(data []byte) error {
	return r.c.SendDatagram(data)
}

func (r *clientRelayConn) SupportsDatagram() bool {
	return r.c.SupportsDatagram()
}

func (r *clientRelayConn) StartHeartbeatLoop(interval time.Duration) {
	r.c.StartHeartbeatLoop(interval)
}

func (r *clientRelayConn) TransportName() string { return r.transport }
func (r *clientRelayConn) ServerAddr() string    { return r.addr }
func (r *clientRelayConn) NodeLabel() string     { return r.label }
func (r *clientRelayConn) Close()                { r.c.Close() }

func defaultDialer(ctx context.Context, cfg Config) (RelayConn, error) {
	explicit := strings.TrimSpace(cfg.ServerAddr)
	if explicit != "" && !isLegacyWSRelayHost(explicit) {
		return dialSingleRelay(ctx, cfg, explicit, explicit)
	}
	cands := loadDirectoryCandidates(ctx, cfg.DataDir)
	return raceDialCandidates(ctx, cfg, cands)
}

type desktopFrameItem struct {
	codec   uint8
	flags   uint8
	canvasW uint16
	canvasH uint16
	screenW uint16
	screenH uint16
	payload []byte
}

type activeDesktopStream struct {
	gen    uint64
	ch     chan desktopFrameItem
	cancel context.CancelFunc

	mu               sync.Mutex
	awaitingKeyframe bool
	lastKeyReqAt     time.Time
	droppedFrames    atomic.Uint64
	congestionDrops  atomic.Uint64
}

type trackedCall struct {
	category string
	cancel   context.CancelFunc
}

// Host 管理 Android 共享端的完整连接生命周期、权限热更新与工具调度。
type Host struct {
	cfg    Config
	cb     PlatformCallbacks
	dialer Dialer

	mu           sync.Mutex
	running      bool
	state        string
	cancel       context.CancelFunc
	doneCh       chan struct{}
	conn         RelayConn
	daemon       *agent.Daemon
	daemonCancel context.CancelFunc
	daemonSess   proto.Session
	code         string
	reuseToken   string
	expiresAt    int64
	codeSticky   bool
	server       string
	nodeLabel    string
	transport    string
	clientID     string
	stunServers  []string
	peerJoined   bool
	peerHost     string
	peerVersion  string
	protoVersion string
	relayDgram   bool

	p2pMu          sync.Mutex
	p2pEpoch       uint64
	p2pMgr         *p2p.P2PManager
	p2pTunnel      *p2p.UDPTunnel
	p2pSwappedConn *client.P2PConn
	p2pPending     *proto.PeerAddrReady
	p2pDone        chan struct{}
	p2pDirect      atomic.Bool

	policyMu sync.RWMutex
	policy   Policy

	screenMu sync.RWMutex
	screenW  int
	screenH  int

	callsMu     sync.Mutex
	nextCallSeq uint64
	activeCalls map[uint64]trackedCall

	streamMu     sync.Mutex
	streamCtrlMu sync.Mutex // 串行化 OnDesktopStreamControl(true/false) 回调，防止代次乱序
	streamSeq    atomic.Uint64
	streamGenSeq uint64
	activeStream *activeDesktopStream

	adb        *ADBManager
	adbPtrMu   sync.Mutex
	adbHasDown bool
	adbDownX   int
	adbDownY   int
	adbDownAt  time.Time
}

// NewHost 创建 Android 共享宿主实例。dialer 传 nil 时使用默认自动选节点拨号器。
func NewHost(cfg Config, cb PlatformCallbacks, dialer Dialer) *Host {
	cfg.ServerAddr = strings.TrimSpace(cfg.ServerAddr)
	if isLegacyWSRelayHost(cfg.ServerAddr) {
		// 兼容旧配置残留的 WebSocket 反代地址，自动切回官方节点自动选优模式
		cfg.ServerAddr = ""
	}
	if strings.TrimSpace(cfg.HostName) == "" {
		cfg.HostName = "android@Device"
	}
	if strings.TrimSpace(cfg.FileRoot) == "" {
		cfg.FileRoot = "/storage/emulated/0"
	}
	if dialer == nil {
		dialer = defaultDialer
	}
	adbMgr := cfg.ADB
	if adbMgr == nil {
		adbMgr = NewADBManager(cfg.DataDir, nil)
	}
	return &Host{
		cfg:         cfg,
		cb:          cb,
		dialer:      dialer,
		state:       "idle",
		policy:      cfg.Policy,
		activeCalls: make(map[uint64]trackedCall),
		screenW:     1080,
		screenH:     2400,
		adb:         adbMgr,
	}
}

// ADB 返回宿主绑定的无线调试 ADB 管理器。
func (h *Host) ADB() *ADBManager {
	return h.adb
}

func (h *Host) adbClient() *adblocal.Client {
	if h.adb == nil {
		return nil
	}
	return h.adb.Client()
}

// Start 异步启动共享循环（自动选节点连接 Relay、注册协助码、等待协助端接入并自动重连）。
func (h *Host) Start() error {
	h.mu.Lock()
	if h.running {
		h.mu.Unlock()
		return errors.New("androidshare: already running")
	}
	h.prepareEnvLocked()
	if h.clientID == "" {
		h.clientID = h.loadOrCreateClientIDLocked()
	}
	ctx, cancel := context.WithCancel(context.Background())
	doneCh := make(chan struct{})
	h.running = true
	h.state = "connecting"
	h.cancel = cancel
	h.doneCh = doneCh
	if h.cfg.ServerAddr != "" {
		h.server = client.NormalizeServerAddr(h.cfg.ServerAddr)
		h.nodeLabel = h.server
	} else {
		h.server = ""
		h.nodeLabel = "自动选优中..."
	}
	h.mu.Unlock()

	h.emitState("connecting", "")
	go h.runLoop(ctx, doneCh)
	return nil
}

// Stop 立即停止共享、断开中继连接并取消所有在途工具调用。
func (h *Host) Stop() {
	h.mu.Lock()
	if !h.running {
		h.mu.Unlock()
		return
	}
	cancel := h.cancel
	conn := h.conn
	doneCh := h.doneCh
	h.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if conn != nil {
		conn.Close()
	}
	h.cancelAllCalls()
	if doneCh != nil {
		<-doneCh
	}
}

// SetPolicy 热更新能力策略；关闭某项能力时立即取消所有对应的在途工具调用。
func (h *Host) SetPolicy(p Policy) {
	h.policyMu.Lock()
	prev := h.policy
	h.policy = p
	h.policyMu.Unlock()

	if prev.ScreenEnabled && !p.ScreenEnabled {
		h.resetADBPointerState()
		h.cancelCallsByCategory("screen")
		h.cancelCallsByCategory("control")
	} else if prev.ControlEnabled && !p.ControlEnabled {
		h.resetADBPointerState()
		h.cancelCallsByCategory("control")
	}
	if prev.FilesEnabled && !p.FilesEnabled {
		h.cancelCallsByCategory("files")
		h.cancelCallsByCategory("write")
	} else if prev.AllowWrite && !p.AllowWrite {
		h.cancelCallsByCategory("write")
	}
	if prev.ExecEnabled && !p.ExecEnabled {
		h.cancelCallsByCategory("exec")
		h.cancelCallsByCategory("pty")
	} else if prev.AllowPTY && !p.AllowPTY {
		h.cancelCallsByCategory("pty")
	}
	if prev != p {
		h.emitAudit("info", fmt.Sprintf("权限已更新: 屏幕=%v 触控=%v 文件=%v 写入=%v 终端=%v",
			p.ScreenEnabled, p.ControlEnabled, p.FilesEnabled, p.AllowWrite, p.ExecEnabled))
	}
}

// Policy 返回当前策略快照。
func (h *Host) Policy() Policy {
	h.policyMu.RLock()
	defer h.policyMu.RUnlock()
	return h.policy
}

// SetScreenSize 更新设备当前物理分辨率（横竖屏旋转时调用）。
func (h *Host) SetScreenSize(w, height int) {
	if w <= 0 || height <= 0 {
		return
	}
	h.screenMu.Lock()
	h.screenW = w
	h.screenH = height
	h.screenMu.Unlock()
}

// ScreenSize 返回当前记录的设备物理分辨率。
func (h *Host) ScreenSize() (int, int) {
	h.screenMu.RLock()
	defer h.screenMu.RUnlock()
	return h.screenW, h.screenH
}

// PushDesktopFrame 接收 Android MediaCodec 输出的 Annex-B H.265/H.264（或 JPEG）帧并投递至活跃桌面流。
// 对视频编码流严格守护参考链：一旦因下游拥塞发生 P 帧丢弃，绝不把断裂的后续 P 帧发给浏览器解码器，
// 而是置 awaitingKeyframe=true 并按限频间隔请求补 IDR 关键帧，彻底消除关键帧风暴与参考链花屏卡顿。
func (h *Host) PushDesktopFrame(codec, flags uint8, canvasW, canvasH, screenW, screenH uint16, payload []byte) bool {
	if len(payload) == 0 {
		return false
	}
	if screenW > 0 && screenH > 0 {
		h.SetScreenSize(int(screenW), int(screenH))
	}
	h.streamMu.Lock()
	st := h.activeStream
	h.streamMu.Unlock()
	if st == nil {
		return false
	}

	isVideoCodec := codec == tools.DesktopCodecH264 || codec == tools.DesktopCodecH265
	isKey := (flags & tools.DesktopFlagKeyframe) != 0

	if isVideoCodec && !isKey {
		st.mu.Lock()
		waiting := st.awaitingKeyframe
		needReq := false
		if waiting && time.Since(st.lastKeyReqAt) >= keyframeReqMinInterval {
			st.lastKeyReqAt = time.Now()
			needReq = true
		}
		st.mu.Unlock()
		if waiting {
			st.droppedFrames.Add(1)
			if needReq && h.cb != nil {
				h.cb.OnRequestKeyframe()
			}
			return false
		}
	}

	cp := make([]byte, len(payload))
	copy(cp, payload)
	item := desktopFrameItem{
		codec:   codec,
		flags:   flags,
		canvasW: canvasW,
		canvasH: canvasH,
		screenW: screenW,
		screenH: screenH,
		payload: cp,
	}

	if !isVideoCodec || isKey {
		// 关键帧或 JPEG：若此前因丢帧正等待关键帧恢复（或队列已满），先排空积压旧帧再立刻入队最新关键帧，
		// 既避免发送过期旧帧增加延迟，又为后续 P 帧腾出通道缓冲空间。
		needDrain := false
		if isVideoCodec && isKey {
			st.mu.Lock()
			needDrain = st.awaitingKeyframe
			st.mu.Unlock()
		}
		if needDrain {
			for {
				select {
				case <-st.ch:
					st.droppedFrames.Add(1)
				default:
					goto tryPushKey
				}
			}
		}
	tryPushKey:
		select {
		case st.ch <- item:
			if isVideoCodec && isKey {
				st.mu.Lock()
				st.awaitingKeyframe = false
				st.mu.Unlock()
			}
			return true
		default:
			for {
				select {
				case <-st.ch:
					st.droppedFrames.Add(1)
				default:
					goto drained
				}
			}
		drained:
			select {
			case st.ch <- item:
				if isVideoCodec && isKey {
					st.mu.Lock()
					st.awaitingKeyframe = false
					st.mu.Unlock()
				}
				return true
			default:
				st.droppedFrames.Add(1)
				if isVideoCodec && isKey {
					st.mu.Lock()
					st.awaitingKeyframe = true
					st.mu.Unlock()
				}
				return false
			}
		}
	}

	// 普通视频 P 帧：队列满时丢弃当前帧并等待下一个 IDR 关键帧，绝不丢旧 P 帧而发新 P 帧破坏参考链。
	select {
	case st.ch <- item:
		return true
	default:
		st.droppedFrames.Add(1)
		st.congestionDrops.Add(1)
		needReq := false
		st.mu.Lock()
		st.awaitingKeyframe = true
		if time.Since(st.lastKeyReqAt) >= keyframeReqMinInterval {
			st.lastKeyReqAt = time.Now()
			needReq = true
		}
		st.mu.Unlock()
		if needReq && h.cb != nil {
			h.cb.OnRequestKeyframe()
		}
		return false
	}
}

// Status 返回当前共享状态快照。
func (h *Host) Status() StatusSnapshot {
	h.mu.Lock()
	snap := StatusSnapshot{
		Running:      h.running,
		State:        h.state,
		Code:         h.code,
		ExpiresAt:    h.expiresAt,
		CodeSticky:   h.codeSticky,
		Server:       h.server,
		NodeLabel:    h.nodeLabel,
		Transport:    h.transport,
		P2PDirect:    h.p2pDirect.Load(),
		PeerJoined:   h.peerJoined,
		PeerHost:     h.peerHost,
		PeerVersion:  h.peerVersion,
		ProtoVersion: h.protoVersion,
		Version:      version.Version,
	}
	h.mu.Unlock()
	snap.Policy = h.Policy()
	if h.adb != nil {
		snap.ADB = h.adb.Status()
	}
	return snap
}

func (h *Host) defaultWorkingDir() string {
	if h.cfg.FileRoot != "" {
		if fi, err := os.Stat(h.cfg.FileRoot); err == nil && fi.IsDir() {
			return h.cfg.FileRoot
		}
	}
	if h.cfg.DataDir != "" {
		if fi, err := os.Stat(h.cfg.DataDir); err == nil && fi.IsDir() {
			return h.cfg.DataDir
		}
	}
	return ""
}

func (h *Host) prepareEnvLocked() {
	if h.cfg.DataDir != "" {
		_ = os.MkdirAll(h.cfg.DataDir, 0o700)
		_ = os.Setenv("HOME", h.cfg.DataDir)
	}
	if h.cfg.CacheDir != "" {
		_ = os.MkdirAll(h.cfg.CacheDir, 0o700)
		_ = os.Setenv("TMPDIR", h.cfg.CacheDir)
	}
	if runtime.GOOS == "android" {
		curPath := os.Getenv("PATH")
		if !strings.Contains(curPath, "/system/bin") {
			if curPath == "" {
				_ = os.Setenv("PATH", "/system/bin:/system/xbin:/vendor/bin")
			} else {
				_ = os.Setenv("PATH", curPath+":/system/bin:/system/xbin:/vendor/bin")
			}
		}
		if os.Getenv("SHELL") == "" {
			_ = os.Setenv("SHELL", "/system/bin/sh")
		}
		if wd := h.defaultWorkingDir(); wd != "" {
			_ = os.Chdir(wd)
		}
	}
}

func (h *Host) loadOrCreateClientIDLocked() string {
	if strings.TrimSpace(h.cfg.ClientID) != "" {
		return strings.TrimSpace(h.cfg.ClientID)
	}
	if h.cfg.DataDir != "" {
		p := filepath.Join(h.cfg.DataDir, "client_id")
		if b, err := os.ReadFile(p); err == nil {
			if id := strings.TrimSpace(string(b)); len(id) >= 16 {
				return id
			}
		}
		id := randomHex(16)
		_ = os.WriteFile(p, []byte(id+"\n"), 0o600)
		return id
	}
	return randomHex(16)
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (h *Host) runLoop(ctx context.Context, doneCh chan struct{}) {
	defer func() {
		h.stopDaemon()
		h.cancelAllCalls()
		h.mu.Lock()
		if h.conn != nil {
			h.conn.Close()
			h.conn = nil
		}
		h.running = false
		h.state = "stopped"
		h.peerJoined = false
		h.peerHost = ""
		h.peerVersion = ""
		h.protoVersion = ""
		h.mu.Unlock()
		h.emitState("stopped", "")
		close(doneCh)
	}()

	backoff := time.Second
	attempt := 0
	for {
		if ctx.Err() != nil {
			return
		}
		if attempt > 0 {
			h.setState("reconnecting")
			h.emitEvent("reconnecting", map[string]any{"attempt": attempt})
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff *= 2
			if backoff > 15*time.Second {
				backoff = 15 * time.Second
			}
		}
		attempt++

		registeredThisRound, err := h.serveConnection(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			h.emitAudit("warn", "中继连接断开，准备重连: "+err.Error())
		}
		h.mu.Lock()
		h.peerJoined = false
		h.peerHost = ""
		h.peerVersion = ""
		h.protoVersion = ""
		h.relayDgram = false
		h.mu.Unlock()
		if registeredThisRound {
			backoff = time.Second
		}
	}
}

func (h *Host) serveConnection(ctx context.Context) (registered bool, retErr error) {
	h.setState("connecting")
	// 自动选节点模式下，若此前已有已注册节点，先优先回连同一节点保粘性协助码，失败再全量竞速选新节点。
	h.mu.Lock()
	stickyServer := h.server
	stickyLabel := h.nodeLabel
	prevCode := h.code
	h.mu.Unlock()

	var (
		conn RelayConn
		err  error
	)
	if h.cfg.ServerAddr == "" && stickyServer != "" && prevCode != "" {
		stickCfg := h.cfg
		stickCfg.ServerAddr = stickyServer
		stickCtx, stickCancel := context.WithTimeout(ctx, 5*time.Second)
		conn, err = h.dialer(stickCtx, stickCfg)
		stickCancel()
		if err != nil && ctx.Err() == nil {
			h.emitAudit("info", fmt.Sprintf("原节点 %s 暂不可达，自动重选最优节点...", fallbackStr(stickyLabel, stickyServer)))
			// 不提前清空 h.code/h.reuseToken，待真正连上不同节点后再清空（短暂断网连回原节点可保留粘性码）。
			conn, err = h.dialer(ctx, h.cfg)
		}
	} else {
		conn, err = h.dialer(ctx, h.cfg)
	}
	if err != nil {
		return false, fmt.Errorf("连接中继失败: %w", err)
	}

	h.mu.Lock()
	if ctx.Err() != nil {
		h.mu.Unlock()
		conn.Close()
		return false, ctx.Err()
	}
	h.conn = conn
	h.transport = conn.TransportName()
	if addr := conn.ServerAddr(); addr != "" {
		if h.server != "" && h.server != addr {
			h.code = ""
			h.reuseToken = ""
		}
		h.server = addr
	}
	if lbl := conn.NodeLabel(); lbl != "" {
		h.nodeLabel = lbl
	} else if h.server != "" {
		h.nodeLabel = h.server
	}
	reqCode := h.code
	reuseToken := h.reuseToken
	clientID := h.clientID
	curServer := h.server
	curLabel := h.nodeLabel
	h.mu.Unlock()

	defer func() {
		h.endP2P()
		h.stopDaemon()
		h.cancelAllCalls()
		conn.Close()
		h.mu.Lock()
		if h.conn == conn {
			h.conn = nil
		}
		h.mu.Unlock()
	}()

	// 注册协助码（若底层为 QUIC 连接则声明 CapQuicDatagram）
	p2pAlive := false
	var regCaps []string
	if conn.SupportsDatagram() {
		regCaps = append(regCaps, proto.CapQuicDatagram)
	}
	regReq := &proto.RegisterRequest{
		Host:                 h.cfg.HostName,
		Version:              version.Info() + "-android",
		ClientID:             clientID,
		SupportsUpdateNotice: true,
		SupportsStickyCode:   true,
		RequestCode:          reqCode,
		ReuseToken:           reuseToken,
		P2PAlive:             &p2pAlive,
		Caps:                 regCaps,
	}
	if err := conn.SendMessage(proto.MsgRegisterRequest, regReq); err != nil {
		return false, fmt.Errorf("发送注册请求失败: %w", err)
	}
	conn.SetReadDeadline(time.Now().Add(defaultRegisterTimeout))
	msg, err := conn.ReadMessage()
	conn.SetReadDeadline(time.Time{})
	if err != nil {
		return false, fmt.Errorf("读取注册响应失败: %w", err)
	}
	if msg.Type == proto.MsgError {
		var em proto.ErrorMessage
		_ = proto.DecodePayload(msg, &em)
		h.mu.Lock()
		h.code = ""
		h.reuseToken = ""
		h.mu.Unlock()
		return false, fmt.Errorf("中继拒绝注册 (%s): %s", em.Code, em.Message)
	}
	if msg.Type != proto.MsgRegisterResponse {
		return false, fmt.Errorf("注册阶段收到意外消息: %s", msg.Type)
	}
	var regResp proto.RegisterResponse
	if err := proto.DecodePayload(msg, &regResp); err != nil {
		return false, fmt.Errorf("解析注册响应失败: %w", err)
	}
	if strings.TrimSpace(regResp.Code) == "" {
		h.mu.Lock()
		h.code = ""
		h.reuseToken = ""
		h.mu.Unlock()
		return false, errors.New("中继未返回有效协助码")
	}

	h.mu.Lock()
	h.code = regResp.Code
	if regResp.ReuseToken != "" {
		h.reuseToken = regResp.ReuseToken
	}
	h.expiresAt = regResp.ExpiresAt
	h.codeSticky = regResp.CodeSticky
	h.relayDgram = regResp.Datagram && conn.SupportsDatagram()
	h.stunServers = append([]string(nil), regResp.STUNServers...)
	h.state = "waiting"
	h.mu.Unlock()

	conn.StartHeartbeatLoop(defaultHeartbeatPeriod)
	h.emitEvent("registered", map[string]any{
		"code":        regResp.Code,
		"expires_at":  regResp.ExpiresAt,
		"code_sticky": regResp.CodeSticky,
		"server":      curServer,
		"node_label":  curLabel,
		"transport":   conn.TransportName(),
	})
	h.emitState("waiting", "")
	h.emitAudit("info", fmt.Sprintf("已注册协助码 %s（%s · %s）", regResp.Code, fallbackStr(curLabel, curServer), strings.ToUpper(conn.TransportName())))

	// 主消息读循环
	for {
		if ctx.Err() != nil {
			return true, ctx.Err()
		}
		conn.SetReadDeadline(time.Now().Add(defaultReadIdleTimeout))
		m, err := conn.ReadMessage()
		if err != nil {
			return true, err
		}
		switch m.Type {
		case proto.MsgHeartbeat:
		case proto.MsgSessionReady:
			var ready proto.SessionReady
			if err := proto.DecodePayload(m, &ready); err != nil {
				continue
			}
			h.mu.Lock()
			h.peerJoined = true
			h.peerHost = ready.PeerHost
			h.peerVersion = ready.PeerVersion
			h.relayDgram = ready.Datagram && conn.SupportsDatagram()
			h.state = "connected"
			h.mu.Unlock()
			h.emitEvent("peer_joined", map[string]any{
				"session_id":   ready.SessionID,
				"peer_host":    ready.PeerHost,
				"peer_version": ready.PeerVersion,
			})
			h.emitState("connected", "")
			h.emitAudit("info", "协助端已加入会话，等待端到端加密握手")
			h.startP2P(ctx, conn, ready.SessionID)
		case proto.MsgPeerAddrReady:
			h.handlePeerAddrReady(m)
		case proto.MsgToolHello:
			if fatal, err := h.handleToolHello(ctx, conn, m); err != nil {
				h.emitAudit("error", "加密握手失败: "+err.Error())
				if fatal {
					return true, err
				}
			}
		case proto.MsgToolReq, proto.MsgToolCancel, proto.MsgDeskReport:
			h.mu.Lock()
			d := h.daemon
			h.mu.Unlock()
			if d != nil {
				cp := *m
				d.Inject(&cp)
			}
		case proto.MsgError:
			var em proto.ErrorMessage
			_ = proto.DecodePayload(m, &em)
			if em.Code == proto.ErrCodePeerDisconnected {
				reason := em.Message
				if reason == "" {
					reason = "协助端已断开"
				}
				// 先终止本轮 P2P epoch 再清零 daemonSess，杜绝残留密钥被 P2P 切回
				h.endP2P()
				h.p2pMu.Lock()
				h.mu.Lock()
				d := h.daemon
				h.daemonSess = proto.Session{}
				h.peerJoined = false
				h.peerHost = ""
				h.peerVersion = ""
				h.protoVersion = ""
				h.relayDgram = false
				h.state = "waiting"
				if d != nil {
					d.RotateSession(proto.Session{})
					d.SetDatagram(nil)
				}
				h.mu.Unlock()
				h.p2pMu.Unlock()
				h.resetADBPointerState()
				h.cancelAllCalls()
				h.emitEvent("peer_left", map[string]any{"reason": reason})
				h.emitState("waiting", "")
				h.emitAudit("info", "协助端已断开（"+reason+"），继续等待接入")
			} else if em.Message != "" {
				h.emitAudit("warn", "中继错误: "+em.Message)
			}
		default:
		}
	}
}

func (h *Host) handleToolHello(ctx context.Context, conn RelayConn, msg *proto.Message) (fatal bool, err error) {
	var hello proto.Hello
	if err := proto.DecodePayload(msg, &hello); err != nil {
		return false, fmt.Errorf("decode tool hello: %w", err)
	}
	h.mu.Lock()
	code := h.code
	relayDgram := h.relayDgram
	minProto := h.cfg.MinProto
	peerHost := h.peerHost
	peerVersion := h.peerVersion
	h.mu.Unlock()

	if code == "" {
		return false, errors.New("not registered")
	}
	normMin, err := proto.NormalizeMinProto(strings.TrimSpace(minProto))
	if err != nil {
		normMin = proto.DefaultMinProto
	}
	negVer, err := proto.NegotiateToolVersion(hello.Version, hello.Versions, normMin, proto.SideShare, proto.SideHelp)
	if err != nil {
		errText := err.Error()
		var incompat *proto.IncompatibleVersionError
		if errors.As(err, &incompat) {
			errText = incompat.Message()
		}
		ack := proto.HelloAck{
			Version:  proto.ToolProtocolVersion,
			Versions: proto.SupportedVersionsDownTo(normMin),
			Accept:   false,
			ErrorMsg: errText,
		}
		if sendErr := conn.SendMessage(proto.MsgToolHelloAck, &ack); sendErr != nil {
			return true, fmt.Errorf("send reject hello ack: %w", sendErr)
		}
		return false, errors.New(errText)
	}

	caps := []string{
		"screen_capture",
		"desktop_stream",
		"input",
		"list_dir",
		"stat",
		"glob",
		"read_file",
		"write_file",
		"tail_log",
		"grep",
		"file_md5",
		"exec",
		"pty_open",
		"pty_write",
		"pty_resize",
		"pty_close",
		"process_list",
		"process_kill",
	}
	useDgram := relayDgram && conn.SupportsDatagram() &&
		proto.HasCapability(hello.Capabilities, proto.CapDeskDatagram) &&
		negVer == proto.ToolProtocolVersionV3
	if useDgram {
		caps = append(caps, proto.CapDeskDatagram)
	}

	ack := proto.HelloAck{
		Version:      negVer,
		Versions:     proto.SupportedVersionsDownTo(normMin),
		Capabilities: caps,
		NonceB64:     proto.NewNonceB64(),
		Accept:       true,
	}
	sess := proto.Session{
		Key:          proto.DeriveSessionKey(code, ack.NonceB64, hello.NonceB64, negVer),
		Version:      negVer,
		StreamLanes:  false,
		DeskDatagram: useDgram,
	}

	h.ensureDaemon(ctx, conn, sess)

	if err := conn.SendMessage(proto.MsgToolHelloAck, &ack); err != nil {
		h.stopDaemon()
		return true, fmt.Errorf("send tool hello ack: %w", err)
	}

	h.mu.Lock()
	h.peerJoined = true
	h.protoVersion = negVer
	h.state = "connected"
	h.mu.Unlock()

	h.emitEvent("peer_joined", map[string]any{
		"peer_host":     peerHost,
		"peer_version":  peerVersion,
		"proto_version": negVer,
	})
	h.emitAudit("info", fmt.Sprintf("端到端加密已建立（协议 v%s，对端 %s）", negVer, fallbackStr(peerHost, "控制端")))
	return false, nil
}

func (h *Host) ensureDaemon(parentCtx context.Context, conn RelayConn, sess proto.Session) {
	// 统一锁序 p2pMu -> mu，与 swapDaemonToP2P / restoreDaemonToRelay 严格互斥
	h.p2pMu.Lock()
	h.p2pSwappedConn = nil
	h.p2pDirect.Store(false)
	h.mu.Lock()
	h.daemonSess = sess
	if h.daemon != nil {
		d := h.daemon
		if sess.DeskDatagram {
			d.SetDatagram(conn)
		} else {
			d.SetDatagram(nil)
		}
		d.SwapConn(conn, sess)
		d.SetLane1(nil)
		h.mu.Unlock()
		h.p2pMu.Unlock()
		return
	}
	reg := h.buildRegistry()
	d := agent.NewDaemon(reg, conn, sess)
	if sess.DeskDatagram {
		d.SetDatagram(conn)
	}
	d.OnActivity = func(line string) {
		h.emitAudit("info", line)
	}
	d.OnDesktopUse = func(tool string) {
		h.emitAudit("warn", "协助端正在使用远程桌面能力: "+tool)
	}
	dCtx, dCancel := context.WithCancel(parentCtx)
	h.daemon = d
	h.daemonCancel = dCancel
	h.mu.Unlock()
	h.p2pMu.Unlock()

	go d.RunLoop(dCtx)
}

func (h *Host) stopDaemon() {
	h.p2pMu.Lock()
	h.p2pSwappedConn = nil
	h.p2pDirect.Store(false)
	h.mu.Lock()
	cancel := h.daemonCancel
	d := h.daemon
	h.daemon = nil
	h.daemonCancel = nil
	h.daemonSess = proto.Session{}
	if d != nil {
		d.RotateSession(proto.Session{})
		d.SetDatagram(nil)
	}
	h.mu.Unlock()
	h.p2pMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// resolveAndroidLogicalPath 将控制端发来的逻辑路径（如 "/"、"."、"/DCIM"、"/sdcard/Download"）
// 透明映射到 FileRoot（/storage/emulated/0）内，同时保持 ".." 越权检查交由 Sandbox.ResolvePath 拦截。
func resolveAndroidLogicalPath(rawPath, fileRoot string) string {
	root := filepath.Clean(fileRoot)
	p := strings.TrimSpace(rawPath)
	if p == "" || p == "/" || p == "." || p == "./" {
		return root
	}
	// 统一将 Windows 风格反斜杠视作 Unix 路径分隔符（仅在非 Windows 宿主下）
	norm := strings.ReplaceAll(p, "\\", "/")
	if norm == "/sdcard" || norm == "/sdcard/" {
		return root
	}
	if strings.HasPrefix(norm, "/sdcard/") {
		return filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(norm, "/sdcard/")))
	}
	// 若已位于 FileRoot 之下，原样交给 Sandbox.ResolvePath 校验
	rootSlash := filepath.ToSlash(root)
	if norm == rootSlash || strings.HasPrefix(norm, rootSlash+"/") {
		return p
	}
	// 若控制端从虚拟根 "/" 展开拼出 "/DCIM/Camera" 等路径，映射进 FileRoot；
	// 仅 ".." 或 "../" 视为越权保留给 Sandbox 拒绝（不误伤 "/..cache" 等合法目录名）。
	if strings.HasPrefix(norm, "/") {
		rel := strings.TrimPrefix(norm, "/")
		if rel == "" {
			return root
		}
		if rel == ".." || strings.HasPrefix(rel, "../") {
			return p
		}
		return filepath.Join(root, filepath.FromSlash(rel))
	}
	return filepath.Join(root, filepath.FromSlash(norm))
}

func rewriteFileToolArgs(raw json.RawMessage, fieldName, fileRoot string) json.RawMessage {
	if strings.TrimSpace(fileRoot) == "" {
		return raw
	}
	m := map[string]any{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &m); err != nil {
			return raw
		}
	}
	cur, _ := m[fieldName].(string)
	mapped := resolveAndroidLogicalPath(cur, fileRoot)
	if mapped == cur && cur != "" {
		return raw
	}
	m[fieldName] = mapped
	b, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return b
}

func rewriteExecArgs(raw json.RawMessage, defaultCwd string) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var a tools.ExecArgs
	if err := json.Unmarshal(raw, &a); err != nil || len(a.Argv) == 0 {
		return raw
	}
	changed := false
	if runtime.GOOS == "android" && (a.Argv[0] == "sh" || a.Argv[0] == "bash" || a.Argv[0] == "/bin/sh" || a.Argv[0] == "/bin/bash") {
		a.Argv[0] = resolveAndroidShell()
		changed = true
	}
	if (strings.TrimSpace(a.Cwd) == "" || a.Cwd == "/") && defaultCwd != "" {
		a.Cwd = defaultCwd
		changed = true
	}
	if !changed {
		return raw
	}
	b, err := json.Marshal(a)
	if err != nil {
		return raw
	}
	return b
}

func (h *Host) buildRegistry() *agent.Registry {
	reg := agent.NewRegistry()
	fileSb := agent.NewSandbox(agent.SandboxConfig{
		Root: h.cfg.FileRoot,
	})
	execSb := agent.NewSandbox(agent.SandboxConfig{
		DenyExec: []string{"rm", "reboot", "shutdown", "mkfs", "dd"},
	})

	denyFilesErr := errors.New("permission denied: 手机端未开启文件与相册访问权限")
	wrapFile := func(inner agent.Tool, field, category string, check func(Policy) error) agent.Tool {
		return &policyTool{
			h:        h,
			inner:    inner,
			category: category,
			check:    check,
			rewrite: func(raw json.RawMessage) json.RawMessage {
				return rewriteFileToolArgs(raw, field, h.cfg.FileRoot)
			},
		}
	}

	reg.Register(wrapFile(tools.NewListDir(fileSb), "path", "files", func(p Policy) error {
		if !p.FilesEnabled {
			return denyFilesErr
		}
		return nil
	}))
	reg.Register(wrapFile(tools.NewStat(fileSb), "path", "files", func(p Policy) error {
		if !p.FilesEnabled {
			return denyFilesErr
		}
		return nil
	}))
	reg.Register(wrapFile(tools.NewReadFile(fileSb), "path", "files", func(p Policy) error {
		if !p.FilesEnabled {
			return denyFilesErr
		}
		return nil
	}))
	reg.Register(wrapFile(tools.NewGlob(fileSb), "root", "files", func(p Policy) error {
		if !p.FilesEnabled {
			return denyFilesErr
		}
		return nil
	}))
	reg.Register(wrapFile(tools.NewGrep(fileSb), "root", "files", func(p Policy) error {
		if !p.FilesEnabled {
			return denyFilesErr
		}
		return nil
	}))
	reg.Register(wrapFile(tools.NewFileMD5(fileSb), "path", "files", func(p Policy) error {
		if !p.FilesEnabled {
			return denyFilesErr
		}
		return nil
	}))
	reg.Register(wrapFile(tools.NewTailLog(fileSb), "path", "files", func(p Policy) error {
		if !p.FilesEnabled {
			return denyFilesErr
		}
		return nil
	}))
	reg.Register(wrapFile(tools.NewWriteFile(fileSb), "path", "write", func(p Policy) error {
		if !p.FilesEnabled {
			return denyFilesErr
		}
		if !p.AllowWrite {
			return errors.New("permission denied: 手机端当前为只读模式，未开启文件写入权限")
		}
		return nil
	}))

	// 终端与进程工具（已连无线 ADB 时自动提权至 uid=2000 shell,v2，否则无缝降级沙箱/管道模式）
	reg.Register(&androidExecTool{h: h, sb: execSb, fallback: tools.NewExec(execSb)})
	reg.Register(&androidProcessListTool{h: h, fallback: tools.NewProcessList()})
	reg.Register(&androidProcessKillTool{h: h, fallback: tools.NewProcessKill()})
	for _, pt := range newAndroidPTYTools(h) {
		reg.Register(pt)
	}

	// Android 远程桌面工具（H.265 / H.264 / JPEG 投屏 + 截图 + 触控注入）
	reg.Register(&androidScreenCaptureTool{h: h})
	reg.Register(&androidDesktopStreamTool{h: h})
	reg.Register(&androidInputTool{h: h})
	reg.Register(&unsupportedDesktopTool{name: "list_windows", msg: "desktop_unsupported: Android 端不支持枚举桌面窗口"})
	reg.Register(&unsupportedDesktopTool{name: "focus_window", msg: "desktop_unsupported: Android 端不支持切换桌面窗口"})

	return reg
}

func (h *Host) trackCall(category string, parent context.Context) (uint64, context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	h.callsMu.Lock()
	h.nextCallSeq++
	id := h.nextCallSeq
	h.activeCalls[id] = trackedCall{category: category, cancel: cancel}
	h.callsMu.Unlock()
	return id, ctx, cancel
}

func (h *Host) untrackCall(id uint64) {
	h.callsMu.Lock()
	delete(h.activeCalls, id)
	h.callsMu.Unlock()
}

func (h *Host) cancelCallsByCategory(category string) {
	h.callsMu.Lock()
	var cancels []context.CancelFunc
	for id, tc := range h.activeCalls {
		if tc.category == category {
			cancels = append(cancels, tc.cancel)
			delete(h.activeCalls, id)
		}
	}
	h.callsMu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

func (h *Host) cancelAllCalls() {
	h.callsMu.Lock()
	var cancels []context.CancelFunc
	for id, tc := range h.activeCalls {
		cancels = append(cancels, tc.cancel)
		delete(h.activeCalls, id)
	}
	h.callsMu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

type policyTool struct {
	h        *Host
	inner    agent.Tool
	category string
	check    func(Policy) error
	rewrite  func(json.RawMessage) json.RawMessage
}

func (h *Host) wrapPolicyTool(inner agent.Tool, category string, check func(Policy) error) agent.Tool {
	return &policyTool{h: h, inner: inner, category: category, check: check}
}

func (t *policyTool) Name() string { return t.inner.Name() }

func (t *policyTool) Run(ctx context.Context, raw json.RawMessage, sink agent.StreamSink) (json.RawMessage, error) {
	id, callCtx, cancel := t.h.trackCall(t.category, ctx)
	defer func() {
		t.h.untrackCall(id)
		cancel()
	}()
	if err := t.check(t.h.Policy()); err != nil {
		return nil, err
	}
	if t.rewrite != nil {
		raw = t.rewrite(raw)
	}
	return t.inner.Run(callCtx, raw, sink)
}

// ---------- Android 远程桌面工具 ----------

type androidScreenCaptureTool struct{ h *Host }

func (t *androidScreenCaptureTool) Name() string { return "screen_capture" }

func (t *androidScreenCaptureTool) Run(ctx context.Context, raw json.RawMessage, _ agent.StreamSink) (json.RawMessage, error) {
	id, callCtx, cancel := t.h.trackCall("screen", ctx)
	defer func() {
		t.h.untrackCall(id)
		cancel()
	}()
	if !t.h.Policy().ScreenEnabled {
		return nil, errors.New("desktop_disabled: 手机端尚未开启屏幕共享，请在 Android 端允许录屏")
	}
	if t.h.cb == nil {
		return nil, errors.New("desktop_unsupported: 平台未挂载屏幕捕获回调")
	}
	var a tools.ScreenCaptureArgs
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, fmt.Errorf("invalid args: %w", err)
		}
	}
	if a.MaxWidth <= 0 {
		a.MaxWidth = 1080
	} else if a.MaxWidth < minScreenCaptureWidth {
		a.MaxWidth = minScreenCaptureWidth
	} else if a.MaxWidth > maxScreenCaptureWidth {
		a.MaxWidth = maxScreenCaptureWidth
	}
	if a.Quality <= 0 {
		a.Quality = 75
	} else if a.Quality < 10 {
		a.Quality = 10
	} else if a.Quality > 100 {
		a.Quality = 100
	}
	began := time.Now()
	if err := callCtx.Err(); err != nil {
		return nil, err
	}
	frame, err := t.h.cb.OnScreenCapture(a.MaxWidth, a.Quality)
	if err != nil {
		return nil, err
	}
	if frame == nil || len(frame.JPEG) == 0 {
		return nil, errors.New("desktop_disabled: 屏幕画面尚未就绪，请稍候重试")
	}
	seq := t.h.streamSeq.Add(1)
	res := tools.ScreenCaptureResult{
		Format:       "jpeg",
		Width:        frame.Width,
		Height:       frame.Height,
		ScreenWidth:  frame.ScreenW,
		ScreenHeight: frame.ScreenH,
		Displays:     1,
		Data:         frame.JPEG,
		Seq:          seq,
		ProcMS:       int(time.Since(began).Milliseconds()),
	}
	return json.Marshal(res)
}

type androidDesktopStreamArgs struct {
	tools.DesktopStreamArgs
	FPS   int    `json:"fps,omitempty"`
	Codec string `json:"codec,omitempty"`
}

func selectStreamCodec(codecs []string, legacyCodec string) string {
	if len(codecs) > 0 {
		for _, c := range codecs {
			switch strings.ToLower(strings.TrimSpace(c)) {
			case "h265", "hevc":
				return "h265"
			case "h264", "avc":
				return "h264"
			case "jpeg", "mjpeg":
				return "jpeg"
			}
		}
		return "jpeg"
	}
	switch strings.ToLower(strings.TrimSpace(legacyCodec)) {
	case "h265", "hevc":
		return "h265"
	case "jpeg", "mjpeg":
		return "jpeg"
	default:
		return "h264"
	}
}

type androidDesktopStreamTool struct{ h *Host }

func (t *androidDesktopStreamTool) Name() string { return "desktop_stream" }

func (t *androidDesktopStreamTool) Run(ctx context.Context, raw json.RawMessage, sink agent.StreamSink) (json.RawMessage, error) {
	id, callCtx, cancel := t.h.trackCall("screen", ctx)
	defer func() {
		t.h.untrackCall(id)
		cancel()
	}()
	if !t.h.Policy().ScreenEnabled {
		return nil, errors.New("desktop_disabled: 手机端尚未开启屏幕共享，请在 Android 端开启屏幕共享")
	}
	var a androidDesktopStreamArgs
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &a)
	}
	fpsCap := androidRelayMaxFPS
	if t.h.p2pDirect.Load() {
		fpsCap = 60
	}
	fps := a.MaxFPS
	if fps <= 0 {
		fps = a.FPS
	}
	if fps <= 0 {
		fps = androidRelayMaxFPS
	} else if fps > fpsCap {
		// 中继推流封顶 30fps（匹配中继带宽与 FEC pacer）；P2P 局域网/直连隧道下放开至 60fps。
		fps = fpsCap
	}
	maxWidth := a.MaxWidth
	if maxWidth <= 0 {
		maxWidth = 1080
	} else if maxWidth < minScreenCaptureWidth {
		maxWidth = minScreenCaptureWidth
	} else if maxWidth > maxScreenCaptureWidth {
		maxWidth = maxScreenCaptureWidth
	}
	quality := a.Quality
	if quality <= 0 {
		quality = 65
	} else if quality < 10 {
		quality = 10
	} else if quality > 100 {
		quality = 100
	}
	codec := selectStreamCodec(a.Codecs, a.Codec)

	t.h.streamCtrlMu.Lock()
	t.h.streamMu.Lock()
	prev := t.h.activeStream
	t.h.streamGenSeq++
	myGen := t.h.streamGenSeq
	st := &activeDesktopStream{
		gen:    myGen,
		ch:     make(chan desktopFrameItem, 4),
		cancel: cancel,
	}
	t.h.activeStream = st
	t.h.streamMu.Unlock()

	if prev != nil && prev.cancel != nil {
		prev.cancel()
	}
	if t.h.cb != nil {
		t.h.cb.OnDesktopStreamControl(true, fps, maxWidth, quality, codec)
		t.h.cb.OnRequestKeyframe()
	}
	t.h.streamCtrlMu.Unlock()

	defer func() {
		t.h.streamCtrlMu.Lock()
		shouldStop := false
		t.h.streamMu.Lock()
		if t.h.activeStream != nil && t.h.activeStream.gen == myGen {
			t.h.activeStream = nil
			shouldStop = true
		}
		t.h.streamMu.Unlock()
		if shouldStop && t.h.cb != nil {
			t.h.cb.OnDesktopStreamControl(false, 0, 0, 0, "")
		}
		t.h.streamCtrlMu.Unlock()
	}()

	keyFB, _ := sink.(agent.DatagramKeyframeFeedback)
	dropFB, _ := sink.(agent.DatagramDropFeedback)
	statFB, _ := sink.(agent.DatagramFeedback)
	bitrateCB, _ := t.h.cb.(VideoBitrateCallbacks)

	initBps := initialAndroidVideoBitrate(maxWidth, quality, codec == "h265")
	curBps := initBps
	maxBps := initBps
	lastBitrateChange := time.Now()
	lastCalmStart := time.Now()
	stallStrikes := 0
	lastStallAt := time.Time{}
	lastDropCount := uint64(0)
	var lastReportSeq uint64
	wasP2PDirect := t.h.p2pDirect.Load()

	applyBitrate := func(nextBps int) {
		if nextBps < abrMinBitrateBps {
			nextBps = abrMinBitrateBps
		}
		if nextBps > maxBps {
			nextBps = maxBps
		}
		if nextBps == curBps {
			return
		}
		curBps = nextBps
		lastBitrateChange = time.Now()
		lastCalmStart = time.Now()
		stallStrikes = 0
		if bitrateCB != nil {
			bitrateCB.OnSetVideoBitrate(nextBps)
		}
	}

	requestKeyRateLimited := func() {
		if t.h.cb == nil {
			return
		}
		st.mu.Lock()
		if time.Since(st.lastKeyReqAt) < pliKeyframeMinInterval {
			st.mu.Unlock()
			return
		}
		st.lastKeyReqAt = time.Now()
		st.mu.Unlock()
		t.h.cb.OnRequestKeyframe()
	}

	framesSent := 0
	for {
		select {
		case <-callCtx.Done():
			return json.Marshal(map[string]any{"frames": framesSent, "stopped": true})
		case item := <-st.ch:
			if !t.h.Policy().ScreenEnabled {
				return nil, errors.New("desktop_disabled: 手机端已停止屏幕共享")
			}
			needKey := false
			dgramDropHit := false
			if keyFB != nil && keyFB.TakeDatagramKeyframeRequest() {
				needKey = true
			}
			if dropFB != nil && dropFB.TakeDatagramDrop() {
				needKey = true
				dgramDropHit = true
			}
			if needKey {
				requestKeyRateLimited()
			}
			seq := t.h.streamSeq.Add(1)
			pkt := tools.EncodeDesktopFrame(tools.DesktopFrameHeader{
				Version:  1,
				Codec:    item.codec,
				Flags:    item.flags,
				Displays: 1,
				Seq:      seq,
				CanvasW:  item.canvasW,
				CanvasH:  item.canvasH,
				W:        item.canvasW,
				H:        item.canvasH,
				ScreenW:  item.screenW,
				ScreenH:  item.screenH,
			}, item.payload)
			sendStart := time.Now()
			if err := sink.Send("desktop", pkt); err != nil {
				return nil, err
			}
			sendDur := time.Since(sendStart)
			framesSent++

			// 实时动态 ABR（通过 MediaCodec PARAMETER_KEY_VIDEO_BITRATE 热调码率，零重启无黑屏）
			if item.codec == tools.DesktopCodecH264 || item.codec == tools.DesktopCodecH265 {
				now := time.Now()
				nowP2P := t.h.p2pDirect.Load()
				if nowP2P && !wasP2PDirect {
					wasP2PDirect = true
					// 刚切入直连 P2P：同步清零中继阶段的残留丢包/报告计数，避免下一帧误砍刚拉回的满血码率
					lastDropCount = st.congestionDrops.Load()
					if statFB != nil {
						lastReportSeq = statFB.DatagramStats().ReportSeq
					}
					stallStrikes = 0
					lastCalmStart = now
					applyBitrate(maxBps)
					continue
				}
				wasP2PDirect = nowP2P
				congested := false
				if sendDur >= abrStallThreshold {
					if !lastStallAt.IsZero() && now.Sub(lastStallAt) <= 2*time.Second {
						stallStrikes++
					} else {
						stallStrikes = 1
					}
					lastStallAt = now
					lastCalmStart = now
					if stallStrikes >= 2 {
						congested = true
					}
				}
				curDrops := st.congestionDrops.Load()
				if curDrops > lastDropCount {
					lastDropCount = curDrops
					lastCalmStart = now
					congested = true
				}
				if dgramDropHit {
					lastCalmStart = now
					congested = true
				}
				if statFB != nil {
					ds := statFB.DatagramStats()
					if ds.Active && ds.ReportSeq != lastReportSeq {
						lastReportSeq = ds.ReportSeq
						if ds.LossPct >= 5.0 && !ds.BurstOnly {
							lastCalmStart = now
							congested = true
						} else if ds.LossPct >= 0.5 {
							lastCalmStart = now
						}
					}
				}
				if congested {
					if curBps > abrMinBitrateBps && now.Sub(lastBitrateChange) >= abrCutCooldown {
						applyBitrate(int(float64(curBps) * 0.72))
					}
				} else if sendDur < 25*time.Millisecond && curBps < maxBps && now.Sub(lastCalmStart) >= abrGrowCalmWindow {
					applyBitrate(int(float64(curBps) * 1.18))
				}
			}
		}
	}
}

func initialAndroidVideoBitrate(maxWidth, quality int, isHevc bool) int {
	base := 1_500_000
	if maxWidth <= 1280 {
		base = 1_100_000
	} else if maxWidth >= 2560 {
		base = 2_200_000
	}
	if isHevc {
		base = int(float64(base) * 0.78)
	}
	qFactor := 0.5 + 0.65*float64(quality)/100.0
	bps := int(float64(base) * qFactor)
	if bps < abrMinBitrateBps {
		return abrMinBitrateBps
	}
	if bps > abrMaxBitrateBps {
		return abrMaxBitrateBps
	}
	return bps
}

type androidInputTool struct{ h *Host }

func (t *androidInputTool) Name() string { return "input" }

func (t *androidInputTool) Run(ctx context.Context, raw json.RawMessage, _ agent.StreamSink) (json.RawMessage, error) {
	id, callCtx, cancel := t.h.trackCall("control", ctx)
	defer func() {
		t.h.untrackCall(id)
		cancel()
	}()
	p := t.h.Policy()
	if !p.ScreenEnabled {
		return nil, errors.New("desktop_disabled: 手机端未开启屏幕共享")
	}
	if !p.ControlEnabled {
		return nil, errors.New("permission denied: desktop_readonly 手机端未开启无障碍远程触控（当前仅支持看屏）")
	}
	if t.h.cb == nil {
		return nil, errors.New("desktop_unsupported: 平台未挂载输入注入回调")
	}
	var a tools.InputArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, fmt.Errorf("invalid args: %w", err)
	}
	if len(a.Events) == 0 {
		return nil, errors.New("invalid args: events is empty")
	}
	if len(a.Events) > maxDesktopInputEvents {
		return nil, fmt.Errorf("invalid args: too many events (max %d)", maxDesktopInputEvents)
	}
	for i, ev := range a.Events {
		switch ev.Type {
		case "move", "down", "up", "click", "dblclick", "wheel":
			if math.IsNaN(ev.X) || math.IsInf(ev.X, 0) || math.IsNaN(ev.Y) || math.IsInf(ev.Y, 0) ||
				ev.X < 0 || ev.X > 1 || ev.Y < 0 || ev.Y > 1 {
				return nil, fmt.Errorf("invalid args: events[%d] coords out of [0,1]", i)
			}
		case "text":
			if len(ev.Text) > maxDesktopTextBytes {
				return nil, fmt.Errorf("invalid args: events[%d] text exceeds %d bytes", i, maxDesktopTextBytes)
			}
		case "key", "key_down", "key_up", "lock", "sas":
		default:
			return nil, fmt.Errorf("invalid args: events[%d] unknown type %q", i, ev.Type)
		}
	}
	if err := callCtx.Err(); err != nil {
		return nil, err
	}
	evBytes, err := json.Marshal(a.Events)
	if err != nil {
		return nil, err
	}
	sw, sh := t.h.ScreenSize()
	applied, err := t.h.cb.OnDesktopInput(string(evBytes), sw, sh)
	if err != nil {
		if isAccessibilityUnavailableErr(err) {
			if adb := t.h.adbClient(); adb != nil {
				adbApplied, adbErr := t.h.applyInputViaADB(callCtx, adb, a.Events, sw, sh)
				if adbErr == nil {
					return json.Marshal(tools.InputResult{Applied: adbApplied})
				}
			}
		}
		return nil, err
	}
	return json.Marshal(tools.InputResult{Applied: applied})
}

func isAccessibilityUnavailableErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "a11y_disabled") ||
		strings.Contains(msg, "accessibility disabled") ||
		strings.Contains(msg, "未开启 remote assist 无障碍")
}

type unsupportedDesktopTool struct {
	name string
	msg  string
}

func (u *unsupportedDesktopTool) Name() string { return u.name }
func (u *unsupportedDesktopTool) Run(context.Context, json.RawMessage, agent.StreamSink) (json.RawMessage, error) {
	return nil, errors.New(u.msg)
}

// ---------- 状态与事件辅助 ----------

func (h *Host) setState(st string) {
	h.mu.Lock()
	h.state = st
	h.mu.Unlock()
	h.emitState(st, "")
}

func (h *Host) emitState(st, msg string) {
	payload := map[string]any{"state": st}
	if msg != "" {
		payload["message"] = msg
	}
	h.emitEvent("state", payload)
}

func (h *Host) emitAudit(level, text string) {
	h.emitEvent("audit", map[string]any{
		"level": level,
		"text":  text,
		"ts":    time.Now().UnixMilli(),
	})
}

func (h *Host) emitEvent(name string, payload any) {
	if h.cb == nil {
		return
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return
	}
	h.cb.OnEvent(name, string(b))
}

func fallbackStr(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}
