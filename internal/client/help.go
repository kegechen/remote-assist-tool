package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/remote-assist/tool/internal/directory"
	"github.com/remote-assist/tool/internal/p2p"
	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/selfupdate"
	"github.com/remote-assist/tool/internal/sysinfo"
	"github.com/remote-assist/tool/internal/update"
	"github.com/remote-assist/tool/internal/version"
)

// HelpMode 协助模式
type HelpMode struct {
	client     *Client
	code       string
	listenAddr string
	mcpStdio   bool
	minProto   string // 可接受的最低工具协议版本，空串视作 proto.DefaultMinProto
	// relayDgram 最近一次 JoinResponse.Datagram：relay 会话满足转发 QUIC 数据报条件（两端
	// 连接都声明了 quic_datagram）。与 v3、对端能力位一起汇总成 Session.DeskDatagram。
	relayDgram atomic.Bool
	// dgramMux 桌面流数据报的多来源接收器（relay QUIC + 可选的 P2P 隧道），由 RunMCPMode /
	// bootstrap 创建并交给 Bridge；upgradeToP2P/downgradeToRelay 切 P2P 来源。
	dgramMux *helpDatagramMux
	// frontendCaps 是持有前端页面的进程声明的流能力位（并入 tool hello），见 Config.FrontendCapabilities。
	frontendCaps []string

	// nodes 非 nil 表示自动模式（UseNodeList）：按协助码首位找节点。defaultAddr 是没有能用的列表时连的地址。
	nodes       *helpNodes
	defaultAddr string
	// stunFollowsRelay：config.STUNServer 为空时用实际连上的 relay 主机的 3478（见 p2pSTUN）。进程是自动模式时就开，
	// 与这次有没有节点列表无关：调用方这时没按默认地址推导 STUN，MCP connect 带了 server、拿不到家目录时也要靠它。
	stunFollowsRelay bool
	// node 是最近一次成功加入所在的列表节点（证书按列表严格比对连上的；自动模式 MCP 进程里带 server 的 connect 是证书
	// 按列表放行的，见 HelpMCPBootstrap.connectLocked）；连的是默认地址、TOFU 时为 nil。展示和升级链接按它来（spec 6.6、6.7）。
	node *directory.Node
	// learn 非 nil 时不选节点，只学列表（显式模式，或自动模式 MCP 进程里带 server 的 connect；spec 6.1、6.5）：
	// 加入时带上列表位置，收下 relay 转发的列表，证书属于列表节点、连的又不是它的列表地址时记为本机专用地址
	// （dirManager.Learn）。nodes 非 nil 时不用它。
	learn *dirManager
	// learned 是最近一次加入时 learn 认出的列表节点（relay 出示的证书属于它），没认出时为 nil。
	learned *directory.Node
	// selfUpdate 非 nil 时启用自升级（--self-update）：加入成功后把 relay 的 UpdateInfo 交给
	// 它下载暂存。help 只暂存不切换（下次启动生效），见 cmd/remote。
	selfUpdate *selfupdate.Runner
}

// NewHelpMode 创建协助模式
func NewHelpMode(cfg *Config, code, listenAddr string) *HelpMode {
	redactCode(normalizeCode(code)) // 错误信息里可能带回来（spec 6.8）
	return &HelpMode{
		client:       NewClient(cfg),
		code:         normalizeCode(code),
		listenAddr:   listenAddr,
		minProto:     cfg.MinProto,
		frontendCaps: cfg.FrontendCapabilities,
	}
}

// NewHelpModeMCP 创建 MCP stdio 模式的协助模式（无 SSH 监听）
func NewHelpModeMCP(cfg *Config, code string) *HelpMode {
	redactCode(normalizeCode(code))
	return &HelpMode{
		client:       NewClient(cfg),
		code:         normalizeCode(code),
		mcpStdio:     true,
		minProto:     cfg.MinProto,
		frontendCaps: cfg.FrontendCapabilities,
	}
}

// SetSelfUpdate 注入自升级执行器（--self-update）；必须在 Run 之前调用。
func (h *HelpMode) SetSelfUpdate(r *selfupdate.Runner) { h.selfUpdate = r }

// Join 失败的公开文案。relay 出于防协助码枚举的考虑，对多数内部失败只回统一的
// "join failed"，客户端无法区分「码错 / 已过期 / 对端离线 / 已有协助端」。这里把可能
// 原因并列提示，避免用户误以为只有码错一种可能。
var (
	// ErrJoinFailed join 被拒（原因未知）。
	ErrJoinFailed = errors.New("连接失败：协助码错误或已失效、被协助端未在线，或该协助码已有另一个协助端在连接。请核对协助码，并确认对端 share 仍在等待")
	// ErrSessionBusySameAddr relay 明确下发「已有协助端，且与本次连接来自同一来源地址」。
	ErrSessionBusySameAddr = errors.New("该协助码已有协助端在连接（与当前连接来自同一地址，通常是本机另一个客户端或网页未断开）。同一协助码同时只允许一个协助端，请先在已连接的协助端断开后重试")
	// ErrJoinUnavailable 服务端暂停接受新的加入：对所有 join 一律回 proto.ErrJoinUnavailable
	// （不论协助码对错，不给枚举信号），与码和被协助端无关，稍后重试即可。文案刻意不含
	// join failed / 拒绝 / timeout 之类的词——错误经 MCP 传给界面时只剩文本，那些词会被
	// 文本分类归成协助码错误或网络问题。
	ErrJoinUnavailable = errors.New("服务暂时不可用，请稍后重试")
)

// joinFailureError 把 JoinResponse.Error 映射为面向用户的错误。被 relay 封禁最先判：
// 返回 proto.ErrBlocked，不归入 join 失败，免得被当成协助码错误。relay 明确下发
// 「同源地址已有协助端」时用专用文案；暂停接受新的加入时（对所有 join 一律回同一
// 标记，见 proto.ErrJoinUnavailable）用「稍后重试」，同样不归入 join 失败。其余（含
// 旧 relay 的统一 "join failed"）都用并列原因提示，防止用户只怀疑协助码。
func joinFailureError(respErr string) error {
	switch respErr {
	case proto.BlockedMessage:
		return proto.ErrBlocked
	case proto.ErrJoinSessionBusySameAddr:
		return ErrSessionBusySameAddr
	case proto.ErrJoinUnavailable:
		return ErrJoinUnavailable
	}
	return ErrJoinFailed
}

// join 向 relay 发 JoinRequest 并等待 JoinResponse；返回 resp 或 error。
// 不打印 stdout，让调用方决定输出。
func (h *HelpMode) join() (*proto.JoinResponse, error) {
	return h.joinWithProof(nil)
}

// isJoinRejected 判断 join 是否被 relay 拒绝（码不存在、被协助端不在线、已有协助端等），
// 区别于连不上 relay、读写出错。被拒的 join relay 会累计失败次数，其中码不对的还按来源 IP
// 计分，重试方要节制。封禁（proto.ErrBlocked）不算在内，调用方另行处理；服务暂停
// （ErrJoinUnavailable）也不算——relay 对暂停期间的每次加入都回同一句话，没有为它计失败，
// 重连循环按普通失败退避即可。
func isJoinRejected(err error) bool {
	return errors.Is(err, ErrJoinFailed) || errors.Is(err, ErrSessionBusySameAddr)
}

// joinWithProof 同 join，附带续会话证明（nil 即普通 join）。relay 原样转给 share，
// 由 share 判断这次加入的是不是正在和它跑 P2P 的那个协助端（见 proto.P2PResumeProof）。
func (h *HelpMode) joinWithProof(proof *proto.P2PResumeProof) (*proto.JoinResponse, error) {
	req := &proto.JoinRequest{Code: h.code, Version: version.Info(), Host: sysinfo.Summary(), SupportsUpdateNotice: true, SupportsCanonicalCode: true, ResumeProof: proof, Caps: h.client.relayCapsDeclaration()}
	if dm := h.listManager(); dm != nil {
		// 带上缓存的列表位置：relay 手里的列表更新时随加入成功的响应下发。显式模式也带，好收下列表（spec 6.1）。
		serial, keySerial := dm.Position()
		req.DirectorySerial, req.DirectoryKeySerial = &serial, keySerial
	}
	// 设备标识（由本机持久 ClientID 和这个 relay 的证书指纹单向派生，不是原文，见 helpDeviceID）：relay 据此
	// 按设备计 join 失败、按设备封禁，同一出口后面的其他设备不受牵连。ClientID 落不了盘时不带，relay 退回按
	// 身份串加来源计。
	req.ClientID = helpDeviceID(h.client.peerFingerprint())
	if err := h.client.SendMessage(proto.MsgJoinRequest, req); err != nil {
		return nil, err
	}
	// relay 收下 JoinRequest 却不应答（进程假死、被中间盒吞掉）时，裸 ReadMessage 会
	// 永久阻塞。MCP 里这一步在 connectMu 之内，一次挂死就让后续所有 connect 排队卡住。
	msg, err := h.client.readReply("加入应答")
	if err != nil {
		return nil, err
	}
	if msg.Type != proto.MsgJoinResponse {
		return nil, fmt.Errorf("unexpected response: %s", msg.Type)
	}
	var resp proto.JoinResponse
	if err := proto.DecodePayload(msg, &resp); err != nil {
		return nil, err
	}
	if !resp.Success {
		return nil, joinFailureError(resp.Error)
	}
	h.relayDgram.Store(resp.Datagram)
	// 同 ShareMode.register：收到应答只说明那一刻 relay 发来的数据还过得来，确认之后还收得到再报「已连接」。
	// 不通就当这次加入失败（调用方会关掉连接，relay 随即腾出协助端的位置），auto 模式下 TCP 收不到数据时
	// joinVia 优先用 QUIC 再加入一次。
	if err := h.client.probeDownlink(downlinkProbeTimeout); err != nil {
		return nil, err
	}
	switch {
	case h.nodes != nil:
		h.nodes.dm.Offer(resp.Directory, "relay "+h.client.serverAddr())
	case h.learn != nil:
		h.learned = h.learn.Learn(resp.Directory, h.client.serverAddr(), h.client.peerFingerprint())
	}
	h.adoptCanonicalCode(resp.Code)
	h.client.setRelaySTUN(resp.STUNServers)
	return &resp, nil
}

// listManager 返回加入时带列表位置用的管理器：自动模式是 nodes 的，只学列表时是 learn，都没有时为 nil。
func (h *HelpMode) listManager() *dirManager {
	if h.nodes != nil {
		return h.nodes.dm
	}
	return h.learn
}

// adoptCanonicalCode 采纳 relay 返回的规范码：会话密钥由两端各自用码派生，help 端
// 手打小写时必须改用 relay 实际匹配上的码（share 端总是用 relay 下发的原码），否则
// 两端密钥不一致，所有工具报认证失败。仅当与输入码只差大小写时采纳（防恶意 relay
// 偷换码）；未回该字段（旧 relay，可能发大小写混合码）时保持输入码原样。
func (h *HelpMode) adoptCanonicalCode(returned string) {
	if returned == "" || returned == h.code {
		return
	}
	if !strings.EqualFold(returned, h.code) {
		fmt.Fprintln(stderrLog(), "[警告] 服务端返回的规范码与输入码差异不止大小写，继续用输入码")
		return
	}
	h.code = returned
	fmt.Fprintln(stderrLog(), "（已按服务端返回的规范码建立会话：输入的码按大写匹配）")
}

// updateNotices 根据 relay 下发的最新版本，分别检查本机与被协助端是否需要升级。
// 被协助端的下载链接按其身份串推断平台（老用户多在被协助端，这条最有用）；
// 推断不出平台时退回 Release 页。relay 未下发时两者都为 nil。node 是所在的列表节点（见 HelpMode.node）：
// 第三方节点下发的链接不用，换成内置的官方地址（updateLinks，spec 6.6）。
func updateNotices(resp *proto.JoinResponse, node *directory.Node) (self, peer *update.Notice) {
	downloadURL, releasePage := updateLinks(node, resp.UpdateInfo)
	if n, ok := update.CheckSelf(version.Info(), resp.LatestVersion, downloadURL, releasePage); ok {
		self = &n
	}
	if n, ok := update.CheckPeer(resp.PeerVersion, resp.PeerHost, resp.LatestVersion, downloadURL, releasePage); ok {
		peer = &n
	}
	return self, peer
}

// printJoined 打印加入成功后的提示：对端信息、会话 ID、本机与被协助端的升级提示（链接按所在节点取，见 updateNotices）。
func (h *HelpMode) printJoined(out io.Writer, resp *proto.JoinResponse) {
	fmt.Fprintln(out, "已连接到被协助端！")
	fmt.Fprintf(out, "本机标识: %s\n", sysinfo.Summary())
	if resp.PeerVersion != "" {
		fmt.Fprintf(out, "对端版本: %s\n", resp.PeerVersion)
	}
	if resp.PeerHost != "" {
		fmt.Fprintf(out, "对端标识: %s\n", resp.PeerHost)
	}
	fmt.Fprintf(out, "会话ID: %s\n", resp.SessionID)
	if resp.DeprecatedNotice != "" {
		fmt.Fprintf(out, "\n[警告] %s\n", resp.DeprecatedNotice)
	}
	self, peer := updateNotices(resp, h.node)
	if self != nil {
		fmt.Fprintf(out, "\n[提示] %s\n", self)
	}
	if peer != nil {
		fmt.Fprintf(out, "\n[提示] %s\n", peer.PeerString())
	}
}

// Run 运行协助模式
func (h *HelpMode) Run() error {
	if h.selfUpdate != nil {
		go h.selfUpdate.Run(context.Background())
	}
	resp, err := h.connectAndJoin()
	if err != nil {
		return err
	}
	defer h.client.Close()
	// 自升级：第三方节点下一律不提供可执行信息（见 selfUpdateInfo）。help 只暂存不切换，
	// 在加入成功后把 relay 的公告交给执行器即可（下载在后台进行，下次启动生效）。
	if h.selfUpdate != nil {
		h.selfUpdate.Offered(selfUpdateInfo(h.node, resp.UpdateInfo))
	}

	{
		// mcp-stdio 模式下所有 user-facing 输出走 stderr，避免污染 MCP JSON-RPC 帧流；都再写一份到日志文件（spec 6.8）
		out := stdoutLog()
		if h.mcpStdio {
			out = stderrLog()
		}
		printf := func(f string, args ...any) { fmt.Fprintf(out, f, args...) }

		h.printJoined(out, resp)

		// MCP stdio 模式：跳过 SSH 监听，直接运行工具通道
		if h.mcpStdio {
			fmt.Fprintln(stderrLog(), "MCP stdio 模式：跳过 SSH 监听")
			return h.RunMCPMode(context.Background())
		}

		printf("本地监听: %s\n", h.listenAddr)

		// 尝试 P2P 直连
		p2pMode := p2p.ParseP2PMode(h.client.config.P2PMode)
		if server := h.client.serverAddr(); lanSkipsP2P(p2pMode, server) {
			// 显式模式在连接前已按 --server 判断过（cmd/remote）；自动模式要连上才知道连的是哪台、用的哪个地址。
			fmt.Fprintf(stderrLog(), "P2P: relay %s 是私网或本机地址，relay 已 LAN 直连，跳过 P2P（auto→disabled；如需强制用 --p2p required）\n", server)
			p2pMode = p2p.P2PModeDisabled
		}
		if p2pMode != p2p.P2PModeDisabled {
			tunnel, err := h.negotiateP2P(p2pMode, resp.SessionID)
			if err != nil {
				if p2pMode == p2p.P2PModeRequired {
					return fmt.Errorf("P2P 连接失败: %w", err)
				}
				log.Printf("P2P negotiation failed, falling back to relay: %v", err)
			}
			if tunnel != nil {
				printf("\n在另一个终端运行:  ssh -p %s user@127.0.0.1\n", getPort(h.listenAddr))
				return h.handleTunnelP2P(tunnel)
			}
		}

		// relay 模式
		h.client.ResetDecoder() // P2P 协商超时会导致 json.Decoder 缓存错误
		printf("\n在另一个终端运行:  ssh -p %s user@127.0.0.1\n", getPort(h.listenAddr))
		return h.handleTunnel()
	}
}

// lanSkipsP2P 报告是否因 relay 在私网/本机（standalone / 同 LAN）而跳过 P2P：relay 已是 LAN 直连，P2P 多余，
// standalone 还不启 STUN、打洞必然超时。只改 auto，required 尊重用户的意思。server 是实际连着的 relay 地址：
// 自动模式下连上之后才知道（spec 6.4），显式模式下就是指定的那个。
func lanSkipsP2P(mode p2p.P2PMode, server string) bool {
	return mode == p2p.P2PModeAuto && IsLANServer(server)
}

// newHelpP2PManager 建 help 端的 P2P manager。变量以便测试看到传进去的 STUN 地址。
var newHelpP2PManager = p2p.NewP2PManager

// negotiateP2P 尝试 P2P 直连协商
func (h *HelpMode) negotiateP2P(mode p2p.P2PMode, sessionID string) (*p2p.UDPTunnel, error) {
	mgr := newHelpP2PManager(mode, h.p2pSTUN(), h.client.config.BindIP)
	mgr.SetAuthCode(h.code)
	mgr.SetSTUNCandidates(h.client.relaySTUNServers())
	mgr.SetRelayConn(h.client)

	resultCh, err := mgr.Start(sessionID, false)
	if err != nil {
		return nil, err
	}

	select {
	case result := <-resultCh:
		return result.Tunnel, result.Err
	default:
	}

	fmt.Fprintln(stdoutLog(), "正在尝试 P2P 直连...")

	negotiationTimeout := 12 * time.Second
	if mode == p2p.P2PModeRequired {
		negotiationTimeout = 32 * time.Second
	}
	h.client.SetReadDeadline(time.Now().Add(negotiationTimeout))

	peerReady := false
	for !peerReady {
		msg, err := h.client.ReadMessage()
		if err != nil {
			h.client.SetReadDeadline(time.Time{})
			if isNetTimeout(err) {
				mgr.Close()
				if mode == p2p.P2PModeRequired {
					return nil, fmt.Errorf("P2P 协商超时：对端未响应")
				}
				fmt.Fprintln(stdoutLog(), "P2P 协商超时，回退到中转模式")
				return nil, nil
			}
			mgr.Close()
			return nil, err
		}
		switch msg.Type {
		case proto.MsgPeerAddrReady:
			var ready proto.PeerAddrReady
			if err := proto.DecodePayload(msg, &ready); err == nil {
				mgr.HandlePeerAddrReady(&ready)
			}
			peerReady = true
		case proto.MsgHeartbeat:
		case proto.MsgError:
			h.client.SetReadDeadline(time.Time{})
			var errMsg proto.ErrorMessage
			proto.DecodePayload(msg, &errMsg)
			mgr.Close()
			return nil, fmt.Errorf("server error: %s", errMsg.Message)
		}
	}

	h.client.SetReadDeadline(time.Time{})

	result := <-resultCh
	if result.Tunnel != nil {
		fmt.Fprintln(stdoutLog(), result.Tunnel.Describe()+"已建立！")
	} else if result.Err == nil {
		fmt.Fprintln(stdoutLog(), "P2P 打洞超时，回退到中转模式")
		mgr.Close()
	} else {
		mgr.Close()
	}
	return result.Tunnel, result.Err
}

// handleTunnelP2P 通过 P2P 隧道处理本地监听
func (h *HelpMode) handleTunnelP2P(tunnel *p2p.UDPTunnel) error {
	defer tunnel.Close()

	listener, err := net.Listen("tcp", h.listenAddr)
	if err != nil {
		return fmt.Errorf("failed to listen: %w", err)
	}
	defer listener.Close()

	var currentConn net.Conn
	var connMu sync.Mutex
	tunnelDone := make(chan error, 1)

	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := tunnel.Read(buf)
			if err != nil {
				tunnelDone <- err
				listener.Close()
				return
			}
			if n == 0 {
				continue
			}
			connMu.Lock()
			conn := currentConn
			connMu.Unlock()
			if conn != nil {
				if _, err := conn.Write(buf[:n]); err != nil {
					connMu.Lock()
					currentConn = nil
					connMu.Unlock()
					conn.Close()
				}
			}
		}
	}()

	for {
		fmt.Fprintf(stdoutLog(), "\n等待本地SSH连接，通道：%s... (ssh -p %s user@127.0.0.1)\n", tunnel.Describe(), getPort(h.listenAddr))

		localConn, err := listener.Accept()
		if err != nil {
			select {
			case tunnelErr := <-tunnelDone:
				return tunnelErr
			default:
			}
			return err
		}

		fmt.Fprintln(stdoutLog(), "本地SSH连接已建立，通过 "+tunnel.Describe()+" 转发中...")

		connMu.Lock()
		currentConn = localConn
		connMu.Unlock()

		buf := make([]byte, 32*1024)
		for {
			n, err := localConn.Read(buf)
			if err != nil {
				break
			}
			if _, err := tunnel.Write(buf[:n]); err != nil {
				break
			}
		}

		connMu.Lock()
		currentConn = nil
		connMu.Unlock()
		localConn.Close()

		select {
		case err := <-tunnelDone:
			return err
		default:
			fmt.Fprintln(stdoutLog(), "SSH会话已结束 (P2P)")
		}
	}
}

// handleTunnel 处理隧道（支持多次SSH连接）
func (h *HelpMode) handleTunnel() error {
	// Start heartbeat to keep relay connection alive through NAT/firewalls
	h.client.StartHeartbeatLoop(30 * time.Second)

	listener, err := net.Listen("tcp", h.listenAddr)
	if err != nil {
		return fmt.Errorf("failed to listen: %w", err)
	}
	defer listener.Close()

	// Shared state: current local SSH connection
	var currentConn net.Conn
	var connMu sync.Mutex
	relayDone := make(chan error, 1)

	// Single long-lived goroutine: reads from relay, writes to current local SSH connection
	go func() {
		for {
			// relay 对每个心跳都回一个，太久一个字节都没收到就是连接不通了（见 readIdle）。
			msg, err := h.client.readIdle(relaySilenceTimeout)
			if err != nil {
				relayDone <- err
				listener.Close() // unblock Accept
				return
			}
			switch msg.Type {
			case proto.MsgTunnelData:
				var dataMsg proto.TunnelData
				if err := json.Unmarshal(msg.Payload, &dataMsg); err == nil {
					connMu.Lock()
					conn := currentConn
					connMu.Unlock()
					if conn != nil {
						conn.Write(dataMsg.Data)
					}
				}
			case proto.MsgError:
				var errMsg proto.ErrorMessage
				proto.DecodePayload(msg, &errMsg)
				relayDone <- fmt.Errorf("%s", errMsg.Message)
				listener.Close() // unblock Accept
				return
			}
		}
	}()

	// Accept loop: each iteration handles one SSH session
	for {
		fmt.Fprintf(stdoutLog(), "\n等待本地SSH连接... (ssh -p %s user@127.0.0.1)\n", getPort(h.listenAddr))

		localConn, err := listener.Accept()
		if err != nil {
			select {
			case relayErr := <-relayDone:
				return relayErr
			default:
			}
			return err
		}

		fmt.Fprintln(stdoutLog(), "本地SSH连接已建立，开始转发流量...")

		connMu.Lock()
		currentConn = localConn
		connMu.Unlock()

		// Read from local SSH, send to relay (blocks until SSH closes)
		buf := make([]byte, 32*1024)
		for {
			n, err := localConn.Read(buf)
			if err != nil {
				break
			}
			dataMsg := &proto.TunnelData{Data: buf[:n]}
			if err := h.client.SendMessage(proto.MsgTunnelData, dataMsg); err != nil {
				break
			}
		}

		connMu.Lock()
		currentConn = nil
		connMu.Unlock()
		localConn.Close()

		// Check if relay is still alive
		select {
		case err := <-relayDone:
			return err
		default:
			fmt.Fprintln(stdoutLog(), "SSH会话已结束")
		}
	}
}

func normalizeCode(code string) string {
	return strings.Map(func(r rune) rune {
		if r == '-' || r == ' ' || r == '_' {
			return -1
		}
		return r
	}, code)
}

func getPort(addr string) string {
	if idx := strings.LastIndex(addr, ":"); idx >= 0 {
		return addr[idx+1:]
	}
	return addr
}
