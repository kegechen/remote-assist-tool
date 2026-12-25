package client

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/remote-assist/tool/internal/mcp"
	"github.com/remote-assist/tool/internal/proto"
)

// inboundSink help 端 dispatch 投递 ToolResp/ToolStream 的契约（mcp.Bridge 实现之）
type inboundSink interface {
	HandleInbound(msg *proto.Message)
}

// peerGoneError 把 relay 推来的 MsgError 翻译成「本次会话已经没了」的错误；不属于这
// 一类时返回 nil，调用方按普通日志处理即可。
//
// help 端两条读循环过去都只是把 MsgError 打条日志就接着读。可这两个码之后，这条 relay
// 连接上再也不会有工具响应了——PEER_RECONNECTED 之后 relay 会立刻关连接，
// PEER_DISCONNECTED 之后被协助端已经不在。不拆会话的代价是 doConnect 里的
// b.activeTarget 还留着，下一次同参数 connect 命中幂等分支、返回一个指向死会话的
// connected=true，此后每个工具调用都只能干等超时，且永远自愈不了。
func peerGoneError(msg *proto.Message) error {
	var errMsg proto.ErrorMessage
	if err := proto.DecodePayload(msg, &errMsg); err != nil {
		return nil
	}
	switch errMsg.Code {
	case proto.ErrCodePeerDisconnected:
		return fmt.Errorf("peer_gone: 被协助端已断开连接，请重新 connect")
	case proto.ErrCodePeerReconnected:
		return fmt.Errorf("peer_gone: 被协助端连接已更新（重启或热升级），请重新 connect")
	}
	return nil
}

// dispatchHelpToolMessage 工具消息分流；返回 true 表示已消费
func dispatchHelpToolMessage(msg *proto.Message, b inboundSink) bool {
	switch msg.Type {
	case proto.MsgToolResp, proto.MsgToolStream, proto.MsgToolHelloAck:
		if b != nil {
			b.HandleInbound(msg)
		}
		return true
	}
	return false
}

// handshakeTool 工具通道握手；返回 session_key 与失败原因。
// 等待 HelloAck 期间会跳过非相关消息（PeerAddrReady、Heartbeat 等），
// 防止 relay 主动推的 P2P 寻址通知抢先到达打断握手。
func (h *HelpMode) handshakeTool() (proto.Session, error) {
	return h.handshakeToolCapturing(nil)
}

// handshakeToolCapturing 同 handshakeTool，但把握手窗口内到达的 PeerAddrReady 交给
// capture 而不是丢弃。
//
// 这条消息**绝不能丢**：relay 对每次 PeerAddrAdvertise 只推送一次，且只推给对端
// （server.go handlePeerAddrAdvertise → UpdatePeerAddr → sendPeerAddrReady(update.Peer)）。
// share 会在收到 help 的 ToolHello 之前就完成 advertise，所以对端地址正好落在这个
// 握手窗口里；丢了它 help 就永远拿不到对端地址，startHolePunching 因 peerInfo == nil
// 直接返回，P2P 静默失效——只有 LAN / 全锥形 NAT 下靠 share 的单向包才碰巧能通。
func (h *HelpMode) handshakeToolCapturing(capture func(*proto.PeerAddrReady)) (proto.Session, error) {
	relayDgram := h.relayDgram.Load()
	hello := proto.WithRelayDatagram(proto.NewHello(h.minProto, h.frontendCaps...), relayDgram)
	ack, err := h.sendHelloAwaitAck(hello, capture)
	if err != nil {
		return proto.Session{}, err
	}
	// 被不支持 Versions 的旧实现拒绝（1.0.0 仅认 "2"，0.0.x 仅认 "1"）：按降序逐级尝试
	// 兼容锚点（如 minProto="1" 时依次试 "2" -> "1"），确保放宽下限不打断 1.0.0 share。
	if proto.ShouldRetryWithFallbackAnchor(ack, h.minProto) {
		for _, anchor := range proto.FallbackAnchorVersions(h.minProto) {
			hello = proto.WithRelayDatagram(proto.NewAnchorHello(anchor, h.minProto, h.frontendCaps...), relayDgram)
			if ack, err = h.sendHelloAwaitAck(hello, capture); err != nil {
				return proto.Session{}, err
			}
			if ack.Accept || !proto.ShouldRetryWithFallbackAnchor(ack, h.minProto) {
				break
			}
		}
	}
	// hello 必须是**成功那一轮**的：会话密钥由双方 nonce 派生，用错轮次的 nonce
	// 会握手成功却密钥不符，之后每条请求 decrypt_failed。
	return h.sessionFromAck(ack, hello)
}

// sendHelloAwaitAck 发一条 Hello 并等它的 HelloAck。
// 等待期间跳过非相关消息（PeerAddrReady、Heartbeat 等），防止 relay 主动推的 P2P
// 寻址通知抢先到达打断握手。
func (h *HelpMode) sendHelloAwaitAck(hello proto.Hello, capture func(*proto.PeerAddrReady)) (proto.HelloAck, error) {
	if err := h.client.SendMessage(proto.MsgToolHello, &hello); err != nil {
		return proto.HelloAck{}, err
	}
	h.client.SetReadDeadline(time.Now().Add(15 * time.Second))
	defer h.client.SetReadDeadline(time.Time{})
	for {
		msg, err := h.client.ReadMessage()
		if err != nil {
			return proto.HelloAck{}, err
		}
		switch msg.Type {
		case proto.MsgToolHelloAck:
			var ack proto.HelloAck
			proto.DecodePayload(msg, &ack)
			return ack, nil
		case proto.MsgPeerAddrReady:
			if capture != nil {
				var ready proto.PeerAddrReady
				if err := proto.DecodePayload(msg, &ready); err == nil {
					capture(&ready)
				}
			}
			continue
		case proto.MsgHeartbeat, proto.MsgError:
			// 跳过 relay 在 Join 之后主动推送的消息，继续等 Ack
			continue
		default:
			// 其他类型也忽略（保守做法，让握手尽量稳定）
			continue
		}
	}
}

// RunMCPMode 阻塞跑 MCP stdio server 到 stdin EOF / 隧道断开。
// 调用前 h.client.Connect + Join 已完成，但工具通道握手由本函数发起。
func (h *HelpMode) RunMCPMode(ctx context.Context) error {
	key, err := h.handshakeTool()
	if err != nil {
		return fmt.Errorf("tool handshake: %w", err)
	}
	bridge := mcp.NewBridge(h.client, key)
	// 桌面流数据报（工具协议 v3）：多来源接收器（relay QUIC + 可选的 P2P 隧道）；不支持时
	// 由 mux 退避重试，不影响任何现有路径。
	h.dgramMux = newHelpDatagramMux(h.client)
	defer h.dgramMux.Close()
	bridge.SetDatagram(h.dgramMux)
	// 心跳保活：每 30s 发 Heartbeat，relay 回 echo，避免读 deadline 因空闲被触发，
	// 导致后台 goroutine 退出 → MCP 工具调用全部失效。
	h.client.StartHeartbeatLoop(30 * time.Second)
	// 后台 ReadMessage 循环，把工具消息投给 bridge
	go h.mcpReadLoop(bridge)

	srv := mcp.NewServer(bridge)
	if err := srv.Serve(ctx, os.Stdin, os.Stdout); err != nil {
		return fmt.Errorf("mcp serve: %w", err)
	}
	return nil
}

// mcpReadLoop 是 RunMCPMode 的 relay 读循环：把工具消息投给 bridge，直到隧道断开或对端没了，返回让 bridge 断开的原因。
func (h *HelpMode) mcpReadLoop(bridge *mcp.Bridge) error {
	for {
		// 读超时兜底检测隧道死亡：心跳每 30s 且 relay 回 echo，健康隧道每 30s 必有数据；取 mcpRelaySilenceTimeout
		// （容 2 个心跳周期）比原 2min 更快发现静默死亡 → 更早 Disconnect 唤醒在途调用。按多久没收到数据算（readIdle），
		// 慢链路上读一个大文件的响应不会被当成静默。
		msg, err := h.client.readIdle(mcpRelaySilenceTimeout)
		if err != nil {
			// 隧道死了：唤醒所有在途 CallTool 立即返回友好错误，不再干等兜底。
			err = fmt.Errorf("tunnel_lost: 隧道已断开（%w），请重新 connect", err)
			bridge.Disconnect(err)
			return err
		}
		if msg.Type == proto.MsgError {
			if gone := peerGoneError(msg); gone != nil {
				// 对端没了，这条连接不会再有工具响应：唤醒在途调用并关掉 relay，
				// 否则要干等读超时才发现，且 relay 端 Help 槽也一直占着。
				bridge.Disconnect(gone)
				h.client.Close()
				return gone
			}
		}
		dispatchHelpToolMessage(msg, bridge)
	}
}

// localIncompatError 握手因版本不兼容失败。文本是给命令行用户看的 LocalHint
// （"在本端加 --min-proto=1 重启"），同时保留原始错误，供 MCP bootstrap 换成
// connect 工具能照做的指引（见 mcpIncompatHint）——那里改不了启动参数。
type localIncompatError struct {
	incompat *proto.IncompatibleVersionError
}

func (e *localIncompatError) Error() string { return e.incompat.LocalHint() }
func (e *localIncompatError) Unwrap() error { return e.incompat }

// v1CompatWarning 降级到 v1 后需要让用户知道的事。stderr 与 connect 结果共用这一句。
const v1CompatWarning = "工具通道已降级到 v1 兼容模式（对端为旧版本）：" +
	"AAD 绑定、强制密文参数、抗重放均已关闭，仅应在可信网络中使用"

// mcpIncompatHint 把版本不兼容翻译成 MCP 调用方（AI agent）能照做的指引。
//
// 命令行版的 LocalHint 指向"加 --min-proto=1 重启"，可 MCP 进程由宿主托管，照做就是
// 改宿主配置、重启 MCP 服务，甚至另起进程——AI 真这么干过。这里改成指向 connect 的
// min_proto 参数：只对这一次连接生效，进程不动。
//
// 降级会关掉认证相关的防护，所以明确要求先征得用户同意；对端是 1.0.0 及以上时传了
// 也仍走 v2，说明这点能让 AI 放心地按指引重试，而不是瞎猜。
func mcpIncompatHint(e *proto.IncompatibleVersionError) string {
	// 以下两个分支目前不可达（没有低于 v1 的版本，对端无交集时 InterpretHelloAck 也
	// 不会产出空的 Got），保留为防御：新增版本后它们就会变得可达。
	peer := "未知版本"
	if e.Got != "" {
		peer = "v" + e.Got
	}
	head := fmt.Sprintf("工具协议版本不兼容：对端（%s）只支持 %s，本端要求 v%s，已拒绝本次连接。", e.PeerSide, peer, e.Want)
	// 对端明确只支持 v1、而本端要求更高：这是 GUI 自动降级的唯一触发条件。带上固定前缀
	// 标记，GUI 据此识别（见 IsLegacyPeerError），不去匹配会随改文案漂移的人话。
	if e.Got == proto.ToolProtocolVersionV1 && e.Want != proto.ToolProtocolVersionV1 {
		head = LegacyPeerMarker + head
	}
	if e.Want == proto.ToolProtocolVersionV1 {
		// 本端已经放宽到最低了，再降也没有更低的版本可降，只能升级对端。
		return head + fmt.Sprintf("请将%s升级到 1.0.0 及以上。", e.PeerSide)
	}
	return head + fmt.Sprintf("请将%s升级到 1.0.0 及以上；若暂时无法升级，"+
		"先向用户说明风险并取得同意，再调用 connect 并带上 min_proto=\"1\" 以兼容模式重试"+
		"（在当前会话中直接调用即可，不必改任何配置；兼容模式会关闭 AAD 绑定、强制密文参数与抗重放，仅限可信网络）。", e.PeerSide)
}

// LegacyPeerMarker 标在 connect 失败文案最前面：握手结果明确是「对端只支持 v1（0.0.x 旧版）」。
const LegacyPeerMarker = "[peer_legacy_v1]"

// IsLegacyPeerError 判断 connect 的失败文案是否为「对端是 0.0.x 旧版、协议版本不兼容」。
//
// 判据是固定前缀而不是子串：错误文案里还可能出现对端回传的 ErrorMsg（例如
// "对端拒绝工具通道握手：<对端原文>"），恶意对端/中继若在原文里夹带标记，不能借此
// 诱导调用方降级。标记只会由本端 mcpIncompatHint 写在 "handshake failed: " 之后的最前面。
func IsLegacyPeerError(msg string) bool {
	const prefix = "handshake failed: "
	msg = strings.TrimSpace(msg)
	if i := strings.Index(msg, prefix); i >= 0 && i <= 16 {
		msg = msg[i+len(prefix):]
	}
	return strings.HasPrefix(msg, LegacyPeerMarker)
}

// sessionFromAck 校验 share 的应答并派生本次会话。
//
// 两件事都不能省：
//   - 对端拒绝时，若它能给的最高版本低于本端底线，要翻译成可操作的提示。能加
//     --min-proto=1 的是**本端**——旧版 share 根本没有这个参数，所以提示指向本机。
//   - 对端接受时，它选定的版本同样要过本端的 minProto 闸（见 proto.InterpretHelloAck），
//     否则一条伪造的 Accept + Version:"1" 就能单方面把本端拽进无认证的 v1 会话。
func (h *HelpMode) sessionFromAck(ack proto.HelloAck, hello proto.Hello) (proto.Session, error) {
	version, err := proto.InterpretHelloAck(ack, h.minProto, proto.SideHelp, proto.SideShare)
	if err != nil {
		var incompat *proto.IncompatibleVersionError
		if errors.As(err, &incompat) {
			return proto.Session{}, &localIncompatError{incompat}
		}
		return proto.Session{}, err
	}
	if version == proto.ToolProtocolVersionV1 {
		fmt.Fprintf(stderrLog(), "[警告] %s\n", v1CompatWarning)
	}
	return proto.Session{
		Key:         proto.DeriveSessionKey(h.code, ack.NonceB64, hello.NonceB64, version),
		Version:     version,
		StreamLanes: proto.HasCapability(ack.Capabilities, proto.CapStreamLanes),
		// 这里填的是「对端（share）是否也通告了 desk_cursor」，与 DeskCursor 字段在本侧的含义
		// 并不一致：光标帧是 share 发给 help 的，真正的发送门控在 share 侧读 hello.Capabilities。
		// help 不跑 desktop_stream，本字段在本侧无人读取；填它只为两端字段语义对称、便于排障。
		DeskCursor: proto.HasCapability(ack.Capabilities, proto.CapDeskCursor),
		// 桌面流数据报：v3 + 本端 Hello 实际声明 + 对端能力位 + relay 会话数据报可用（JoinResponse.Datagram）。
		DeskDatagram: proto.HasCapability(hello.Capabilities, proto.CapDeskDatagram) &&
			proto.DeskDatagramNegotiated(version, ack.Capabilities, h.relayDgram.Load()),
		// 仅当对端显式通告了非空能力集且不包含 "input" 时，判定为只看不可控；老版本空能力集仍默认允许。
		PeerInputDisabled: len(ack.Capabilities) > 0 && !proto.HasCapability(ack.Capabilities, "input"),
	}, nil
}
