package androidshare

import (
	"context"
	"time"

	"github.com/remote-assist/tool/internal/client"
	"github.com/remote-assist/tool/internal/p2p"
	"github.com/remote-assist/tool/internal/proto"
)

const p2pModeHeaderTimeout = 8 * time.Second

// startP2P 在收到 MsgSessionReady 后于后台发起 P2P 局域网/NAT 直连打洞（ModeAuto）。
// 失败时静默留在中继，绝不影响现有会话；直连成功后在统一临界区内无缝切换 daemon 出口与数据报。
func (h *Host) startP2P(parentCtx context.Context, relayConn RelayConn, sessionID string) {
	if h.cfg.DisableP2P || sessionID == "" {
		return
	}
	serverAddr := relayConn.ServerAddr()
	if serverAddr == "" {
		// 内存单测无真实中继地址时不拉起真实 UDP socket
		return
	}

	h.mu.Lock()
	code := h.code
	stunServers := append([]string(nil), h.stunServers...)
	h.mu.Unlock()

	h.p2pMu.Lock()
	oldMgr, oldTun, oldDone := h.p2pMgr, h.p2pTunnel, h.p2pDone
	h.p2pEpoch++
	epoch := h.p2pEpoch
	doneCh := make(chan struct{})
	h.p2pMgr = nil
	h.p2pTunnel = nil
	h.p2pSwappedConn = nil
	h.p2pPending = nil
	h.p2pDone = doneCh
	h.p2pDirect.Store(false)
	h.p2pMu.Unlock()

	closeP2PResources(oldMgr, oldTun, oldDone)

	stunAddr := client.RelaySTUNAddr(serverAddr)
	go func() {
		mgr := p2p.NewP2PManager(p2p.P2PModeAuto, stunAddr, "")
		var tunnel *p2p.UDPTunnel
		defer func() {
			h.clearP2PIf(epoch, mgr, tunnel)
			if tunnel != nil {
				_ = tunnel.Close()
			}
			mgr.Close()
		}()

		mgr.SetRelayConn(relayConn)
		if code != "" {
			mgr.SetAuthCode(code)
		}
		if len(stunServers) > 0 {
			mgr.SetSTUNCandidates(stunServers)
		}
		resultCh, err := mgr.Start(sessionID, true)
		if err != nil {
			return
		}

		// 挂载 manager 并回放在 Start 初始化期间已提前到达的对端地址
		h.p2pMu.Lock()
		if h.p2pEpoch != epoch {
			h.p2pMu.Unlock()
			return
		}
		h.p2pMgr = mgr
		pending := h.p2pPending
		h.p2pPending = nil
		h.p2pMu.Unlock()

		if pending != nil {
			mgr.HandlePeerAddrReady(pending)
		}

		var res p2p.P2PResult
		var ok bool
		select {
		case res, ok = <-resultCh:
		case <-doneCh:
			return
		case <-parentCtx.Done():
			return
		}
		if !ok || res.Tunnel == nil {
			return
		}

		tunnel = res.Tunnel
		h.p2pMu.Lock()
		if h.p2pEpoch != epoch {
			h.p2pMu.Unlock()
			return
		}
		h.p2pTunnel = tunnel
		h.p2pMu.Unlock()

		toolMode, _, err := client.ReadModeHeaderTimeout(tunnel, p2pModeHeaderTimeout)
		if err != nil || !toolMode {
			return
		}

		h.serveToolOverP2P(tunnel, epoch, relayConn)
	}()
}

func (h *Host) handlePeerAddrReady(msg *proto.Message) {
	var pa proto.PeerAddrReady
	if err := proto.DecodePayload(msg, &pa); err != nil {
		return
	}
	h.p2pMu.Lock()
	mgr := h.p2pMgr
	if mgr == nil {
		cp := pa
		h.p2pPending = &cp
	}
	h.p2pMu.Unlock()
	if mgr != nil {
		mgr.HandlePeerAddrReady(&pa)
	}
}

func (h *Host) endP2P() {
	h.p2pMu.Lock()
	h.p2pEpoch++
	mgr, tun, done := h.p2pMgr, h.p2pTunnel, h.p2pDone
	h.p2pMgr = nil
	h.p2pTunnel = nil
	h.p2pSwappedConn = nil
	h.p2pPending = nil
	h.p2pDone = nil
	h.p2pDirect.Store(false)
	h.p2pMu.Unlock()
	closeP2PResources(mgr, tun, done)
}

func (h *Host) clearP2PIf(epoch uint64, mgr *p2p.P2PManager, tun *p2p.UDPTunnel) {
	h.p2pMu.Lock()
	if h.p2pEpoch == epoch {
		if mgr != nil && h.p2pMgr == mgr {
			h.p2pMgr = nil
		}
		if tun != nil && h.p2pTunnel == tun {
			h.p2pTunnel = nil
		}
	}
	h.p2pMu.Unlock()
}

func closeP2PResources(mgr *p2p.P2PManager, tun *p2p.UDPTunnel, done chan struct{}) {
	if done != nil {
		select {
		case <-done:
		default:
			close(done)
		}
	}
	if tun != nil {
		_ = tun.Close()
	}
	if mgr != nil {
		mgr.Close()
	}
}

func (h *Host) p2pEpochValid(epoch uint64) bool {
	h.p2pMu.Lock()
	defer h.p2pMu.Unlock()
	return h.p2pEpoch == epoch
}

func (h *Host) serveToolOverP2P(tunnel *p2p.UDPTunnel, epoch uint64, relayConn RelayConn) {
	pc := client.NewP2PConn(tunnel)
	directP2P := tunnel.Path() == proto.P2PPathDirect

	defer func() {
		if h.restoreDaemonToRelay(epoch, pc, relayConn) {
			h.emitAudit("info", "P2P 直连通道已关闭，自动切回中继")
		}
	}()

	for {
		msg, err := pc.ReadMessage()
		if err != nil {
			return
		}
		if !h.p2pEpochValid(epoch) {
			return
		}
		switch msg.Type {
		case proto.MsgHeartbeat:
			// 回复 pong：向控制端证实双向通道畅通，控制端随后会将工具请求切至 P2P
			if err := pc.SendMessage(proto.MsgHeartbeat, &proto.Heartbeat{Timestamp: time.Now().Unix()}); err != nil {
				return
			}
		case proto.MsgToolHello:
			// 工具密钥已在 relay 完成握手，忽略隧道上的 ToolHello 防止注入或轮换密钥
			continue
		case proto.MsgToolReq, proto.MsgToolCancel, proto.MsgDeskReport:
			if directP2P {
				if h.swapDaemonToP2P(epoch, pc) {
					h.emitAudit("info", "已切换至 "+tunnel.Describe()+"（局域网/直连低延迟模式）")
				}
			}
			h.mu.Lock()
			d := h.daemon
			h.mu.Unlock()
			if d != nil {
				cp := *msg
				d.Inject(&cp)
			}
		}
	}
}

// swapDaemonToP2P 在统一临界区（固定锁序 p2pMu -> mu）内校验 epoch、检查当前活跃会话并切换 daemon 出口。
// 若本次确由非 pc 切换为 pc 则返回 true。
func (h *Host) swapDaemonToP2P(epoch uint64, pc *client.P2PConn) bool {
	h.p2pMu.Lock()
	defer h.p2pMu.Unlock()
	if h.p2pEpoch != epoch || h.p2pSwappedConn == pc {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.daemon == nil || !h.daemonSess.Active() {
		return false
	}
	h.daemon.SwapConn(pc, h.daemonSess)
	if h.daemonSess.DeskDatagram {
		h.daemon.SetDatagram(pc)
	}
	h.p2pSwappedConn = pc
	h.p2pDirect.Store(true)
	return true
}

// restoreDaemonToRelay 在统一临界区（固定锁序 p2pMu -> mu）内将 daemon 出口切回中继连接，
// 彻底避免与 relay 重握手 ensureDaemon 交错导致旧密钥覆写新密钥。
func (h *Host) restoreDaemonToRelay(epoch uint64, pc *client.P2PConn, relayConn RelayConn) bool {
	h.p2pMu.Lock()
	defer h.p2pMu.Unlock()
	if h.p2pEpoch != epoch || h.p2pSwappedConn != pc {
		return false
	}
	h.p2pSwappedConn = nil
	h.p2pDirect.Store(false)

	h.mu.Lock()
	defer h.mu.Unlock()
	if h.daemon == nil || !h.daemonSess.Active() || h.conn != relayConn {
		return false
	}
	h.daemon.SwapConn(relayConn, h.daemonSess)
	if h.daemonSess.DeskDatagram && relayConn.SupportsDatagram() {
		h.daemon.SetDatagram(relayConn)
	} else {
		h.daemon.SetDatagram(nil)
	}
	return true
}
