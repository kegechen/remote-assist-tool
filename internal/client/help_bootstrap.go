package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/remote-assist/tool/internal/mcp"
	"github.com/remote-assist/tool/internal/p2p"
	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/selfupdate"
	"github.com/remote-assist/tool/internal/update"
	"github.com/remote-assist/tool/internal/version"
)

// fileTransferChunk 单次 read_file/write_file 走的块大小。
// 512 KiB 给 base64 膨胀（×4/3 ≈ 683 KiB）和 JSON-RPC frame overhead 留余量，
// 整体单条消息可控在 ~720 KiB，远低于 MCP stdio 1 MiB 的常见软上限。
const fileTransferChunk = 512 * 1024

// peerAddrRelay 把 PeerAddrReady 稳妥地送到 P2P manager 手里，哪怕消息比 manager
// 先到——先到就暂存，manager 一 attach 立刻补投。
//
// 为什么需要它：relay 对每次 advertise 只推送一次、且只推给对端。help 这边这条消息
// 会落在工具握手窗口内（share 在收到 ToolHello 之前就 advertise 完了），而 manager
// 要等握手结束、在后台 goroutine 里才启动（启动含同步的 STUN 竞速发现，放主路径会
// 拖慢 connect）。中间这段空窗如果把消息丢了，help 就永远没有对端地址，
// startHolePunching 直接 return，P2P 静默失效。
type peerAddrRelay struct {
	mu      sync.Mutex
	mgr     shareP2PManager
	pending *proto.PeerAddrReady
}

// deliver 投递一条对端地址：manager 就绪就直接喂，否则暂存待 attach 补投。
func (r *peerAddrRelay) deliver(ready *proto.PeerAddrReady) {
	r.mu.Lock()
	mgr := r.mgr
	if mgr == nil {
		r.pending = ready
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()
	mgr.HandlePeerAddrReady(ready)
}

// attach 登记 manager 并补投暂存的地址。登记与取暂存在同一临界区内完成，
// 因此不存在「刚判断完 mgr==nil 就被 attach 抢先、消息永远没人消费」的窗口。
func (r *peerAddrRelay) attach(mgr shareP2PManager) {
	r.mu.Lock()
	r.mgr = mgr
	pending := r.pending
	r.pending = nil
	r.mu.Unlock()
	if pending != nil {
		mgr.HandlePeerAddrReady(pending)
	}
}

// HelpMCPBootstrap 是 --mcp-stdio 不带 --code 时的入口。
// MCP server 立刻启动，但 9 个真实工具未连接前会返回 not_connected。
// Claude 调用 connect(code) 后，内部完成 client.Connect + Join + 握手，
// 装载 bridge，之后所有调用透传到真实工具。
type HelpMCPBootstrap struct {
	cfg *Config
	// nodes 非 nil 表示自动模式（UseNodeList）：不带 server 的 connect 按协助码找节点（spec 6.4），各次 connect 共用。
	nodes *helpNodes
	// learn 非 nil 表示显式的进程（命令行指定了 relay，LearnNodeList）：每次 connect 照旧只连指定的地址、TOFU，
	// 只学列表（见 HelpMode.learn）。
	learn *dirManager
	// stunFollowsRelay：进程是自动模式（UseNodeList，有没有列表都算），每次 connect 的 STUN 都跟着实际连上的 relay，
	// 带不带 server 都一样（见 HelpMode.p2pSTUN）。
	stunFollowsRelay bool
	// stderr 是 connect 成功后那几行提示（连的哪台 relay、运营者、对端、升级）写到哪，nil 时写 os.Stderr。测试换成缓冲。
	stderr io.Writer

	connectMu    sync.Mutex // 串行化 connect，避免并发调用互相拆连接
	mu           sync.Mutex
	help         *HelpMode   // 装载成功后非 nil
	bridge       *mcp.Bridge // 装载成功后非 nil
	link         *helpLink   // 与 help/bridge 同时设置、同时清除
	activeTarget connectTarget
	activeResult connectResult
	// 记录最近一次成功 connect 的参数，供传输中隧道断时自动重连+续传（抗抖动）
	lastCode     string
	lastServer   string
	lastNoAuth   bool
	lastMinProto string
	// lastDrop 最近一次会话被拆除的原因（teardown 的 err 文本，如 peer_gone: ...）。
	// 拆除后 bridge 置空，后续调用只剩 not_connected；带上它，GUI 才能区分对端断开/隧道断开。
	lastDrop string
	// newP2PManager 测试注入点，nil 时用 p2p.NewP2PManager。
	newP2PManager func(p2p.P2PMode, string, string) shareP2PManager
	// selfUpdate 非 nil 时启用自升级（--self-update）：每次 connect 成功后把 relay 下发的
	// UpdateInfo 交给它判断是否下载暂存，空闲时切换。help 默认只暂存不切换（见 cmd/remote）。
	selfUpdate *selfupdate.Runner
	// lanServer 测试注入点，nil 时用 IsLANServer。本机回环上的端到端测试要走 auto 模式的
	// P2P，得绕开「私网 relay 跳过 P2P」。
	lanServer func(string) bool
	// connecting / connectCancel 记录正在建连/Join/握手中的临时客户端（受 b.mu 保护），
	// 供 b.Close() 立即打断在途连接，防止进程内嵌入模式取消/重连时占槽与幽灵日志泄漏。
	connecting    *Client
	connectCancel context.CancelFunc
	// closed 由 Close() 置位，阻止关闭后的并发 connect 发布新会话（供进程内嵌入模式回收资源）。
	closed atomic.Bool
}

func (b *HelpMCPBootstrap) isLANServer(addr string) bool {
	if b.lanServer != nil {
		return b.lanServer(addr)
	}
	return IsLANServer(addr)
}

// notConnectedErr 返回 not_connected 错误；若此前有过会话被拆除，附带断开原因（lastDrop）。
func (b *HelpMCPBootstrap) notConnectedErr() error {
	b.mu.Lock()
	drop := b.lastDrop
	b.mu.Unlock()
	if drop != "" {
		return fmt.Errorf("not_connected: call 'connect' with the assist code first (last_drop: %s)", drop)
	}
	return fmt.Errorf("not_connected: call 'connect' with the assist code first")
}

func NewHelpMCPBootstrap(cfg *Config) *HelpMCPBootstrap {
	return &HelpMCPBootstrap{cfg: cfg}
}

// SetSelfUpdate 注入自升级执行器（--self-update）；必须在 Run 之前调用。
func (b *HelpMCPBootstrap) SetSelfUpdate(r *selfupdate.Runner) { b.selfUpdate = r }

// SetStderr 注入面向用户的提示与进度输出目标；nil 时默认走 stderrLog()/os.Stderr。
// 必须在 Run / Serve 之前调用（供 webui 内置 help 引擎采集日志与上传进度）。
func (b *HelpMCPBootstrap) SetStderr(w io.Writer) { b.stderr = w }

// errw 返回 connect 提示的去处，见 stderr；没换的时候是 stderr，有日志文件时再写一份进去（spec 6.8）。
func (b *HelpMCPBootstrap) errw() io.Writer {
	if b.stderr != nil {
		return b.stderr
	}
	return stderrLog()
}

// progressOut 返回传输进度行（[upload]/[download]）输出目标：
// 进程内嵌入设置了 b.stderr 时写给调用方（供 GUI 解析上传进度条），CLI 模式保持写 os.Stderr（不写日志文件，spec 6.8）。
func (b *HelpMCPBootstrap) progressOut() io.Writer {
	if b.stderr != nil {
		return b.stderr
	}
	return os.Stderr
}

// Run 阻塞跑 MCP stdio server，直到 stdin EOF。
func (b *HelpMCPBootstrap) Run(ctx context.Context) error {
	return b.Serve(ctx, os.Stdin, os.Stdout)
}

// Serve 在指定的 in/out 流上运行 MCP server，返回时自动拆除活跃会话并回收连接/P2P 套接字。
func (b *HelpMCPBootstrap) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	defer b.Close()
	fmt.Fprintln(b.errw(), "MCP stdio 模式（bootstrap）：等待 AI agent 通过 connect 工具提供协助码")
	if b.selfUpdate != nil {
		go b.selfUpdate.Run(ctx)
	}
	srv := mcp.NewServer(b)
	return srv.Serve(ctx, in, out)
}

// Close 拆除当前活跃会话与在途建连，并阻止后续 connect 发布新会话（幂等，并发安全）。
func (b *HelpMCPBootstrap) Close() {
	b.closed.Store(true)
	b.mu.Lock()
	link := b.link
	connecting := b.connecting
	connectCancel := b.connectCancel
	b.connecting = nil
	b.connectCancel = nil
	b.mu.Unlock()
	if connectCancel != nil {
		connectCancel()
	}
	if connecting != nil {
		connecting.Close()
	}
	if link != nil {
		link.teardown(errors.New("mcp closed"))
	}
}

// CallTool 实现 mcp.ToolCaller。
//   - connect：本地处理（启动隧道）
//   - upload_file / download_file：host 端复合工具，循环调用 bridge 的
//     write_file / read_file，share 端零改动
//   - 其他：透传到 bridge
func (b *HelpMCPBootstrap) CallTool(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	if name == "connect" {
		return b.doConnect(ctx, args)
	}
	b.mu.Lock()
	br := b.bridge
	b.mu.Unlock()
	if br == nil {
		return nil, b.notConnectedErr()
	}
	switch name {
	case "upload_file", "download_file":
		return b.transferWithReconnect(ctx, name, args)
	}
	return br.CallTool(ctx, name, args)
}

// CallToolStream 实现 mcp.StreamToolCaller：把 share 端的流式输出块透传给 onChunk。
// connect 与 upload_file / download_file 是 host 端本地逻辑、没有流可推（它们的进度走
// stderr），退回普通调用。
func (b *HelpMCPBootstrap) CallToolStream(ctx context.Context, name string, args json.RawMessage, onChunk func(stream string, data []byte)) (json.RawMessage, error) {
	switch name {
	case "connect", "upload_file", "download_file":
		return b.CallTool(ctx, name, args)
	}
	b.mu.Lock()
	br := b.bridge
	b.mu.Unlock()
	if br == nil {
		return nil, b.notConnectedErr()
	}
	return br.CallToolStream(ctx, name, args, onChunk)
}

// maxTransferReconnects 传输中隧道断（tunnel_lost）时自动重连+续传的最大次数。
const maxTransferReconnects = 5

// transferBackoffUnit 自动重连前的递增退避基数（第 n 次等 n×unit）。变量以便单测调小。
var transferBackoffUnit = time.Second

// isTunnelDown 判定错误是否为「隧道整体断开 / 未连接」——这类错误单纯重试无用，
// 需重连后续传（区别于瞬时错，后者由 callToolRetry 就地退避重试）。
func isTunnelDown(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "tunnel_lost") || strings.Contains(s, "not_connected")
}

// reconnect 用最近一次成功 connect 的参数重建隧道 + bridge（供传输中自动重连）。
//
// 缓存必须在拿到 connectMu **之后**再读：多个传输并发断线时，重连会排队等锁，期间调用方
// 可能发起了新的 connect（作废或改写了缓存）。若锁外先拍快照，排在后面的重连就会拿旧参数
// 拆掉新会话、或把刚被否决的会话连回去。锁内读到的永远是最新意图。
func (b *HelpMCPBootstrap) reconnect(ctx context.Context) error {
	b.connectMu.Lock()
	defer b.connectMu.Unlock()
	// 排队等锁期间传输可能已被取消：那就没人要这条连接了，不必再拨号。
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	a := connectArgs{Code: b.lastCode, Server: b.lastServer, NoAuth: b.lastNoAuth, MinProto: b.lastMinProto}
	b.mu.Unlock()
	if a.Code == "" && !a.NoAuth {
		return fmt.Errorf("no cached assist code to auto-reconnect")
	}
	_, err := b.connectLocked(ctx, a, true)
	return err
}

// transferWithReconnect 包裹 upload/download：隧道断时自动重连并从断点续传，不再要求
// 外部人工重连重调（抗网络抖动）。上传走顺序模式（uploadConcurrency=1）保证无空洞、续传安全。
// caveat：只在协助码仍有效时管用；码过期/轮换救不了（那是另一层问题）。
func (b *HelpMCPBootstrap) transferWithReconnect(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	run := func(a json.RawMessage) (json.RawMessage, error) {
		b.mu.Lock()
		br := b.bridge
		b.mu.Unlock()
		if br == nil {
			return nil, b.notConnectedErr()
		}
		if name == "upload_file" {
			return b.doUploadFile(ctx, br, a)
		}
		return b.doDownloadFile(ctx, br, a)
	}
	return transferLoopWithLog(ctx, name, args, b.errw(), run, func() error { return b.reconnect(ctx) })
}

// transferLoop 对 run 做自动重连+续传：run 返回 tunnel_lost/not_connected 类错误时，
// 递增退避后调 reconnect，再以续传参数重跑，直至成功 / 非隧道错 / 次数耗尽 / ctx 取消。
// 抽成自由函数便于对 run/reconnect 注入 mock 做单测。
func transferLoop(ctx context.Context, name string, args json.RawMessage,
	run func(json.RawMessage) (json.RawMessage, error), reconnect func() error) (json.RawMessage, error) {
	return transferLoopWithLog(ctx, name, args, stderrLog(), run, reconnect)
}

func transferLoopWithLog(ctx context.Context, name string, args json.RawMessage, errw io.Writer,
	run func(json.RawMessage) (json.RawMessage, error), reconnect func() error) (json.RawMessage, error) {
	if errw == nil {
		errw = stderrLog()
	}
	cur := args
	for attempt := 0; ; attempt++ {
		res, err := run(cur)
		if err == nil {
			return res, nil
		}
		if attempt >= maxTransferReconnects || !isTunnelDown(err) || ctx.Err() != nil {
			return nil, err
		}
		select {
		case <-time.After(time.Duration(attempt+1) * transferBackoffUnit):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if rerr := reconnect(); rerr != nil {
			return nil, fmt.Errorf("传输中隧道断开，自动重连失败: %w（原传输错误: %v）", rerr, err)
		}
		next, aerr := resumeTransferArgs(name, cur)
		if aerr != nil {
			return nil, aerr
		}
		cur = next
		fmt.Fprintf(errw, "[%s] 隧道断开→已自动重连，第 %d 次续传...\n", name, attempt+1)
	}
}

// resumeTransferArgs 生成续传参数：download 以本地已存大小为续传点；upload 置 Offset>0
// 触发 doUploadFile 的「按远端 stat 真实大小续传」（顺序上传 → 远端大小即连续前缀，安全）。
func resumeTransferArgs(name string, raw json.RawMessage) (json.RawMessage, error) {
	var a fileTransferArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, err
	}
	if name == "download_file" {
		var size int64
		if fi, err := os.Stat(a.LocalPath); err == nil {
			size = fi.Size()
		}
		a.Offset = size
	} else {
		a.Offset = 1 // 置正即可，doUploadFile 会以远端 stat 真实大小为准
	}
	return json.Marshal(a)
}

type connectArgs struct {
	Code   string `json:"code"`
	Server string `json:"server,omitempty"`  // 可选：覆盖 cfg.ServerAddr，用于 share --standalone LAN 直连
	NoAuth bool   `json:"no_auth,omitempty"` // true: 使用固定 NoAuthCode，无需用户提供 code
	// MinProto 覆盖启动参数 --min-proto，只对这一次连接生效。MCP 进程由宿主托管，改启动
	// 参数就得重启宿主；遇到旧版 share 时由 AI 征得用户同意后带 "1" 重试即可，进程不动。
	// 它只是下限：对端支持 v2 时照样谈成 v2。
	MinProto string `json:"min_proto,omitempty"`
}

type connectResult struct {
	Connected   bool   `json:"connected"`
	SessionID   string `json:"session_id,omitempty"`
	Server      string `json:"server,omitempty"`       // 实际连接的 relay 地址（debug 用）
	P2P         bool   `json:"p2p,omitempty"`          // true when tool channel uses the P2P UDP tunnel (direct or UDP relay)
	P2PPath     string `json:"p2p_path,omitempty"`     // P2P 隧道实际走的路：direct 直连 / udp_relay 经 relay 的 UDP 中继（流量仍经服务器），见 proto.P2PPath*
	PeerVersion string `json:"peer_version,omitempty"` // share 版本，来自 relay join 响应
	PeerHost    string `json:"peer_host,omitempty"`
	HelpVersion string `json:"help_version,omitempty"` // 当前 help CLI 版本，供 GUI 做升级提示
	// ProtoVersion 协商出的工具协议版本。降级到 v1 时附带 Warning：stderr 上的告警 AI
	// 看不到，只有放进结果里，它才能如实转告用户当前处在兼容模式。
	ProtoVersion string `json:"proto_version,omitempty"`
	// Datagram 会话是否协商到桌面流数据报（工具协议 v3 + 双方能力位 + relay 2.0 会话级
	// 数据报可用）。前端据此选自动帧率上限：有数据报用刷新率（≤60），没有则按可靠流 30。
	Datagram bool `json:"datagram,omitempty"`
	// DesktopReadOnly 对端明确通告当前不支持远程操控（例如手机未开启无障碍或浏览器共享模式），
	// 控制端前端据此默认禁用「允许操控」开关（仅支持看屏）。
	DesktopReadOnly bool   `json:"desktop_readonly,omitempty"`
	Warning         string `json:"warning,omitempty"`
	// UpdateNotice / PeerUpdateNotice 本机 / 被协助端版本落后于 relay 下发的最新版本时给出，
	// 附带按各自平台展开的下载链接。只是建议，连接照常可用；同 Warning，放进结果才能让
	// AI 转告用户。
	UpdateNotice     *update.Notice `json:"update_notice,omitempty"`
	PeerUpdateNotice *update.Notice `json:"peer_update_notice,omitempty"`
}

type connectTarget struct {
	Code     string
	Server   string
	NoAuth   bool
	MinProto string
	// Auto 表示按节点列表找 relay（自动模式下 connect 没带 server）。连上之前不知道会连哪台，Server 为空；
	// 活动会话里的 Server 是路由后实际连上的地址（spec 6.4 第 5 条）。
	Auto bool
}

// lastTarget 把缓存的上一次成功参数按 connectWith 的规则归一化成目标，用于判断
// 本次调用是否是同一个意图。调用方需持有 b.mu。
func (b *HelpMCPBootstrap) lastTarget() connectTarget {
	code := b.lastCode
	if b.lastNoAuth && code == "" {
		code = proto.NoAuthCode
	}
	minProto := b.cfg.MinProto
	if b.lastMinProto != "" {
		minProto = b.lastMinProto
	}
	minProto, _ = proto.NormalizeMinProto(minProto)
	t := connectTarget{Code: normalizeCode(code), NoAuth: b.lastNoAuth, MinProto: minProto, Auto: b.autoServer(b.lastServer)}
	if !t.Auto {
		server := b.cfg.ServerAddr
		if b.lastServer != "" {
			server = b.lastServer
		}
		t.Server = NormalizeServerAddr(server)
	}
	return t
}

// autoServer 报告 connect 的 server 参数（空串表示没带）是否意味着按节点列表找 relay。
func (b *HelpMCPBootstrap) autoServer(server string) bool {
	return b.nodes != nil && server == ""
}

// sameEndpoint 报告 o（这次 connect 的目标）与 t（活动会话）是否指向同一个对端会话（忽略协议下限）。
// 码按大小写不敏感比较：小写 connect 成功后（help 端已采纳规范码）换成 share
// 屏幕上的原样大写码重连，是同一意图，不应拆掉健康会话重新握手。存量码集里不
// 存在仅大小写不同的两个码，不会把不同码误判成同一意图。
//
// 这次是按列表找（o.Auto）时不比地址，连上之前不知道会连哪台，码决定了节点；但活动会话得也是按列表找的，
// 显式连的那台可能不是列表里的节点。这次指定了地址时，与活动会话实际连着的地址比（含路由后的）。
func (t connectTarget) sameEndpoint(o connectTarget) bool {
	if !strings.EqualFold(t.Code, o.Code) || t.NoAuth != o.NoAuth {
		return false
	}
	if o.Auto {
		return t.Auto
	}
	return t.Server == o.Server
}

func (b *HelpMCPBootstrap) doConnect(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var a connectArgs
	// 拒绝未知字段：静默忽略会让写错名字的参数悄悄失效，connect 转而连上内置默认
	// relay，报出的超时错误完全指不到根因（调用方臆造 relay_url 时就这么栽过）。
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&a); err != nil {
		return nil, fmt.Errorf("bad args: %w (connect accepts only: code, server, no_auth, min_proto; for the relay address use server=\"host:port\", no http:// prefix)", err)
	}
	return b.connectWith(ctx, a)
}

// connectWith 处理调用方发起的 connect（新意图）；自动重连走 reconnect。
func (b *HelpMCPBootstrap) connectWith(ctx context.Context, a connectArgs) (json.RawMessage, error) {
	b.connectMu.Lock()
	defer b.connectMu.Unlock()
	return b.connectLocked(ctx, a, false)
}

// blockedConnectError 是被 relay 封禁时 connect 工具返回给 AI agent 的错误。不带
// "relay connect failed" / "join failed" 前缀：前者像网络问题、后者像协助码错误，agent
// 都会去重试或换码；这里明说重试无效。仍包着 proto.ErrBlocked，调用方可用 errors.Is 判定。
func blockedConnectError() error {
	return fmt.Errorf("access_denied: %w 管理员解除限制前，重试 connect 无效。", proto.ErrBlocked)
}

// connectLocked 建立（或复用）一次连接，调用方须持有 connectMu。fromReconnect 标明调用
// 来自传输中的自动重连：那是在沿用缓存参数，不代表调用方的新意图，不能动缓存。
func (b *HelpMCPBootstrap) connectLocked(ctx context.Context, a connectArgs, fromReconnect bool) (json.RawMessage, error) {
	if b.closed.Load() {
		return nil, context.Canceled
	}

	// schema 里明说了 "http://host:port is rejected"——那就真得拒绝。不挡的话
	// NormalizeServerAddr 会把它揉成 "[http://1.2.3.4:8443]:8443" 再去拨号，报错指不到
	// 根因，正好重蹈上面 DisallowUnknownFields 想根治的覆辙（承诺与实现不符比没承诺更坏）。
	if a.Server != "" {
		if err := ValidateServerAddr(a.Server); err != nil {
			return nil, fmt.Errorf("bad args: %w", err)
		}
	}
	if a.NoAuth {
		if a.Code == "" {
			a.Code = proto.NoAuthCode
		}
		fmt.Fprintln(b.errw(), "WARNING: NO-AUTH mode — connecting without authentication. Only safe on trusted private LANs.")
	}
	if a.Code == "" {
		return nil, fmt.Errorf("code required (or set no_auth=true for trusted LANs)")
	}
	// 非法取值直接拒绝，不静默回落：这是一道安全闸，min_proto="3" 之类的手误若被当成
	// 默认值，调用方会以为自己设了什么（与 --min-proto 的 normalizeMinProto 同理）。
	if a.MinProto != "" {
		if _, err := proto.NormalizeMinProto(a.MinProto); err != nil {
			return nil, fmt.Errorf("bad args: min_proto %w", err)
		}
	}

	// 先算出实际连接目标。相同目标的重复 connect 是常见操作（新一轮 agent 可能不
	// 知道 MCP 子进程仍保持着连接），必须幂等复用，不能拆掉健康的 relay/P2P 会话。
	effectiveCfg := *b.cfg
	if a.Server != "" {
		effectiveCfg.ServerAddr = a.Server
	}
	effectiveCfg.ServerAddr = NormalizeServerAddr(effectiveCfg.ServerAddr)
	if a.MinProto != "" {
		effectiveCfg.MinProto = a.MinProto
	}
	// 目标里记的是**生效值**而不是入参：带不带 min_proto 若最终落到同一个下限，就是同一个
	// 连接，应命中幂等复用；下限不同则必须重新握手。
	effectiveMinProto, _ := proto.NormalizeMinProto(effectiveCfg.MinProto)
	target := connectTarget{
		Code:     normalizeCode(a.Code),
		Server:   effectiveCfg.ServerAddr,
		NoAuth:   a.NoAuth,
		MinProto: effectiveMinProto,
		Auto:     b.autoServer(a.Server),
	}
	if target.Auto {
		target.Server = "" // 连上之后才知道，见 connectTarget.Auto
	}

	b.mu.Lock()
	// 调用方的新意图若与缓存参数不同，缓存立即作废——不论旧会话是否还在。否则这次连接
	// 一旦失败，传输中的自动重连（reconnect）会拿旧参数悄悄连回去：换码连 B 失败后连回 A，
	// 或用旧的 min_proto="1" 把用户刚以默认下限否决掉的 v1 会话恢复回来。
	// 与缓存相同的重试不清：那只是再试一次同一件事，不该让自动重连失去依据。
	if !fromReconnect && b.lastTarget() != target {
		b.lastCode, b.lastServer, b.lastNoAuth, b.lastMinProto = "", "", false, ""
	}
	if b.help != nil && b.bridge != nil && b.activeUsableLocked() && b.activeTarget.sameEndpoint(target) &&
		proto.SatisfiesMinProto(b.activeResult.ProtoVersion, target.MinProto) {
		// 下限是放宽，不是指定版本：已有会话的协商结果满足本次下限就照常复用。
		// AI 为保险起见带上 min_proto="1" 重复 connect 时，不该把健康的 v2 会话拆掉重连；
		// 反过来，现有 v1 会话不满足默认下限 v2，必须重新握手（对 0.0.x 会按设计被拒）。
		//
		// 复用时把记录更新为本次参数：之后的自动重连以最近一次意图为准（尤其是收紧回
		// 默认下限的情况）。会话中途的版本变化另由 downgradeToRelay 守住（要求与首次
		// 握手版本一致），不依赖这里的记录。
		if !fromReconnect {
			b.activeTarget.MinProto = target.MinProto
			b.lastCode, b.lastServer, b.lastNoAuth, b.lastMinProto = a.Code, a.Server, a.NoAuth, a.MinProto
		}
		result := b.activeResult
		b.mu.Unlock()
		return json.Marshal(result)
	}
	// 拆掉老会话（reconnect 支持）。必须整个拆：只关 relay 连接的话，P2P 隧道、manager
	// 和 P2P 读循环都还留着，要等隧道自己超时才会回收；旧会话正在续会话时更是会一直
	// 留下去，而且还会继续向对端证明自己。
	oldLink := b.link
	if b.help != nil && oldLink == nil {
		b.help.client.Close()
	}
	b.help = nil
	b.bridge = nil
	b.link = nil
	b.activeTarget = connectTarget{}
	b.activeResult = connectResult{}
	b.mu.Unlock()
	if oldLink != nil {
		// 先从 bootstrap 摘下再拆：teardown 只在自己仍是活动会话时才写 lastDrop。
		oldLink.teardown(errors.New("superseded: 已发起新的 connect，旧会话已关闭"))
	}

	h := NewHelpModeMCP(&effectiveCfg, a.Code)
	h.stunFollowsRelay = b.stunFollowsRelay

	// 登记在途连接，确保 b.Close() 或 ctx 取消能立即中止拨号/Join/握手，不留幽灵占槽连接。
	connCtx, connCancel := context.WithCancel(ctx)
	b.mu.Lock()
	if b.closed.Load() {
		b.mu.Unlock()
		connCancel()
		h.client.Close()
		return nil, context.Canceled
	}
	b.connecting = h.client
	b.connectCancel = connCancel
	b.mu.Unlock()

	connectDone := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-connCtx.Done():
			h.client.Close()
		case <-connectDone:
		}
	}()

	stopped := false
	stopConnectWatch := func() {
		if stopped {
			return
		}
		stopped = true
		close(connectDone)
		// 必须先等监视 goroutine 确认退出再调用 connCancel()，避免 connectDone 与 connCtx.Done()
		// 同时就绪导致 select 误选 connCtx.Done() 关掉刚建好的健康连接。
		<-watchDone
		connCancel()
		b.mu.Lock()
		if b.connecting == h.client {
			b.connecting = nil
			b.connectCancel = nil
		}
		b.mu.Unlock()
	}
	defer stopConnectWatch()

	switch {
	case target.Auto:
		h.useNodes(b.nodes)
	case b.nodes != nil:
		// 自动模式的进程里指定了地址（spec 6.1）：照旧连它，证书按这个地址属于哪个节点来校验（Client.bindAddr）；
		// 也学列表，并在后台刷新列表（列表地址按列表严格比对，列表旧了就连不上）。展示、升级链接按认出的节点，见下面 h.node。
		h.learn = b.nodes.dm
		b.nodes.refreshInBackground()
		if err := h.client.bindAddr(b.nodes.dm.AddrNode(effectiveCfg.ServerAddr)); err != nil {
			return nil, fmt.Errorf("relay connect failed: %w", err)
		}
	default:
		h.learn = b.learn
	}
	resp, err := h.connectAndJoinCtx(connCtx)
	if err != nil {
		if b.closed.Load() || errors.Is(connCtx.Err(), context.Canceled) {
			return nil, context.Canceled
		}
		var ce *relayConnectError
		switch {
		case errors.Is(err, proto.ErrBlocked):
			return nil, blockedConnectError()
		case errors.As(err, &ce):
			return nil, fmt.Errorf("relay connect failed: %w", ce.err)
		}
		// join 失败已经有面向用户的明确文案（含「已有协助端」、服务暂停的可识别错误），
		// 不再包一层 "join failed"，否则会出现 "join failed: join failed: ..." 的嵌套。
		if errors.Is(err, ErrJoinFailed) || errors.Is(err, ErrSessionBusySameAddr) || errors.Is(err, ErrJoinUnavailable) {
			return nil, err
		}
		return nil, fmt.Errorf("join failed: %w", err)
	}
	if !target.Auto && b.nodes != nil {
		h.node = h.learned
	}
	// 自动模式下 h 已连到按码找到的节点：记下实际地址，结果和幂等判断都用它（spec 6.4 第 5 条）。
	// effectiveCfg 就是 h.client.config，下面用到的地址都是这个。
	target.Server = h.client.serverAddr()
	desc := relayDesc(&effectiveCfg)
	if h.node != nil {
		// 写实际连的地址（可能是本机专用地址）：这一行是给本机看的，与协助信息里给协助端的地址不同。
		desc = relayDescOnNode(target.Server)
	}
	if b.closed.Load() || connCtx.Err() != nil {
		h.client.Close()
		return nil, context.Canceled
	}
	errw := b.errw()
	fmt.Fprintf(errw, "MCP: 已连接中转服务 %s\n", desc)
	if h.node != nil {
		if op := operatorNote(h.node); op != "" {
			fmt.Fprintf(errw, "MCP: %s\n", op)
		}
	}
	if resp.PeerHost != "" {
		fmt.Fprintf(errw, "MCP: 对端标识 %s\n", resp.PeerHost)
	}
	// --- 工具握手锚定在 relay ---
	// relay 是可靠通道，且 join 刚在同一条连接上成功往返过，握手必成。P2P 一律降级为
	// 事后热升级（见下方 upgradeToP2P）：打洞失败、单向可达都只意味着「留在中转」，
	// 不再影响 connect 的成败。
	//
	// 为什么这样改：UDP 打洞的成功判定天然是单向的（onP2PConnected 收到对方一个包就
	// 宣告成功、不等回应），两端因此可能得出相反结论。旧实现让 P2P 协商结果决定握手
	// 走哪条通道，于是出现——share 认为通了，去 P2P 隧道上死等 mode header 且不再读
	// relay；help 认为没通，在 relay 上发 ToolHello 无人应答 → 15s 后
	// "handshake failed: i/o timeout"。而且无法自愈：先建成隧道的一端此后发的是隧道
	// 二进制包，对端仍在用 json.Unmarshal 解 P2PTestPacket，解不出就丢。
	// 把握手锚定到 relay，这个竞态就整个消失了。
	// 握手窗口内到达的 PeerAddrReady 必须接住（见 peerAddrRelay 注释）：share 在收到
	// ToolHello 之前就已 advertise，relay 只推这一次，丢了 P2P 就彻底起不来。
	addrRelay := &peerAddrRelay{}
	sess, hsErr := h.handshakeToolCapturing(addrRelay.deliver)
	if hsErr != nil {
		h.client.Close()
		var incompat *proto.IncompatibleVersionError
		if errors.As(hsErr, &incompat) {
			return nil, fmt.Errorf("handshake failed: %s", mcpIncompatHint(incompat))
		}
		return nil, fmt.Errorf("handshake failed: %w", hsErr)
	}
	bridge := mcp.NewBridge(h.client, sess)
	// 桌面流数据报（工具协议 v3）：relay QUIC + 可选的 P2P 隧道多来源接收器（P2P 升级切换）。
	h.dgramMux = newHelpDatagramMux(h.client)
	bridge.SetDatagram(h.dgramMux)

	// 心跳保活：每 30s 发 Heartbeat，relay 回 echo，避免 relay 读循环的读 deadline（relaySilenceTimeout）
	// 因为空闲被触发，导致后台 goroutine 退出 → MCP 工具调用全部失效。
	// 心跳始终走 relay：即便工具流量已升级到 P2P，relay 信令通道仍需保活，它承担
	// 会话管理与 P2P 断开后的降级回退。
	h.client.StartHeartbeatLoop(30 * time.Second)

	link := newHelpLink(b, h, bridge, sess, addrRelay)
	teardown := link.teardown
	// P2P 起始为 false：连接先在 relay 上可用，升级成功后由 upgradeToP2P 回填
	// b.activeResult.P2P，重复 connect 走幂等复用路径即可读到最新状态。
	result := connectResult{
		Connected:       true,
		SessionID:       resp.SessionID,
		Server:          target.Server,
		PeerVersion:     resp.PeerVersion,
		PeerHost:        resp.PeerHost,
		HelpVersion:     version.Info(),
		ProtoVersion:    sess.Version,
		Datagram:        sess.DeskDatagram,
		DesktopReadOnly: sess.PeerInputDisabled,
	}
	if sess.Version == proto.ToolProtocolVersionV1 {
		result.Warning = v1CompatWarning
	}
	if resp.DeprecatedNotice != "" {
		fmt.Fprintf(errw, "MCP: [警告] %s\n", resp.DeprecatedNotice)
		if result.Warning == "" {
			result.Warning = resp.DeprecatedNotice
		} else {
			result.Warning += "\n" + resp.DeprecatedNotice
		}
	}
	result.UpdateNotice, result.PeerUpdateNotice = updateNotices(resp, h.node)
	if n := result.UpdateNotice; n != nil {
		fmt.Fprintf(errw, "MCP: %s\n", n)
	}
	if n := result.PeerUpdateNotice; n != nil {
		fmt.Fprintf(errw, "MCP: %s\n", n.PeerString())
	}
	// 自升级：第三方节点下一律不提供可执行信息（见 selfUpdateInfo）。
	if b.selfUpdate != nil {
		b.selfUpdate.Offered(selfUpdateInfo(h.node, resp.UpdateInfo))
	}

	// 建连与握手完成：在发布活动会话前停掉取消监视器，避免单次 connect ctx 结束时误关长连接。
	stopConnectWatch()

	// 必须在启动读循环前发布活动状态。否则连接若立即断开，teardown 可能先运行却
	// 因 b.bridge 尚未登记而清理不到，随后这里反而缓存一个已经死亡的会话。
	b.mu.Lock()
	if b.closed.Load() || ctx.Err() != nil {
		b.mu.Unlock()
		teardown(errors.New("mcp closed"))
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, context.Canceled
	}
	b.help = h
	b.bridge = bridge
	b.link = link
	b.activeTarget = target
	b.activeResult = result
	// 缓存本次 connect 参数，供传输中隧道断时自动重连（用同一码/同一 relay 续传）
	b.lastCode = a.Code
	b.lastServer = a.Server
	b.lastNoAuth = a.NoAuth
	b.lastMinProto = a.MinProto
	b.lastDrop = ""
	b.mu.Unlock()

	// --- P2P：后台协商并热升级，不阻塞 connect 返回 ---
	p2pMode := p2p.ParseP2PMode(effectiveCfg.P2PMode)
	// 私网/loopback relay（standalone / 同 LAN）下 relay 已直连、P2P 多余，且 standalone
	// 不启 STUN 必然打洞超时；auto 模式自动跳过，省掉后台徒劳重试。
	if p2pMode == p2p.P2PModeAuto && b.isLANServer(target.Server) {
		fmt.Fprintf(b.errw(), "MCP: server %s 为私网/loopback，relay 已 LAN 直连，跳过 P2P（如需强制用 --p2p required）\n", target.Server)
		p2pMode = p2p.P2PModeDisabled
	}
	// upgradeDone 报告后台升级的最终结果，仅 --p2p required 会去等它。
	upgradeDone := make(chan bool, 1)

	// relay 读循环：单点消费 relay 连接，兼做 P2P 信令的转发（见 helpLink.relayLoop）。
	go link.relayLoop()

	// 协商到 v1（对端是 0.0.x）时根本不发起 P2P：谈不成，而且中途状态是不对称的。
	//
	// 打洞认证是单向生效的 —— 我们会拒绝对端不带 MAC 的包，但 0.0.x 只比对 sessionID、
	// 压根不认识 `mac` 字段，于是它会**接受**我们的包，单方面认定 P2P 已通并把流量往
	// 隧道上送，而我们这边根本没建隧道。与其让对端进入这种只有它以为成立的状态，
	// 不如干脆不发起：不 advertise 地址，relay 就不会给对端推 PeerAddrReady，
	// 对端的 startHolePunching 因 peerInfo == nil 直接返回，两边都确定地留在中转上。
	//
	// 注意这不能靠放宽打洞校验来解决：认证要是能被"自称是旧版"绕过，它就等于不存在。
	// 兼容模式下的 P2P 是功能降级，认证不降级。
	if p2pMode != p2p.P2PModeDisabled && sess.Legacy() {
		// required 下这是硬失败，且必须**当场**给出真正的原因：不启动升级的话，下面那段
		// 同步等待会干等满 60s 再报一句"协商超时"，把"对端太旧"说成"网络没打通"，
		// 排障方向整个指错。
		if p2pMode == p2p.P2PModeRequired {
			teardown(errors.New("P2P required but peer speaks legacy v1"))
			return nil, fmt.Errorf("P2P required but failed: 对端为旧版本（工具协议 v1），" +
				"其打洞包不带认证、本端一律拒绝，P2P 无法建立。请升级对端；" +
				"本端以 --p2p required 启动，不接受中转，这是启动参数、会话中无法更改，请如实告知用户由其决定")
		}
		fmt.Fprintln(b.errw(), "MCP: 对端为旧版本（工具协议 v1），P2P 直连不可用，全程使用中转")
	}
	if p2pMode != p2p.P2PModeDisabled && !sess.Legacy() {
		go b.upgradeToP2P(link, &effectiveCfg, resp.SessionID, p2pMode, upgradeDone)
	}

	// --p2p required 明确表示「不接受中转」，因此这里必须同步等升级结果：连接虽已在
	// relay 上可用，但不满足用户的硬要求，宁可拆掉并如实报错，也不能悄悄留在中转。
	// auto / disabled 不走这里，connect 立即返回，P2P 纯后台升级。
	if p2pMode == p2p.P2PModeRequired {
		select {
		case ok := <-upgradeDone:
			if !ok {
				teardown(errors.New("P2P required but not established"))
				return nil, fmt.Errorf("P2P required but failed: 打洞或双向探活未通过（--p2p required 不接受中转回退）")
			}
			result.P2P = true
			b.mu.Lock()
			if b.bridge == bridge {
				result.P2PPath = b.activeResult.P2PPath
			}
			b.mu.Unlock()
		case <-time.After(p2pRequiredWaitTimeout):
			teardown(errors.New("P2P required but negotiation timed out"))
			return nil, fmt.Errorf("P2P required but failed: 协商超时")
		}
	}

	return json.Marshal(result)
}

// p2pRequiredWaitTimeout --p2p required 下 connect 同步等待 P2P 升级的上限。
// 取值须覆盖 manager 自身的打洞超时（required 模式 30s）加上 mode header 与双向
// 探活的往返余量。
const p2pRequiredWaitTimeout = 60 * time.Second

// upgradeToP2P 在 relay 工具通道已经可用之后，后台把工具流量热升级到 P2P 直连。
//
// 全程「失败即静默留在 relay」：P2P 只是加速，任何一步不成都不影响已经可用的会话。
// 关键是 ProbeBidirectional —— 隧道建成不等于双向可达。UDP 打洞的成功判定是单向的，
// 若不做双向证实就切换，可能把好端端的 relay 会话换成一条只能单向发包的死隧道。
func (b *HelpMCPBootstrap) upgradeToP2P(l *helpLink, cfg *Config, sessionID string, mode p2p.P2PMode, done chan<- bool) {
	h, bridge, sess := l.h, l.bridge, l.sess
	// notify 只在首次生效（done 带缓冲，满了就丢），供 --p2p required 的同步等待。
	notify := func(ok bool) {
		select {
		case done <- ok:
		default:
		}
	}
	if l.closed() {
		notify(false)
		return
	}

	fmt.Fprintln(b.errw(), "MCP: 后台尝试 P2P 直连...")

	// manager 在这里启动而不是在 connect 主路径上：Start 内含同步 STUN 竞速发现（UDP 被封
	// 时要等满约 4 秒的时限），放主路径会让 connect 干等，与「连接立即可用、P2P 后台升级」
	// 的设计相悖。
	var mgr shareP2PManager
	if b.newP2PManager != nil {
		mgr = b.newP2PManager(mode, h.p2pSTUN(), cfg.BindIP)
	} else {
		mgr = newHelpP2PManager(mode, h.p2pSTUN(), cfg.BindIP)
	}
	mgr.SetAuthCode(h.code)
	mgr.SetSTUNCandidates(h.client.relaySTUNServers())
	mgr.SetRelayConn(h.client)
	if !l.setManager(mgr) { // 登记给 teardown 回收；会话已拆则跳过 Start 直接退出
		notify(false)
		return
	}
	resultCh, startErr := mgr.Start(sessionID, false)
	if startErr != nil {
		log.Printf("MCP P2P manager start failed, staying on relay: %v", startErr)
		mgr.Close()
		notify(false)
		return
	}
	// 登记 manager 并补投握手窗口里暂存的对端地址。没有这一步，help 永远没有
	// peerInfo，startHolePunching 直接 return，P2P 静默失效。
	l.addrRelay.attach(mgr)

	var result p2p.P2PResult
	var ok bool
	select {
	case result, ok = <-resultCh:
	case <-l.sessionDone:
		// 会话已拆（relay 断 / --p2p required 等待超时）。干等 resultCh 永远等不到，
		// manager 被 Close 时不会往它推任何东西。
		mgr.Close()
		notify(false)
		return
	}
	if !ok || result.Tunnel == nil {
		if result.Err != nil {
			log.Printf("MCP P2P negotiation failed, staying on relay: %v", result.Err)
		}
		fmt.Fprintln(b.errw(), "MCP: P2P 未建立，继续使用中转（不影响使用）")
		mgr.Close()
		notify(false)
		return
	}

	pc := NewP2PConn(result.Tunnel)
	// 先发 mode header 告诉 share 这条隧道走工具模式，再做双向探活。
	if err := pc.WriteModeHeader(); err != nil {
		log.Printf("MCP P2P mode header send failed, staying on relay: %v", err)
		result.Tunnel.Close()
		mgr.Close()
		notify(false)
		return
	}
	if err := pc.ProbeBidirectional(p2pProbeTimeout); err != nil {
		// 最典型的场景：打洞只单向通（我收得到对方，对方收不到我）。隧道看似建成，
		// 实际发出去的包对端永远收不到 —— 必须原地放弃，留在 relay。
		fmt.Fprintf(b.errw(), "MCP: P2P 双向探活未通过（%v），继续使用中转\n", err)
		result.Tunnel.Close()
		mgr.Close()
		notify(false)
		return
	}

	// 会话可能已经没了（relay 断开，或 --p2p required 等待超时后 teardown）。此时切换
	// 毫无意义，还会往 stderr 打出「已切换到 P2P 直连」，与 connect 已报的失败自相矛盾。
	// 先登记再检查：teardown 若落在两步之间，登记之后它会关掉这条隧道；落在登记之前，
	// 这里的检查会看到会话已拆。两种顺序下隧道都不会漏关。
	l.p2pConn.Store(pc)
	if !b.sessionAlive(bridge) {
		l.p2pConn.Store(nil)
		result.Tunnel.Close()
		mgr.Close()
		notify(false)
		return
	}

	// 双向证实通过：把工具流量切到隧道。复用 relay 握手协商出的同一把会话密钥
	// （key 由 code+双方 nonce 派生，与传输通道无关），不必在 P2P 上再握一次手，
	// 也就不存在新旧 key 的解密竞态。
	bridge.SwapConn(pc, sess)
	if h.dgramMux != nil {
		h.dgramMux.SetP2P(pc)
	}
	fmt.Fprintln(b.errw(), "MCP: 已切换到 "+result.Tunnel.Describe())

	b.mu.Lock()
	if b.bridge == bridge {
		b.activeResult.P2P = true
		b.activeResult.P2PPath = result.Tunnel.Path()
	}
	b.mu.Unlock()
	notify(true)

	// P2P 读循环：工具响应此后从隧道来。
	for {
		msg, err := pc.ReadMessage()
		if err != nil {
			if mode == p2p.P2PModeRequired {
				// required 明确表示不接受中转，隧道没了就拆会话，不能偷偷降级。
				l.p2pConn.Store(nil)
				pc.Close()
				mgr.Close()
				l.teardown(fmt.Errorf("tunnel_lost: P2P 隧道断开且 --p2p required 不接受中转回退（%w），请重新 connect", err))
				return
			}
			if l.resuming.Load() {
				// relay 这时还没重新接上，没有可以回落的通道。
				l.p2pConn.Store(nil)
				pc.Close()
				l.teardown(fmt.Errorf("tunnel_lost: 中转断开期间 P2P 隧道也断了（%w），请重新 connect", err))
				return
			}
			b.downgradeToRelay(h, bridge, pc, &l.p2pConn, l.helloAckCh, l.teardown, err, sess.Version)
			return
		}
		if l.consumeP2PControl(msg) {
			continue
		}
		dispatchHelpToolMessage(msg, bridge)
	}
}

// sessionAlive 报告 bridge 是否仍是当前活动会话。后台升级 goroutine 在动 bridge 之前
// 必须过这一关：teardown（relay 断 / --p2p required 超时）会把它换掉或清空。
func (b *HelpMCPBootstrap) sessionAlive(bridge *mcp.Bridge) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.bridge == bridge
}

// downgradeToRelay P2P 隧道中途断掉时把工具流量切回 relay，而不是判死整个会话——
// relay 信令通道此刻通常还活着（心跳一直在跑），没理由让用户重连。
//
// 切回必须重新握手：share 端 daemon 的响应出口仍指向已死的隧道，得让它 SwapConn
// 回 relay。share.handleRelayToolHello 正是为此设计的（见其注释），重发 ToolHello
// 即可让对端切回并给出新的会话密钥。
//
// 已知取舍：降级窗口内在途的 CallTool 收不到响应，会等到各自 ctx deadline 才失败
// （不主动 Disconnect，否则等于放弃整条会话）。P2P 中途断本就少见，比起原先直接
// 判死会话仍是净改善。
// errVersionChangedMidSession P2P 断开回中转重新握手时，对端给出的版本与首次握手不一致。
// 合法对端不会中途换版本，只可能是被替换或报文被篡改；不能给出"降级/重启"之类的指引。
var errVersionChangedMidSession = errors.New("对端在会话中途改变了工具协议版本（可能已被替换，或报文被篡改）")

func (b *HelpMCPBootstrap) downgradeToRelay(
	h *HelpMode,
	bridge *mcp.Bridge,
	pc *P2PConn,
	p2pConnPtr *atomic.Pointer[P2PConn],
	helloAckCh <-chan proto.HelloAck,
	teardown func(error),
	cause error,
	sessVersion string,
) {
	p2pConnPtr.Store(nil)
	pc.Close()

	if h.client.IsClosed() {
		// relay 也没了，会话确实结束。
		teardown(fmt.Errorf("tunnel_lost: 隧道已断开（%w），请重新 connect", cause))
		return
	}
	fmt.Fprintf(b.errw(), "MCP: P2P 隧道中断（%v），正在切回中转...\n", cause)

	// 排空可能残留的陈旧 Ack，否则会被当成本次握手的应答，派生出错误的 key。
	select {
	case <-helloAckCh:
	default:
	}

	// 与首次握手同样走「先试最高版本、被旧实现拒绝再按降序逐级试兼容锚点」，并按当前
	// relayDgram 过滤 CapDeskDatagram，确保两端对 DeskDatagram 的协商结果一致。
	relayDgram := h.relayDgram.Load()
	hello := proto.WithRelayDatagram(proto.NewHello(h.minProto, h.frontendCaps...), relayDgram)
	ack, err := sendToolHelloAwait(h.client, hello, helloAckCh)
	if err != nil {
		teardown(fmt.Errorf("tunnel_lost: P2P 中断后切回中转失败（%w），请重新 connect", err))
		return
	}
	if proto.ShouldRetryWithFallbackAnchor(ack, h.minProto) {
		for _, anchor := range proto.FallbackAnchorVersions(h.minProto) {
			hello = proto.WithRelayDatagram(proto.NewAnchorHello(anchor, h.minProto, h.frontendCaps...), relayDgram)
			if ack, err = sendToolHelloAwait(h.client, hello, helloAckCh); err != nil {
				teardown(fmt.Errorf("tunnel_lost: P2P 中断后切回中转失败（%w），请重新 connect", err))
				return
			}
			if ack.Accept || !proto.ShouldRetryWithFallbackAnchor(ack, h.minProto) {
				break
			}
		}
	}
	{
		// 重新走一遍完整的应答校验，而不是只看 Accept：降级回中转是重新握手，对端
		// （或中间人）在这里同样可能塞一个 Version:"1" 进来，绕过本端的 minProto 底线。
		newSess, err := h.sessionFromAck(ack, hello)
		if err != nil {
			// 版本不兼容不能原样透出：那条文本是命令行版的"加 --min-proto=1 重启"。
			// 首次握手已经谈成过，对端中途谈不成只可能是被替换或报文被篡改，不该引导降级。
			var incompat *proto.IncompatibleVersionError
			if errors.As(err, &incompat) {
				err = errVersionChangedMidSession
			}
			teardown(fmt.Errorf("tunnel_lost: P2P 中断后重新握手失败（%w），请重新 connect", err))
			return
		}
		// 版本必须与首次握手一致。下限放宽到 v1 时，一条伪造的 Version:"1" 应答能过
		// sessionFromAck，若照单全收，会话就在中途悄悄掉到 v1：connect 结果、复用判断和
		// GUI 状态都还以为是 v2，之后按默认下限的 connect 会复用一个实际跑在 v1 上的会话。
		if newSess.Version != sessVersion {
			teardown(fmt.Errorf("tunnel_lost: P2P 中断后重新握手失败（%w），请重新 connect", errVersionChangedMidSession))
			return
		}
		bridge.SwapConn(h.client, newSess)
		b.mu.Lock()
		if b.help == h {
			b.activeResult.DesktopReadOnly = newSess.PeerInputDisabled
		}
		b.mu.Unlock()
		if h.dgramMux != nil {
			h.dgramMux.SetP2P(nil)
		}
		b.mu.Lock()
		if b.bridge == bridge {
			b.activeResult.Datagram = newSess.DeskDatagram
			b.activeResult.P2P = false
			b.activeResult.P2PPath = ""
		}
		b.mu.Unlock()
		fmt.Fprintln(b.errw(), "MCP: 已切回中转模式，连接继续可用")
	}
	return
}

// sendToolHelloAwait 发一条 ToolHello 并等读循环把对应的 HelloAck 投过来。
// 超时按握手失败处理，由调用方决定怎么收场。
func sendToolHelloAwait(c *Client, hello proto.Hello, helloAckCh <-chan proto.HelloAck) (proto.HelloAck, error) {
	if err := c.SendMessage(proto.MsgToolHello, &hello); err != nil {
		return proto.HelloAck{}, err
	}
	select {
	case ack := <-helloAckCh:
		return ack, nil
	case <-time.After(15 * time.Second):
		return proto.HelloAck{}, errors.New("等待 ToolHelloAck 超时")
	}
}

type fileTransferArgs struct {
	LocalPath  string `json:"local_path"`
	RemotePath string `json:"remote_path"`
	// Offset 断点续传起点（字节）：upload seek 本地 + 远端 Append；
	// download seek 本地 + 远端 read_file offset。默认 0 = 从头。
	Offset int64 `json:"offset,omitempty"`
}

type fileTransferResult struct {
	Bytes  int64 `json:"bytes"`
	Chunks int   `json:"chunks"`
}

// chunkRetries 单 chunk 传输失败的重试次数（抗瞬时抖动）。隧道整体断开
// （tunnel_lost）时重试无用，会快速耗尽后返回，由调用方 reconnect + offset 续传。
const chunkRetries = 3

// toolCaller 抽象 bridge.CallTool，便于 upload/download 续传逻辑单测（*mcp.Bridge 满足之）。
type toolCaller interface {
	CallTool(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error)
}

// callToolRetry 对单 chunk 的 CallTool 做有限次递增退避（1s/2s/3s）重试。
func callToolRetry(ctx context.Context, br toolCaller, name string, args json.RawMessage) (json.RawMessage, error) {
	var lastErr error
	for attempt := 0; attempt <= chunkRetries; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(time.Duration(attempt) * time.Second):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		res, err := br.CallTool(ctx, name, args)
		if err == nil {
			return res, nil
		}
		lastErr = err
		// 隧道整体断开 / 未连接属不可恢复错误，重试无用——立即返回，
		// 让调用方 reconnect 后用 offset 续传，省掉 ~6s 空转。
		if e := err.Error(); strings.Contains(e, "tunnel_lost") || strings.Contains(e, "not_connected") {
			return nil, err
		}
	}
	return nil, lastErr
}

// upload_file: 本机 → 远端。复用 share 端 write_file 协议。
// uploadConcurrency 上传滑动窗口大小（同时在途的 write_file 数）。
// 取 1（顺序上传）：并发 WriteAt 失败时会在远端留空洞（高 offset 写了、低 offset 没写），
// 使「按远端 stat 大小续传」不安全（跳过空洞 → 文件损坏）。顺序上传保证远端大小恒等于
// 连续前缀，配合 transferLoop 的自动重连+续传能安全扛住网络抖动。代价是高 RTT 链路吞吐降，
// 但对「偶尔推二进制过跨境链路」的场景，正确性 + 带进度续传 >> 吞吐。
const uploadConcurrency = 1

// progressLoop 周期性把传输进度打到 w，直到 stop 关闭。done 由各 chunk goroutine
// 原子累加，total 为文件总大小（<=0 时只报已传字节）。
func progressLoop(w io.Writer, op, path string, done *atomic.Int64, total int64, stop <-chan struct{}) {
	ticker := time.NewTicker(800 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			logTransferProgressTo(w, op, path, done.Load(), total)
		}
	}
}

// logTransferProgress 输出一行传输进度到 stderr。只上终端、不写日志文件：路径是被协助机器上的（spec 6.8）。
func logTransferProgress(op, path string, done, total int64) {
	logTransferProgressTo(os.Stderr, op, path, done, total)
}

func logTransferProgressTo(w io.Writer, op, path string, done, total int64) {
	if w == nil {
		w = os.Stderr
	}
	const mib = 1 << 20
	if total > 0 {
		fmt.Fprintf(w, "[%s] %s %.1f%% (%.1f/%.1f MiB)\n",
			op, path, float64(done)/float64(total)*100, float64(done)/float64(mib), float64(total)/float64(mib))
	} else {
		fmt.Fprintf(w, "[%s] %s %.1f MiB\n", op, path, float64(done)/float64(mib))
	}
}

// upload_file: 本机 → 远端。流水线并发上传：串行读本地（保证 offset 顺序分配）+
// 并发 write_file(绝对 offset，pwrite 幂等可乱序)，滑动窗口限并发。
//   - 从头传（offset=0）：先同步 truncate 远端为空，再并发填充（offset 写不 truncate）。
//   - 续传（offset>0）：以远端实际大小（stat）为续传点。
//   - 失败：建议从头重传（offset=0）——并发 WriteAt 不保证连续，失败可能留洞，
//     从头 truncate 重传才保证正确（隧道修复后单次成功率高，从头重传成本可接受）。
func (b *HelpMCPBootstrap) doUploadFile(ctx context.Context, br toolCaller, raw json.RawMessage) (json.RawMessage, error) {
	var a fileTransferArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, fmt.Errorf("bad args: %w", err)
	}
	if a.LocalPath == "" || a.RemotePath == "" {
		return nil, fmt.Errorf("local_path and remote_path required")
	}
	f, err := os.Open(a.LocalPath)
	if err != nil {
		return nil, fmt.Errorf("open local %q: %w", a.LocalPath, err)
	}
	defer f.Close()

	if a.Offset > 0 {
		// 续传以「远端文件实际大小」为准，而非信任调用方 offset：消除"写成功但响应丢致
		// 重复"的膨胀（详见 TestUploadResumeDedupsByRemoteSize）。
		statArgs, _ := json.Marshal(struct {
			Path string `json:"path"`
		}{Path: a.RemotePath})
		if res, serr := br.CallTool(ctx, "stat", statArgs); serr == nil {
			var st struct {
				Size int64 `json:"size"`
			}
			if json.Unmarshal(res, &st) == nil && st.Size >= 0 {
				a.Offset = st.Size
			}
		} else {
			a.Offset = 0 // 远端文件不存在 / stat 失败：从头传
		}
		if _, err := f.Seek(a.Offset, io.SeekStart); err != nil {
			return nil, fmt.Errorf("seek local %q to offset %d: %w", a.LocalPath, a.Offset, err)
		}
	}

	var totalSize int64
	if fi, e := f.Stat(); e == nil {
		totalSize = fi.Size()
	}

	// 从头传：先同步 truncate 远端为空（offset 写模式不 truncate，需先清空避免旧内容残留）。
	// total 是给 share 端显示进度的提示（见 agent.parseTransfer），旧版 share 端会忽略这个
	// 未知字段，不影响兼容。
	if a.Offset == 0 {
		truncArgs, _ := json.Marshal(struct {
			Path    string `json:"path"`
			Content []byte `json:"content"`
			Create  bool   `json:"create"`
			Total   int64  `json:"total,omitempty"`
		}{Path: a.RemotePath, Content: []byte{}, Create: true, Total: totalSize})
		if _, err := callToolRetry(ctx, br, "write_file", truncArgs); err != nil {
			return nil, fmt.Errorf("truncate remote %q: %w", a.RemotePath, err)
		}
	}

	// 流水线并发上传
	var doneBytes atomic.Int64
	doneBytes.Store(a.Offset)
	progStop := make(chan struct{})
	go progressLoop(b.progressOut(), "upload", a.RemotePath, &doneBytes, totalSize, progStop)

	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sem := make(chan struct{}, uploadConcurrency)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	setErr := func(e error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = e
			cancel() // 唤醒在途 goroutine 与派发循环快速收尾
		}
		mu.Unlock()
	}
	hasErr := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return firstErr != nil
	}

	total := a.Offset
	var chunks int
	offset := a.Offset
	buf := make([]byte, fileTransferChunk)
	for {
		if hasErr() {
			break
		}
		n, rerr := io.ReadFull(f, buf)
		// ReadFull 在最后一块（短读）返回 ErrUnexpectedEOF + n>0；EOF 表示 n==0。
		eof := errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF)
		if !eof && rerr != nil {
			setErr(fmt.Errorf("read local %q: %w", a.LocalPath, rerr))
			break
		}
		if n == 0 {
			break // 空文件已由上面的 truncate 建好；续传到末尾亦在此结束
		}
		data := make([]byte, n) // 拷贝（buf 下轮复用）
		copy(data, buf[:n])
		at := offset
		offset += int64(n)
		total += int64(n)
		chunks++

		select {
		case sem <- struct{}{}:
		case <-cctx.Done():
			// 两条取消源都会走到这里：setErr 内部取消（firstErr 已置，下面 hasErr 直接 break），
			// 以及外部 ctx 取消（notifications/cancelled、GUI 超时）。后者 firstErr 仍是 nil，
			// 必须在此显式置错，否则 (a) 下面 hasErr 为假会继续起 worker，而 worker 的
			// `defer <-sem` 没有配对的 put，sem 容量只有 1，wg.Wait 必然永久阻塞；
			// (b) 即便 break 掉，firstErr 为 nil 会让本函数谎报上传成功，而 total 里
			// 含着从未写到远端的 chunk——续传正是按远端 stat size 去重的，会被带坏。
			// setErr 只在 firstErr==nil 时生效，不会盖掉真正的失败原因。
			setErr(fmt.Errorf("upload to remote %q cancelled at offset %d (re-call upload_file with offset=%d to resume): %w", a.RemotePath, at, at, cctx.Err()))
		}
		if hasErr() {
			break
		}
		wg.Add(1)
		go func(data []byte, at int64) {
			defer wg.Done()
			defer func() { <-sem }()
			wargs, _ := json.Marshal(struct {
				Path    string `json:"path"`
				Content []byte `json:"content"`
				At      int64  `json:"at"`
				Total   int64  `json:"total,omitempty"`
			}{Path: a.RemotePath, Content: data, At: at, Total: totalSize})
			if _, err := callToolRetry(cctx, br, "write_file", wargs); err != nil {
				setErr(fmt.Errorf("upload to remote %q failed near offset %d (reconnect and re-call upload_file with offset=0 to resume from scratch): %w", a.RemotePath, at, err))
				return
			}
			doneBytes.Add(int64(len(data)))
		}(data, at)

		if eof {
			break
		}
	}
	wg.Wait()
	close(progStop)
	if firstErr != nil {
		return nil, firstErr
	}
	logTransferProgressTo(b.progressOut(), "upload", a.RemotePath, total, totalSize) // 收尾打印 100%
	return json.Marshal(fileTransferResult{Bytes: total, Chunks: chunks})
}

// download_file: 远端 → 本机。复用 share 端 read_file（已支持 offset）协议，循环到 EOF。
// 断点续传（offset>0）：打开已有本地文件 seek 到 offset，从远端 offset 续读，不 truncate。
// 每个 chunk 走 callToolRetry；彻底失败时 error 带已传偏移供 reconnect 后续传。
func (b *HelpMCPBootstrap) doDownloadFile(ctx context.Context, br toolCaller, raw json.RawMessage) (json.RawMessage, error) {
	var a fileTransferArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, fmt.Errorf("bad args: %w", err)
	}
	if a.LocalPath == "" || a.RemotePath == "" {
		return nil, fmt.Errorf("local_path and remote_path required")
	}
	var f *os.File
	var err error
	if a.Offset > 0 {
		// 续传：打开已有文件并 seek，不 truncate
		f, err = os.OpenFile(a.LocalPath, os.O_WRONLY, 0644)
		if err == nil {
			_, err = f.Seek(a.Offset, io.SeekStart)
		}
	} else {
		f, err = os.Create(a.LocalPath)
	}
	if err != nil {
		return nil, fmt.Errorf("open local %q: %w", a.LocalPath, err)
	}
	defer f.Close()

	// 中途失败不回滚，本地留半截文件；调用方可 reconnect 后 offset 续传。
	total := a.Offset
	var chunks int
	// 进度显示：先 stat 远端拿总大小（拿不到则只报已传字节）
	var totalSize int64
	dstatArgs, _ := json.Marshal(struct {
		Path string `json:"path"`
	}{Path: a.RemotePath})
	if res, serr := br.CallTool(ctx, "stat", dstatArgs); serr == nil {
		var st struct {
			Size int64 `json:"size"`
		}
		if json.Unmarshal(res, &st) == nil {
			totalSize = st.Size
		}
	}
	var doneBytes atomic.Int64
	doneBytes.Store(a.Offset)
	progStop := make(chan struct{})
	go progressLoop(b.progressOut(), "download", a.LocalPath, &doneBytes, totalSize, progStop)
	defer close(progStop)
	for {
		rargs, _ := json.Marshal(struct {
			Path   string `json:"path"`
			Offset int64  `json:"offset"`
			Length int64  `json:"length"`
			Total  int64  `json:"total,omitempty"` // share 端显示进度用，旧版 share 端忽略
		}{
			Path:   a.RemotePath,
			Offset: total,
			Length: fileTransferChunk,
			Total:  totalSize,
		})
		resraw, err := callToolRetry(ctx, br, "read_file", rargs)
		if err != nil {
			return nil, fmt.Errorf("download from remote %q failed at offset %d (reconnect and re-call download_file with offset=%d to resume): %w", a.RemotePath, total, total, err)
		}
		var rres struct {
			Bytes []byte `json:"bytes"`
			EOF   bool   `json:"eof"`
		}
		if err := json.Unmarshal(resraw, &rres); err != nil {
			return nil, fmt.Errorf("decode chunk %d from remote %q: %w", chunks, a.RemotePath, err)
		}
		if len(rres.Bytes) > 0 {
			if _, err := f.Write(rres.Bytes); err != nil {
				return nil, fmt.Errorf("write chunk %d to local %q: %w", chunks, a.LocalPath, err)
			}
			total += int64(len(rres.Bytes))
			doneBytes.Store(total)
		}
		chunks++
		if rres.EOF {
			break
		}
		if len(rres.Bytes) == 0 {
			// 防御：share 端不返 EOF 也不返 bytes 时退出，避免死循环
			return nil, fmt.Errorf("empty chunk without EOF from remote %q at offset %d", a.RemotePath, total)
		}
	}
	logTransferProgressTo(b.progressOut(), "download", a.LocalPath, total, totalSize) // 收尾打印 100%
	return json.Marshal(fileTransferResult{Bytes: total, Chunks: chunks})
}
