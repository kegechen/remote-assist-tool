package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/remote-assist/tool/internal/deskfec"
	"github.com/remote-assist/tool/internal/proto"
)

// Tool 单个工具的执行单元
type Tool interface {
	Name() string
	// Run 同步返回结果；若工具支持流式输出，通过 sink 推送 StreamChunk，最终 ResultJSON 可为 nil
	Run(ctx context.Context, args json.RawMessage, sink StreamSink) (json.RawMessage, error)
}

// StreamSink agent 注入的流输出通道（Dispatcher 负责把数据封成 MsgToolStream 帧）
type StreamSink interface {
	Send(stream string, data []byte) error // stream = "stdout" | "stderr" | ""
}

// Registry 名称到 Tool 的注册表
type Registry struct {
	mu    sync.RWMutex
	tools map[string]Tool
}

func NewRegistry() *Registry {
	return &Registry{tools: map[string]Tool{}}
}

func (r *Registry) Register(t Tool) {
	r.mu.Lock()
	r.tools[t.Name()] = t
	r.mu.Unlock()
}

// Dispatch 同步执行（流式工具内部用 sink 推 chunks，外部仍返回 ToolResp）
func (r *Registry) Dispatch(ctx context.Context, req *proto.ToolReq, sink StreamSink) proto.ToolResp {
	r.mu.RLock()
	t, ok := r.tools[req.Tool]
	r.mu.RUnlock()
	if !ok {
		return proto.ToolResp{ID: req.ID, OK: false, ErrorCode: "unknown_tool", ErrorMsg: fmt.Sprintf("tool %q not registered", req.Tool)}
	}
	out, err := t.Run(ctx, req.ArgsJSON, sink)
	if err != nil {
		code, msg := classifyError(err)
		return proto.ToolResp{ID: req.ID, OK: false, ErrorCode: code, ErrorMsg: msg}
	}
	return proto.ToolResp{ID: req.ID, OK: true, ResultJSON: out}
}

// classifyError 把工具返回的 error 映射到 spec §5.3 错误码
func classifyError(err error) (code, msg string) {
	s := err.Error()
	switch {
	case strings.Contains(s, "path_outside_root"):
		return "path_outside_root", s
	case strings.Contains(s, "desktop_disabled"):
		return "desktop_disabled", s
	case strings.Contains(s, "desktop_unsupported"):
		return "desktop_unsupported", s
	case strings.Contains(s, "window_unsupported"):
		return "window_unsupported", s
	case strings.Contains(s, "exec_denied"):
		return "exec_denied", s
	case strings.Contains(s, "deadline_exceeded"), strings.Contains(s, "context deadline exceeded"):
		return "deadline_exceeded", s
	case strings.Contains(s, "permission denied"):
		return "permission_denied", s
	case strings.Contains(s, "no such file"), strings.Contains(s, "file does not exist"):
		return "file_not_found", s
	default:
		return "internal_error", s
	}
}

// PTYOpenTimeout pty_open（真终端长会话）的执行上限。mcp.fallbackTimeoutFor 与之保持一致。
const PTYOpenTimeout = 24 * time.Hour

// defaultToolTimeout 给未显式带 DeadlineMs 的工具请求兜底执行上限，按工具分档：
// 元数据类快工具短兜底；exec / grep / 文件传输等可能合理长跑的给更长上限。与 host 端
// mcp.fallbackTimeoutFor 呼应，但更紧（share 端先于 host 兜底返回，避免误报 tunnel_lost）。
func defaultToolTimeout(tool string) time.Duration {
	switch tool {
	case "stat", "list_dir", "process_list", "process_kill", "tail_log", "glob", "screen_capture", "input",
		"list_windows", "focus_window",
		"pty_write", "pty_resize", "pty_close":
		return 30 * time.Second
	case "pty_open", "desktop_stream":
		// 终端会话与桌面推流都是无终止的长流，不套 5 分钟兜底；取消 / 断线由 ctx 取消与会话清理负责。
		return PTYOpenTimeout
	default:
		return 5 * time.Minute
	}
}

// MsgConn agent 与 share Client 之间的最小依赖契约（便于单测注入）
type MsgConn interface {
	SendMessage(t proto.MessageType, payload interface{}) error
	// agent 不主动 read；share 端 dispatch 把收到的 Tool 消息通过 Inject 投递
}

// Daemon share 端工具消息分发器；持有 Registry + outbound conn
type Daemon struct {
	reg  *Registry
	conn MsgConn
	// lane1 可选的第二出站通道，仅当 P2P 隧道与 relay 同时可用且会话协商了多 lane 时
	// 才非 nil。桌面推流的帧会按帧序号在两条通道间交替分发，其余消息一律走 conn。
	// 它不参与 SwapConn 的语义：conn 始终是「主出口」，lane1 只是一条附加支路，
	// 随时可以置空退回单路。
	lane1  MsgConn
	connMu sync.RWMutex // protects conn/lane1/sess for SwapConn

	// dgram 可选的 QUIC 数据报发送能力（工具协议 v3 桌面流数据报通道）。独立于 conn/lane1：
	// 始终指向到 relay 的 QUIC 连接，不随 P2P SwapConn 改变；nil 表示当前不可用。
	dgramMu sync.RWMutex
	dgram   DatagramSender

	// reportSinks 进行中的调用 ID → *chunkSink：接收 help 的 MsgDeskReport 反馈（数据报
	// 丢帧率/停摆），交给对应 sink 调 FEC 与回退可靠流。随调用创建/结束增删。
	reportSinks sync.Map

	// 换路日志限流：一条出口死掉到 SetLane1(nil) 生效之间，分流仍在继续，
	// 桌面流每帧都会换路一次。见 noteLaneSwitch。
	switchMu     sync.Mutex
	switchLogged map[uint8]laneSwitchNote
	// sess 会话密钥 + 协商出的协议版本。二者必须一起替换，理由见 proto.Session。
	sess       proto.Session
	inbound    chan *proto.Message
	cancels    sync.Map          // id -> context.CancelFunc
	replay     replayGuard       // 按调用 ID 抗重放，每把 key 一份
	OnActivity func(line string) // 可选钩子，每条工具调用完成时触发
	// OnTransfer 可选钩子：成功的文件传输分块改由它接收（见 parseTransfer），
	// 不再触发 OnActivity。未设置时传输分块照旧逐条走 OnActivity。
	OnTransfer func(TransferEvent)
	// OnDesktopUse 可选钩子：每个协助会话内，首次成功查看屏幕（screen_capture）、首次成功注入键鼠（input）
	// 时各触发一次，供 share 打印醒目提示。远程桌面的成功调用在日志/控制台里是静默的（高频），
	// 没有这个钩子被协助方就完全不知道屏幕正被查看或操控。会话换 key（新的协助端握手）后重新提示。
	OnDesktopUse func(tool string)
	deskMu       sync.Mutex
	deskSeen     map[string]bool
}

// DatagramSender 是当前会话的 QUIC 数据报发送能力（client.Client 实现）。
type DatagramSender interface {
	SendDatagram(p []byte) error
}

// SetDatagram 设置（或清空，传 nil）当前的数据报发送能力。换连接/断开时由调用方更新。
func (d *Daemon) SetDatagram(s DatagramSender) {
	d.dgramMu.Lock()
	d.dgram = s
	d.dgramMu.Unlock()
}

func (d *Daemon) datagramSender() DatagramSender {
	d.dgramMu.RLock()
	s := d.dgram
	d.dgramMu.RUnlock()
	return s
}

func NewDaemon(reg *Registry, conn MsgConn, sess proto.Session) *Daemon {
	return &Daemon{reg: reg, conn: conn, sess: sess, inbound: make(chan *proto.Message, 64)}
}

// RotateSession 用新的会话（密钥 + 协商版本）替换；用于同一 share 服务多个 help 端续连。
// 取消所有 in-flight 请求（旧 key 加密的不再有意义）。
func (d *Daemon) RotateSession(sess proto.Session) {
	d.connMu.Lock()
	same := d.sess == sess
	d.sess = sess
	d.connMu.Unlock()
	if same {
		return // 会话没变，在途请求依然有效，不该被打断
	}
	// 换 key ⟹ 新会话，抗重放窗口必须跟着重置：新会话的调用 ID 与旧会话无关，
	// 留着旧位会把合法请求误判成重放。
	d.replay.reset()
	// 新会话的协助端可能是另一个人，远程桌面的醒目提示要重新出现。
	d.deskMu.Lock()
	d.deskSeen = nil
	d.deskMu.Unlock()
	d.cancels.Range(func(k, v any) bool {
		if cancel, ok := v.(context.CancelFunc); ok {
			cancel()
		}
		return true
	})
}

// currentSession 取当前会话快照。与 conn 同锁保护：P2P 热升级会在工具调用飞行途中
// 并发替换二者，裸读会构成数据竞态。
func (d *Daemon) currentSession() proto.Session {
	d.connMu.RLock()
	defer d.connMu.RUnlock()
	return d.sess
}

// SwapConn 原子替换出站连接（relay ⇄ P2P），并按需轮换会话。
//
// sess 与当前相同时**不取消在途请求**：P2P 热升级复用 relay 握手协商出的同一个会话，
// 换的只是传输通道，正在跑的工具调用不该因此被打断。升级发生在会话中途（connect
// 之后几秒），很可能正压在用户的第一个 exec 上——这里若无条件轮换，那个调用
// 会直接以 cancelled 收场。
// 会话确实变了（重新握手，如 P2P 断开后降级回 relay）才轮换并取消在途请求，
// 因为旧 key 加密的请求已经没有意义。
func (d *Daemon) SwapConn(conn MsgConn, sess proto.Session) {
	d.connMu.Lock()
	d.conn = conn
	d.connMu.Unlock()
	d.RotateSession(sess)
}

// sendMsg sends a message via the current conn, safe for concurrent SwapConn.
func (d *Daemon) sendMsg(t proto.MessageType, payload interface{}) error {
	d.connMu.RLock()
	c := d.conn
	d.connMu.RUnlock()
	return c.SendMessage(t, payload)
}

// SetLane1 设置（或清空，传 nil）第二出站通道。调用方保证：仅在 P2P 与 relay 同时
// 可用、且当前会话是 StreamLanes 时设置；任一条路失效都要立刻清空，否则帧会写进
// 死通道。与 SwapConn 一样受 connMu 保护。
func (d *Daemon) SetLane1(c MsgConn) {
	d.connMu.Lock()
	d.lane1 = c
	d.connMu.Unlock()
}

// hasLane1 报告第二通道是否可用。lane1 与主出口是同一条连接时按「不可用」算：
// P2P 隧道刚建好、出口还没切过去的那几秒就是这个状态，此时分成两路没有收益。
func (d *Daemon) hasLane1() bool {
	d.connMu.RLock()
	defer d.connMu.RUnlock()
	return d.lane1 != nil && d.lane1 != d.conn
}

// sendLane 按 lane 选择出口。lane 0 走主出口 conn；lane 1 只有在 lane1 已设置时
// 才走它，否则退回 conn——多 lane 是纯优化，任何时刻都允许退化成单路。
// 加封在调用方按会话完成，这里只负责选路，换路不影响密文（AAD 只绑定 Lane，
// 不绑定通道本身）。
//
// 任一出口写失败时，只要另一条连接还在，就改走它重发一次：第二通道可能在两次检查
// 之间刚好死掉（P2P 隧道断开、relay 被重置）；反过来，主出口刚死而第二通道还活着
// 时，这一帧同样不该白丢。
//
// 但换路只对 lane 1 的帧启用。跨连接重发一条 lane 0 帧会让顺序不再有保证：两块
// 连接是两条独立的读循环，第 N 帧经 relay 迟到时，接收端会把它排在已经交付的
// 第 N+1 帧之后——桌面流有 GUI 层按帧头 Seq 重排，exec/pty/tail_log 没有，终端输出
// 就会错位。这些流本来就只丢一块，接收侧判 stream_incomplete 让调用方重试比交出
// 乱序内容更安全。
//
// 重发的帧 Lane 字段不变，接收端仍按原 lane 的序号记账。写失败不等于一定没送达
// （可能已写入一部分甚至全部后才报错），所以接收端可能收到重复帧：接收端按序号的
// 首次到达判重（mcp 的 streamRecv.observe 对重复序号不交付），桌面流的 GUI 重排层
// 还会按帧头 Seq 再兜一层，不会重复交付。
//
// 换路用发送前快照的备连接，不重新读 d.conn：SendMessage 期间若 SwapConn 升级了
// 主出口，重发会落到刚被换下的旧连接上。那个连接通常还没关闭（P2P 热升级后 relay
// 仍被保留为备用），写进去照样能送达；重发本就是尽力而为，不值得为此再采样一次。
func (d *Daemon) sendLane(lane uint8, t proto.MessageType, payload interface{}) error {
	d.connMu.RLock()
	c, alt := d.conn, d.lane1
	d.connMu.RUnlock()
	if alt == c {
		// P2P 隧道刚建好、出口还没切过去的那几秒（或调用方清空了 lane1），两条
		// 通道是同一条连接：分两路没有收益，也不存在「另一条路」可退。两条连接的
		// 实现都是指针（*client.Client / *client.P2PConn），按接口值比较是安全的。
		alt = nil
	}
	// 只有 lane 1 的帧允许换路重发（见函数头注释）：lane 0 上跑的是 exec/pty 这类
	// 对顺序敏感、又没有重排层的流，跨连接重发会让它们的内容错位。
	if lane != 1 || alt == nil {
		return c.SendMessage(t, payload)
	}
	err := alt.SendMessage(t, payload)
	if err == nil {
		return nil
	}
	// 换路是静默改道：不打日志的话，排障时看不出某一帧到底走了哪条路。报错时两个
	// 错误都要留下——第二通道往往才是根因（比如 P2P 侧的具体失败），只报主出口会把它吞掉。
	if berr := c.SendMessage(t, payload); berr != nil {
		return errors.Join(err, berr)
	}
	d.noteLaneSwitch(lane, err)
	return nil
}

// laneSwitchNote 是换路日志的限流状态：同一条 lane 的同一种错误多久之内不再重复打。
type laneSwitchNote struct {
	msg string
	at  time.Time
}

// noteLaneSwitch 记录「某条出口写失败、已改走另一条通道」。必须限流：lane1 死掉到
// SetLane1(nil) 生效之间，分流仍在继续，桌面流每帧都会走到这里，不限流就是十几行/秒
// 的日志刷屏，真正有用的信息反而被淹没。同一 lane 的同类错误一分钟内只打一次。
func (d *Daemon) noteLaneSwitch(lane uint8, err error) {
	now := time.Now()
	msg := err.Error()
	d.switchMu.Lock()
	if d.switchLogged == nil {
		d.switchLogged = make(map[uint8]laneSwitchNote)
	}
	if n, ok := d.switchLogged[lane]; ok && n.msg == msg && now.Sub(n.at) < time.Minute {
		d.switchMu.Unlock()
		return
	}
	d.switchLogged[lane] = laneSwitchNote{msg: msg, at: now}
	d.switchMu.Unlock()
	log.Printf("lane %d 写失败，已改走另一条通道重发: %v", lane, err)
}

// Inject share 端 dispatch 收到 MsgToolReq/MsgToolCancel 时调用。
// 非阻塞：如果 daemon 处理慢、inbound buffer 满，丢弃该消息（log warning），
// 避免回灌 share 端的主 dispatch 循环阻塞 SSH 隧道与心跳。
func (d *Daemon) Inject(msg *proto.Message) {
	select {
	case d.inbound <- msg:
	default:
		// 缓冲满不能静默丢 MsgToolReq，否则 host 永远等不到响应、干等兜底超时。
		// 解出 req.ID 回一条 server_busy 错误，让调用方立即快速失败。
		// Inject 必须保持非阻塞（见函数头注释）——sendMsg 可能阻塞（受写超时限最多 ~30s），
		// 故放 goroutine 发，绝不阻塞 share 端主 dispatch 读循环 / 心跳。
		//
		// 必须走 sendResp 而不是裸 sendMsg：握手后 host 要求每条响应都带密文
		// （明文的 ok/error_code 无从认证），裸发的 server_busy 会被判成
		// unauthenticated，真正的原因「daemon 过载」就此丢失，排障时只看得到
		// 一条误导人的鉴权错误。
		if msg.Type == proto.MsgToolReq {
			var req proto.ToolReq
			if err := proto.DecodePayload(msg, &req); err == nil {
				go d.sendResp(d.currentSession(), proto.ToolResp{ID: req.ID, OK: false, ErrorCode: "server_busy", ErrorMsg: "daemon inbound full"})
			}
		}
		log.Printf("daemon: inbound full, dropping %s", msg.Type)
	}
}

// RunLoop 直到 ctx 完成
func (d *Daemon) RunLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-d.inbound:
			switch msg.Type {
			case proto.MsgToolReq:
				go d.handleReq(ctx, msg)
			case proto.MsgToolCancel:
				var c proto.Cancel
				if err := proto.DecodePayload(msg, &c); err != nil {
					log.Printf("daemon: bad cancel payload: %v", err)
					continue
				}
				if v, ok := d.cancels.Load(c.ID); ok {
					v.(context.CancelFunc)()
				}
			case proto.MsgDeskReport:
				// 同步处理：反馈是累计计数（按差值算窗口），乱序转发会让增量失真；且逐条起
				// goroutine 在异常流量下会放大成并发压力。处理本身只是一次 AEAD + JSON 解析。
				d.handleDeskReport(msg)
			}
		}
	}
}

// isBlankArgs 判断 args 是否等于"什么都没给"。
//
// 不能只看 len == 0：ToolReq.ArgsJSON 的 tag 没有 omitempty，发送方把字段留空时线上
// 传的是 args:null，解出来是 4 字节的 "null" 而非 nil。只看长度的话，这种请求会掉进
// 解密分支报 decrypt_failed，把一次"根本没鉴权"说成"密文坏了"，排障时会指向错误的方向。
func isBlankArgs(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s == "" || s == "null"
}

// handleDeskReport 处理 help 发来的数据报反馈：解密（AAD 绑调用 ID）后交给对应的
// chunkSink 调 FEC 比例与是否切回可靠流。非本端发起/已结束的调用、验签失败的反馈静默丢弃。
func (d *Daemon) handleDeskReport(msg *proto.Message) {
	var r proto.DeskReport
	if err := proto.DecodePayload(msg, &r); err != nil {
		return
	}
	v, ok := d.reportSinks.Load(r.ID)
	if !ok {
		return
	}
	sess := d.currentSession()
	if !sess.Active() {
		return
	}
	plain, err := proto.AEADOpen(&sess.Key, r.Body, proto.DeskReportAAD(r.ID))
	if err != nil {
		return
	}
	var body proto.DeskReportBody
	if err := json.Unmarshal(plain, &body); err != nil {
		return
	}
	if sink, ok := v.(*chunkSink); ok && sink != nil {
		sink.applyDeskReport(body)
	}
}

func (d *Daemon) handleReq(parent context.Context, msg *proto.Message) {
	var req proto.ToolReq
	if err := proto.DecodePayload(msg, &req); err != nil {
		return
	}
	// 整个请求用同一份会话快照：解密入参与加密结果必须配对，中途若发生 SwapConn
	// （P2P 升级/降级）也不能让一半用旧 key、一半用新 key。版本随 key 一起快照，
	// 因而也不会出现"用新版本的 AAD 配旧版本的 key"。
	sess := d.currentSession()
	// 握手完成后 args 必须是合法密文——包括"没有参数"的调用，发送侧也会封一个 "{}"。
	// 拒绝发生在 Registry.Dispatch 之前，所以未鉴权的请求碰不到任何工具。
	if sess.Active() {
		// 空 args 一律拒绝，**不分版本**：握手之后没有合法密文就不执行任何工具。
		//
		// 这里刻意不给 v1 开口子，尽管真实 v1 的判据是 len > 0（缺 args 字段就跳过解密
		// 直接派发）。理由是那条分支合法客户端根本走不到：ToolReq.ArgsJSON 的 tag 没有
		// omitempty，任何版本的客户端经结构体序列化都必定写出 "args":null（4 字节），
		// 走的是解密分支。能造出"连 args 字段都没有"的帧的，只有手写 JSON 的注入方——
		// 于是"忠实复刻 v1"在这里等于专门为攻击者保留一条免密钥执行远端工具的路，
		// 而那正是 0a03278 / 7d92bb9 堵掉的口子。
		//
		// 收紧它不损失任何兼容性：真实 0.0.x 的无参调用发的是 args:null，在真 v1 那边
		// 本来也会失败（decrypt_failed），这里只是把错误码换成更准确的 unauthenticated。
		if isBlankArgs(req.ArgsJSON) {
			d.sendResp(sess, proto.ToolResp{ID: req.ID, OK: false, ErrorCode: "unauthenticated", ErrorMsg: "args must be AEAD-sealed after handshake"})
			return
		}
		{
			// AAD 绑定 id/tool/deadline_ms：把捕获的密文改挂到别的工具上会解密失败。
			// v1 会话下 ReqAAD 返回 nil，与 0.0.x 的加封方式一致。
			plain, err := proto.AEADOpenJSON(&sess.Key, req.ArgsJSON, sess.ReqAAD(req.ID, req.Tool, req.DeadlineMs))
			if err != nil {
				d.sendResp(sess, proto.ToolResp{ID: req.ID, OK: false, ErrorCode: "decrypt_failed", ErrorMsg: err.Error()})
				return
			}
			req.ArgsJSON = plain
		}
		// 抗重放：AAD 挡住了"改 ID 重挂"，但原样重放仍然成立（nonce 由发送方给），
		// 只能靠接收侧去重。放在解密之后，避免未认证的 ID 污染窗口。
		// v1 的发送方不保证 ID 单调，开了会误杀，故只在 v2 会话上生效。
		if sess.AntiReplay() && !d.replay.accept(req.ID) {
			log.Printf("daemon: rejected replayed tool_req id=%d tool=%s", req.ID, req.Tool)
			d.sendResp(sess, proto.ToolResp{ID: req.ID, OK: false, ErrorCode: "replayed", ErrorMsg: "duplicate or out-of-window request id"})
			return
		}
	}
	// 兜底执行上限：host 通常不发 DeadlineMs；不加 deadline 时，阻塞型 I/O（FIFO /
	// 特殊文件 / 卡死 syscall）会让工具永不返回、host 干等 2~10min 兜底且 goroutine 泄漏。
	// 按工具分档给默认 deadline，保证每个请求有界。
	timeout := time.Duration(req.DeadlineMs) * time.Millisecond
	if timeout <= 0 {
		timeout = defaultToolTimeout(req.Tool)
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	// 把会话快照放进 ctx：工具据此读能力位（如 DeskCursor 决定要不要发 RATC 光标帧）。
	// 与会话解密用的是同一份 sess 快照，不会出现"按新会话的能力发帧、却按旧 key 加密"。
	ctx = proto.WithSession(ctx, sess)
	d.cancels.Store(req.ID, context.CancelFunc(cancel))
	defer d.cancels.Delete(req.ID)
	defer func() {
		if r := recover(); r != nil {
			log.Printf("tool | %s | panic | 0ms | err:remote_panic", req.Tool)
			d.sendResp(sess, proto.ToolResp{ID: req.ID, OK: false, ErrorCode: "remote_panic", ErrorMsg: "tool panic"})
		}
	}()
	sink := &chunkSink{daemon: d, id: req.ID, active: requestWantsStream(req.ArgsJSON), dgramAllowed: !requestDisablesDatagram(req.ArgsJSON)}
	d.reportSinks.Store(req.ID, sink)
	defer d.reportSinks.Delete(req.ID)
	start := time.Now()
	// Dispatch 放 goroutine 里 race 计时器：即便工具阻塞在不响应 ctx 的 I/O，也保证 host
	// 在 deadline 内拿到响应（deadline_exceeded / cancelled），绝不让其永等。被遗弃的
	// goroutine 若跑 exec/ps 等 ctx-aware 工具会随 cancel 结束；纯阻塞 I/O 可能泄漏，属
	// 可接受代价（换取“任何请求必有返回”）。
	respCh := make(chan proto.ToolResp, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				respCh <- proto.ToolResp{ID: req.ID, OK: false, ErrorCode: "remote_panic", ErrorMsg: "tool panic"}
			}
		}()
		respCh <- d.reg.Dispatch(ctx, &req, sink)
	}()
	var resp proto.ToolResp
	select {
	case resp = <-respCh:
	case <-ctx.Done():
		code := "deadline_exceeded"
		if ctx.Err() == context.Canceled {
			code = "cancelled"
		}
		resp = proto.ToolResp{ID: req.ID, OK: false, ErrorCode: code, ErrorMsg: fmt.Sprintf("tool %s: %s (limit %s)", req.Tool, code, timeout)}
	}
	status := "ok"
	if !resp.OK {
		status = "err:" + resp.ErrorCode
	}
	// 窗口枚举/聚焦同属远程桌面能力：list_windows 会把各窗口标题（常含文档名、私信窗口名）
	// 读回，focus_window 会切换被协助方的前台窗口——都要触发被协助方的"远程桌面使用"提示，
	// 否则协助方可以在对方毫无提示的情况下翻看/切换窗口。与 screen_capture/input 一致。
	switch req.Tool {
	case "screen_capture", "input", "list_windows", "focus_window":
		if resp.OK {
			d.noteDesktopUse(sess, req.Tool)
		}
	}
	dur := time.Since(start).Milliseconds()
	// 文件传输分块交给 OnTransfer 聚合成进度，不再逐块各打一行活动和一行日志——
	// 一个几十 MB 的文件就是上百块，刷屏且淹没其他调用。失败的分块仍走常规路径，
	// 错误必须单独看得见。
	if ev, ok := d.transferEvent(&req, &resp); ok {
		d.OnTransfer(ev)
	} else {
		argsSummary := summarizeArgs(req.Tool, req.ArgsJSON)
		// 远程桌面是高频调用（每秒数次抓屏/输入）：成功的不逐条记日志/刷控制台，失败的照常显示；
		// input 的参数（按键文本）本来就不进摘要。
		// pty_write / pty_resize 是逐按键级别的高频调用，同样静默（输入内容本就不进摘要）。
		quiet := (req.Tool == "screen_capture" || req.Tool == "input" || req.Tool == "pty_write" || req.Tool == "pty_resize") && resp.OK
		if !quiet {
			log.Printf("tool | %s | %s | %dms | %s", req.Tool, argsSummary, dur, status)
		}
		if d.OnActivity != nil && !quiet {
			d.OnActivity(fmt.Sprintf("[%s] %s: %s (%dms, %s)",
				time.Now().Format("15:04:05"), req.Tool, argsSummary, dur, status))
		}
	}
	// 流式调用必须先发一个经过 AEAD 认证的结束帧，再发 ToolResp。结束帧携带最终
	// Seq，使接收侧能够区分「真的没有更多输出」和「最后一帧刚好丢了」。
	if err := sink.Finish(); err != nil {
		log.Printf("tool | %s | stream terminator send failed: %v", req.Tool, err)
	}
	if err := d.sendResp(sess, resp); err != nil {
		log.Printf("tool | %s | response send failed: %v", req.Tool, err)
	}
}

// sendResp 加封并发送一条工具响应。
//
// v2 起握手后**每一条**响应都要封，包括 ResultJSON 为空的错误响应：密文里的 MAC 是
// ok / error_code / error_msg 这些明文字段唯一的认证依据（它们都在 AAD 里）。
// 不封的话，中间人把一次成功的 read_file 改成 ok:true + result 清空，接收侧会跳过
// 解密、直接把"空结果 + 成功"交给调用方——比一次明确的失败危险得多。
//
// 空 result 归一成 "{}" 而不是留空，是为了让"封过"与"没封"在接收侧可以只按
// len(result) > 0 区分，判据简单到不会有歧义。
//
// v1 会话下保持 0.0.x 的旧行为：空 result 不封。那时的接收侧正是按 len(result) > 0
// 决定要不要解密的，这里若强行封一个 "{}"，对端会把它当成真实结果解出来。
// noteDesktopUse 本会话首次成功使用某个远程桌面工具时触发 OnDesktopUse（每个工具每会话一次）。
// sess 是该请求所属的会话：旧会话的在途请求在换 key 之后才完成时不计入，否则会把新会话的
// 「已提示」位提前占掉，新协助端第一次看屏/操控时就不再提示。钩子在锁外调用，避免打印阻塞其他请求。
func (d *Daemon) noteDesktopUse(sess proto.Session, tool string) {
	d.deskMu.Lock()
	if sess != d.currentSession() {
		d.deskMu.Unlock()
		return
	}
	first := !d.deskSeen[tool]
	if first {
		if d.deskSeen == nil {
			d.deskSeen = map[string]bool{}
		}
		d.deskSeen[tool] = true
	}
	d.deskMu.Unlock()
	if first && d.OnDesktopUse != nil {
		d.OnDesktopUse(tool)
	}
}

func (d *Daemon) sendResp(sess proto.Session, resp proto.ToolResp) error {
	if sess.Active() {
		plain := resp.ResultJSON
		if len(plain) == 0 {
			if !sess.RequireSealedResp() {
				return d.sendMsg(proto.MsgToolResp, &resp)
			}
			plain = json.RawMessage("{}")
		}
		// 密文以 JSON 字符串 base64 形式承载，保证 json.RawMessage 合法。
		wrapped, err := proto.AEADSealJSON(&sess.Key, plain, sess.RespAAD(resp.ID, resp.OK, resp.ErrorCode, resp.ErrorMsg))
		if err != nil {
			// 几乎只可能是熵源故障。宁可发一条接收侧必然拒绝的响应，也不能退回明文：
			// 那等于把工具结果原样交给 relay。
			log.Printf("daemon: seal tool_resp id=%d failed: %v", resp.ID, err)
			resp.ResultJSON = nil
		} else {
			resp.ResultJSON = wrapped
		}
	}
	return d.sendMsg(proto.MsgToolResp, &resp)
}

// chunkSink reserved for v2 streaming; v1 tools do not use sink
type chunkSink struct {
	daemon   *Daemon
	id       uint64
	seq      uint32
	laneSeq  [2]uint32 // 各 lane 独立的帧序号；Seq 在 lane 内必须连续，跨 lane 不计
	laneNext uint8     // 下一帧走哪条 lane（0/1 交替），仅多 lane 会话使用
	// sawLane1 记录本次调用是否真的往 lane 1 发过帧。只有这时 Fin 才需要声明各 lane
	// 的终值——从没走过第二通道的流，老语义（单 Fin）已经够用，也不该平白改变 AAD。
	sawLane1 bool
	active   bool
	finished bool
	mu       sync.Mutex

	// 桌面流数据报（工具协议 v3）：dgramAllowed 由请求参数 datagram!=false 决定；dgramOff 在
	// 数据报发送出错后置位，本次调用余下帧改走可靠流（单向回退：可靠流的 Seq 此前没动过，
	// 接收侧仍把它当成一次干净的可靠流）。dgramSeq 只数数据报路径的帧，与 StreamChunk.Seq 无关。
	dgramAllowed   bool
	dgramOff       atomic.Bool // 发送失败或收到 stalled 反馈后置位：余下帧单向切回可靠流
	dgramSeq       uint32
	dgramCh        chan [][]byte
	dgramDropped   atomic.Bool // 数据报队列满载丢过整帧：desktop_stream 据此立刻重建编码器出关键帧
	dgramDone      chan struct{}
	dgramErr       atomic.Bool
	dgramWasActive atomic.Bool  // 至少成功发出过一帧数据报（用于“数据报通道启用”只记一次日志）
	dgramParity    atomic.Int32 // 期望校验比例：每 32 数据片的校验片数（0 = DefaultParityShards），按帧大小等比缩放

	// 数据报反馈统计（applyDeskReport / DatagramStats 跨 goroutine 访问）。
	reportMu    sync.Mutex
	repLastOK   uint32
	repLastBad  uint32
	repSeen     bool
	repLoss     float64 // 近期坏帧率 EWMA（%）
	repClean    int     // 连续干净窗口数（用于回落 FEC）
	repHighLoss int     // 连续坏帧率 ≥50% 的窗口数（持续不降即回退可靠流）
}

// DatagramStats 是数据报通道的当前反馈快照（desktop_stream 的 ABR 据此降档）。
type DatagramStats struct {
	Active  bool    // 数据报确实在用且已收到反馈
	LossPct float64 // 近期坏帧率（0..100）
	Stalled bool    // 对端报告数据报停摆
	// Fallback 数据报曾启用过、现已回退到可靠流（发送失败 / 停摆 / 持续高丢帧）。
	Fallback bool
}

// DatagramFeedback 可选接口：流 sink 支持数据报反馈时由工具读取（desktop_stream）。
type DatagramFeedback interface {
	DatagramStats() DatagramStats
}

// DatagramDropFeedback 可选接口：数据报队列持续满载丢过整帧（读取即清）。接收端缺帧后
// 需要等下一个关键帧才能恢复解码，desktop_stream 据此立即重建编码器强制出 IDR。
type DatagramDropFeedback interface {
	TakeDatagramDrop() bool
}

// applyDeskReport 吸收 help 的数据报反馈（累计计数，取差值）：坏帧率上升调高 FEC 校验片
// 数，连续干净窗口回落；报告 Stalled 则立即把本次调用余下帧切回可靠流（单向回退）。
func (s *chunkSink) applyDeskReport(body proto.DeskReportBody) {
	// 显式 datagram:false 的调用根本没有数据报通路：旧版 help 仍可能按周期回报
	// 「数据报停摆」，绝不能因此把本调用标成回退可靠流（也不影响任何状态）。
	if !s.dgramAllowed {
		return
	}
	if body.Stalled {
		s.dgramOff.Store(true)
	}
	s.reportMu.Lock()
	defer s.reportMu.Unlock()
	s.repSeen = true
	// 报告经可靠连接到达但可能跨通道（P2P/relay 切换）迟到：累计计数比已看到的还小就是旧报告，
	// 忽略它，避免把"上一份"差值再算一遍导致坏帧率虚高或回落。
	if body.FramesOK < s.repLastOK || body.FramesBad < s.repLastBad {
		return
	}
	dOK := body.FramesOK - s.repLastOK
	dBad := body.FramesBad - s.repLastBad
	s.repLastOK, s.repLastBad = body.FramesOK, body.FramesBad
	total := int(dOK) + int(dBad)
	cur := int(s.dgramParity.Load())
	if cur <= 0 {
		cur = deskfec.DefaultParityShards
	}
	next := cur
	if total > 0 {
		loss := float64(dBad) / float64(total)
		s.repLoss = 0.6*s.repLoss + 0.4*loss*100
		// 持续一半以上帧都坏：FEC/ABR 已经救不回来了，直接回退可靠流（单向），由
		// desktop_stream 收到 Fallback 后把帧率收到可靠流上限。
		if loss >= 0.5 {
			s.repHighLoss++
			if s.repHighLoss >= 3 && !s.dgramOff.Load() {
				s.dgramOff.Store(true)
				log.Printf("tool | desktop_stream | 数据报连续 %d 窗坏帧率 ≥50%%（当前 %.0f%%），回退可靠流 (call=%d)", s.repHighLoss, loss*100, s.id)
			}
		} else {
			s.repHighLoss = 0
		}
		switch {
		case loss >= 0.25:
			next = 24
			s.repClean = 0
		case loss >= 0.08:
			if cur < 16 {
				next = 16
			}
			s.repClean = 0
		default:
			s.repClean++
			if s.repClean >= 4 && cur > deskfec.DefaultParityShards {
				next = cur / 2
				if next < deskfec.DefaultParityShards {
					next = deskfec.DefaultParityShards
				}
				s.repClean = 0
			}
		}
	}
	if next != cur {
		s.dgramParity.Store(int32(next))
	}
}

// DatagramStats 实现 agent.DatagramFeedback。
func (s *chunkSink) DatagramStats() DatagramStats {
	s.reportMu.Lock()
	seen, loss := s.repSeen, s.repLoss
	s.reportMu.Unlock()
	return DatagramStats{
		Active:  seen && !s.dgramOff.Load(),
		LossPct: loss,
		Stalled: s.dgramOff.Load(),
		// 只要本次调用允许数据报并已关闭数据报通路就算回退（含还没发出首帧就因启动
		// 停摆回退的情况：此时 dgramWasActive 仍为 false，但帧率同样必须收到 30）。
		Fallback: s.dgramAllowed && s.dgramOff.Load(),
	}
}

// 数据报发送侧参数：队列深度 2 帧（满则丢最旧），pacer 把一帧的分片分成至多 8 批、批间隔
// 1ms 摊开发送（最长约 7ms，必须小于 60fps 的 16.7ms 帧间隔，否则 pacer 长期追不上，
// 60fps 下会持续积压丢帧）。QUIC 发送队列只有 32 个数据报，SendDatagram 本身也会自然
// 限速，分批发只是把突发摊开、少撑浅队列。
const (
	dgramQueueDepth   = 2
	dgramEnqueueWait  = 600 * time.Millisecond // 队列满时最多等 pacer 腾位这么久（关键帧突发靠背压，不中途丢 P 帧）
	dgramDrainTimeout = 500 * time.Millisecond
	dgramBatchGap     = time.Millisecond
	// dgramBatchShards 每批最多几片：QUIC datagram 发送队列很浅（约 32 条），一帧上百片
	// 一次塞进去会溢出丢片（尤其关键帧突发）；按每毫秒 ≤8 片摊开（≈8000pps 短突发，
	// 远低于 relay 的 12000 突发/6000 持续 pps 限额，且每批远小于发送队列），把突发摊平。
	dgramBatchShards = 8
)

// requestDisablesDatagram 报告本次调用是否显式关闭数据报（desktop_stream 的 datagram:false）。
func requestDisablesDatagram(raw json.RawMessage) bool {
	var a struct {
		Datagram *bool `json:"datagram"`
	}
	if json.Unmarshal(raw, &a) != nil || a.Datagram == nil {
		return false
	}
	return !*a.Datagram
}

// useLanes 报告本次流是否启用多 lane：会话协商过，且 daemon 确实挂着第二条通道。
// 两条都要满足——只协商到却还没建好 P2P，帧必须继续走单路，不能凭空标 lane 1。
func (s *chunkSink) useLanes(sess proto.Session) bool {
	if !sess.StreamLanes {
		return false
	}
	return s.daemon.hasLane1()
}

// isDesktopHeartbeat 判断是否是 36B 无载荷保活心跳（RATF 头 + Unchanged 标志位 1<<2，
// 与 tools.DesktopFlagUnchanged 一致）。心跳与画面解码顺序无关，固定走可靠流。
func isDesktopHeartbeat(data []byte) bool {
	return len(data) == 36 && data[0] == 'R' && data[1] == 'A' && data[2] == 'T' && data[3] == 'F' && data[6]&(1<<2) != 0
}

func (s *chunkSink) Send(stream string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished {
		return nil
	}
	s.active = true
	sess := s.daemon.currentSession()
	// 桌面流视频帧（RATF，非光标）优先走 QUIC 数据报（工具协议 v3）：整帧 AEAD 后按 FEC
	// 分片，pacer 摊开发送。光标帧仍走可靠流（小，且 KEEP_SHAPE 依赖先后顺序）。
	isCursor := len(data) >= 4 && data[0] == 'R' && data[1] == 'A' && data[2] == 'T' && data[3] == 'C'
	// 36B 无载荷保活心跳同样走可靠流：它不参与解码顺序，走数据报既白占 FEC 份额，
	// 丢一个还会让数据报 frameSeq 出现「缺帧」假象、逼接收端无谓等下一个关键帧。
	isHeartbeat := isDesktopHeartbeat(data)
	if stream == "desktop" && !isCursor && !isHeartbeat && s.dgramAllowed && sess.DeskDatagram && sess.Active() && !s.dgramOff.Load() {
		if s.dgramErr.Load() {
			if !s.dgramOff.Swap(true) {
				log.Printf("tool | desktop_stream | 数据报发送失败，回退可靠流 (call=%d)", s.id)
			}
		} else if sender := s.daemon.datagramSender(); sender != nil {
			if s.sendDesktopDatagram(sess, sender, data) {
				return nil
			}
			// 封帧/分片失败：本次调用余下改走可靠流，并让这一帧继续落到下面发出。
			if !s.dgramOff.Swap(true) {
				log.Printf("tool | desktop_stream | 数据报封帧失败，回退可靠流 (call=%d)", s.id)
			}
		}
	}
	// 只有桌面推流这种高吞吐流吃多 lane；exec/tail_log 这类输出小而突发，分流反而
	// 增加乱序重排成本，也让排障更难看清帧到底走的哪条路。
	var lane uint8
	multi := s.useLanes(sess) && stream == "desktop"
	// RATC 光标帧固定走 lane 0，不参与双 lane 轮流分流：开启 CapDeskCursorCache 后，
	// 完整形状帧（HAS_SHAPE）与后续紧凑帧（KEEP_SHAPE）存在先后依赖，若跨两条速度不同
	// 的通道乱序到达，先到的 KEEP_SHAPE 会推进前端 curSeq 并把后到的 HAS_SHAPE 当旧帧丢弃，
	// 导致新光标形状永久丢失。RATC 体积很小，固定单 lane 天然有序且零额外延迟。
	if multi && !isCursor {
		lane = s.laneNext
		s.laneNext ^= 1
		if lane == 1 {
			s.sawLane1 = true
		}
	}
	var seq uint32
	if multi {
		seq = s.laneSeq[lane]
		s.laneSeq[lane]++
		// lane 0 的序号与 s.seq 共用（见 Finish）：两边取大，避免 fin 与后续帧撞号。
		if lane == 0 && s.laneSeq[0] > s.seq {
			s.seq = s.laneSeq[0]
		}
	} else {
		seq = s.seq
		s.seq++
		s.laneSeq[0] = s.seq
	}
	// 先把帧整体建好，AAD 直接取自它的字段——以后给 StreamChunk 添了新的明文字段
	// （或真的用起 Fin），漏进 AAD 的话是编译期看得见的改动。
	c := proto.StreamChunk{ID: s.id, Seq: seq, Lane: lane, Stream: stream, Data: data}
	// 会话取当前值而非请求开始时的快照：接收侧（mcp.Bridge.HandleInbound）同样按
	// 当前 key 解流帧，两边必须对称。换 key 会取消在途请求，所以这个窗口本就极短，
	// 真撞上时接收侧记一个空洞并把整次调用判为 stream_incomplete。
	if sess.Active() {
		if stream == "desktop" {
			s.daemon.noteDesktopUse(sess, "screen_capture")
		}
		ct, err := proto.AEADSeal(&sess.Key, data, sess.StreamAAD(c.ID, c.Seq, c.Stream, c.Fin, c.Lane, nil, nil))
		if err != nil {
			return err
		}
		c.Data = ct
	}
	return s.daemon.sendLane(lane, proto.MsgToolStream, &c)
}

// sendDesktopDatagram 把一帧桌面视频帧（36B 帧头 + 编码 payload）封成整帧密文、切成
// FEC 分片并入队 pacer。返回 true 表示本帧已由数据报路径接管（即使因队列满丢了旧帧）。
// datagramShardParams 按帧密文长度与期望校验比例选 FEC 参数：data 片只取实际需要的
// 数量（≤ DefaultDataShards），parity 按比例缩放（至少 1 片）。固定 32+8 片时每帧
// 哪怕只有 76B 也要发 40×1028B≈41KB，60fps 下等于 20Mbps 起步的恒定开销，小帧多的
// 桌面流会把上行和浅发送队列直接打爆；按需分片后 1KB 帧只发 2 片，大帧仍保持约 25%
// （或反馈调高后的）冗余。
func datagramShardParams(cipherLen, desiredParity int) (dataShards, parityShards int) {
	if desiredParity <= 0 {
		desiredParity = deskfec.DefaultParityShards
	}
	dataShards = (cipherLen + deskfec.ShardPayloadSize - 1) / deskfec.ShardPayloadSize
	if dataShards < 1 {
		dataShards = 1
	}
	if dataShards > deskfec.DefaultDataShards {
		dataShards = deskfec.DefaultDataShards
	}
	parityShards = (dataShards*desiredParity + deskfec.DefaultDataShards - 1) / deskfec.DefaultDataShards
	if parityShards < 1 {
		parityShards = 1
	}
	if parityShards > deskfec.MaxParityShards {
		parityShards = deskfec.MaxParityShards
	}
	return dataShards, parityShards
}

func (s *chunkSink) sendDesktopDatagram(sess proto.Session, sender DatagramSender, data []byte) bool {
	const overhead = 24 + 16 // XChaCha20-Poly1305：24B nonce + 16B tag
	cipherLen := len(data) + overhead
	if cipherLen > deskfec.MaxCipherLen {
		return false
	}
	desiredParity := int(s.dgramParity.Load())
	if desiredParity <= 0 {
		desiredParity = deskfec.DefaultParityShards
	}
	k, m := datagramShardParams(cipherLen, desiredParity)
	blockCount := deskfec.BlocksFor(cipherLen, k)
	seq := s.dgramSeq + 1
	sealed, err := proto.AEADSeal(&sess.Key, data, proto.DeskFrameAAD(s.id, seq, cipherLen, blockCount, k, m))
	if err != nil || len(sealed) != cipherLen {
		return false
	}
	dgs, err := deskfec.Encode(s.id, seq, sealed, k, m)
	if err != nil {
		return false
	}
	s.dgramSeq = seq
	if s.dgramCh == nil {
		s.dgramCh = make(chan [][]byte, dgramQueueDepth)
		s.dgramDone = make(chan struct{})
		go s.dgramPacer(s.dgramCh, s.dgramDone, sender)
	}
	if !s.dgramWasActive.Swap(true) {
		log.Printf("tool | desktop_stream | 数据报通道启用 (call=%d 校验=%d/%d 片, 首帧=%d+%d 片)", s.id, desiredParity, deskfec.DefaultDataShards, k, m)
	}
	// 队列满时先阻塞等 pacer 排空（背压回流到捕获循环：宁可这一瞬降帧率也不丢帧）：
	// H.264/H.265 参考链断一帧，浏览器会马赛克/卡到下一个关键帧，勉强丢旧帧反而更差。
	// pacer 正在发关键帧大帧时 SendDatagram 阻塞，队列腾空后这里自然放行；只有确实等
	// 满 dgramEnqueueWait 仍无空间才丢最旧帧兜底，并置标志让 desktop_stream 马上重建
	// 编码器出关键帧恢复参考链。
	select {
	case s.dgramCh <- dgs:
	default:
		t := time.NewTimer(dgramEnqueueWait)
		select {
		case s.dgramCh <- dgs:
			t.Stop()
		case <-t.C:
			select {
			case <-s.dgramCh:
			default:
			}
			select {
			case s.dgramCh <- dgs:
			default:
			}
			if !s.dgramDropped.Swap(true) {
				log.Printf("tool | desktop_stream | 数据报队列持续满载 %.0fms，丢弃最旧帧 (call=%d)",
					dgramEnqueueWait.Seconds()*1000, s.id)
			}
		}
	}
	return true
}

// TakeDatagramDrop 返回并清除「队列满载丢过整帧」标志（DatagramDropFeedback 可选接口）。
func (s *chunkSink) TakeDatagramDrop() bool { return s.dgramDropped.Swap(false) }

// dgramPacer 把排队的数据报帧分批摊开发送：一帧几十上百片一次全塞进 QUIC 发送队列会
// 瞬间打满浅队列/触发丢包，分批加小间隔把突发摊到 ~20ms 内。
func (s *chunkSink) dgramPacer(ch <-chan [][]byte, done chan<- struct{}, sender DatagramSender) {
	defer close(done)
	for frame := range ch {
		n := len(frame)
		if n == 0 {
			continue
		}
		batches := 1
		if n > dgramBatchShards {
			batches = (n + dgramBatchShards - 1) / dgramBatchShards
		}
		failed := false
		for b := 0; b < batches && !failed; b++ {
			lo := b * n / batches
			hi := (b + 1) * n / batches
			for _, dg := range frame[lo:hi] {
				if err := sender.SendDatagram(dg); err != nil {
					// 单条失败按丢包处理（数据报本就可丢）；置标志让下一次 Send 切回可靠流。
					s.dgramErr.Store(true)
					failed = true
					break
				}
			}
			if b+1 < batches && !failed {
				time.Sleep(dgramBatchGap)
			}
		}
	}
}

// stopDatagramPacerLocked 结束 pacer 并（有界地）等排队帧发完，供 Finish 在发终止帧前调用。
func (s *chunkSink) stopDatagramPacerLocked() {
	if s.dgramCh == nil {
		return
	}
	close(s.dgramCh)
	select {
	case <-s.dgramDone:
	case <-time.After(dgramDrainTimeout):
	}
	s.dgramCh = nil
	s.dgramDone = nil
}

// Finish 发一条独立的、带 Fin=true 的空帧作为流终止符。它与数据帧共用 Seq 序列，
// 因而终止符本身丢失、或它之前的最后一帧丢失，接收侧都能明确判定流不完整。
func (s *chunkSink) Finish() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.active || s.finished {
		return nil
	}
	s.finished = true
	s.stopDatagramPacerLocked()
	sess := s.daemon.currentSession()
	// 终止帧固定走 lane 0，并占用 lane 0 序列的下一个号：接收侧按 lane 独立查空洞，
	// lane 0 必须保持连续。多 lane 会话里 fin 是整次调用级信号，只发一条。
	c := proto.StreamChunk{ID: s.id, Seq: s.seq, Fin: true}
	s.seq++
	s.laneSeq[0] = s.seq
	if sess.StreamLanes && s.sawLane1 {
		// 声明每条用过的 lane 的终值（下一号）。接收端逐 lane 比对：一条 lane 的
		// **后缀**丢多少帧都形不成空洞，只有说出来才能检出。
		// lane 0 的终值取 fin 自己之后的号（fin 占掉了 s.seq-1），lane 1 取它已发到的号。
		c.Lanes = []uint8{0, 1}
		c.LaneEnds = []uint32{s.seq, s.laneSeq[1]}
	}
	if sess.Active() {
		ct, err := proto.AEADSeal(&sess.Key, nil, sess.StreamAAD(c.ID, c.Seq, c.Stream, c.Fin, c.Lane, c.Lanes, c.LaneEnds))
		if err != nil {
			return err
		}
		c.Data = ct
	}
	return s.daemon.sendLane(0, proto.MsgToolStream, &c)
}

// requestWantsStream covers the current stream=true request flag. Send also marks a sink
// active, so stream-capable tools that do not expose this flag still get a terminator once
// they produce output.
func requestWantsStream(raw json.RawMessage) bool {
	var flags struct {
		Stream bool `json:"stream"`
	}
	return json.Unmarshal(raw, &flags) == nil && flags.Stream
}

// transferEvent 在设置了 OnTransfer 时识别成功的传输分块。
func (d *Daemon) transferEvent(req *proto.ToolReq, resp *proto.ToolResp) (TransferEvent, bool) {
	if d.OnTransfer == nil || !resp.OK {
		return TransferEvent{}, false
	}
	return parseTransfer(req.Tool, req.ArgsJSON, resp.ResultJSON)
}

// summarizeArgs 对各工具脱敏：read_file/write_file 只记 path+size；exec 记 argv[0]+argc
func summarizeArgs(tool string, raw json.RawMessage) string {
	var generic map[string]json.RawMessage
	json.Unmarshal(raw, &generic)
	switch tool {
	case "exec":
		var argv []string
		json.Unmarshal(generic["argv"], &argv)
		if len(argv) == 0 {
			return "exec[]"
		}
		return fmt.Sprintf("exec %s argc=%d", argv[0], len(argv))
	case "read_file", "stat", "tail_log", "list_dir":
		var p string
		json.Unmarshal(generic["path"], &p)
		return tool + " " + p
	case "write_file":
		var p string
		var content []byte
		json.Unmarshal(generic["path"], &p)
		json.Unmarshal(generic["content"], &content)
		return fmt.Sprintf("write_file %s bytes=%d", p, len(content))
	case "process_kill":
		// 结束进程对被协助方是敏感动作，活动记录里必须能看到目标 PID。
		var p int
		json.Unmarshal(generic["pid"], &p)
		return fmt.Sprintf("process_kill pid=%d", p)
	default:
		return tool
	}
}
