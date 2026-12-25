package mcp

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"github.com/remote-assist/tool/internal/deskfec"
	"github.com/remote-assist/tool/internal/proto"
)

// callToolFallbackTimeout 是 Bridge.CallTool 的兜底 deadline，仅在调用方没在 ctx
// 上显式设过 deadline 时生效。
//
// 设计意图：
//   - 调用方（MCP server / 测试代码）若已通过 ctx.WithDeadline 表达了"我愿意等多久"，
//     就尊重调用方意图；这样长跑工具（exec 默认 5 分钟、grep 大仓库等）只要 ctx
//     deadline 够长就不会被 bridge 多事切掉。
//   - 调用方没设 deadline → 加一个保守的 10 分钟兜底，防止单条 ToolResp 永远不来
//     导致 MCP server 整个挂死，又不至于把合理长跑工具误杀。
//
// 上一版用 time.After(60s) 硬切：太短，60s 内跑不完的工具被误杀（回归 bug）。
const (
	// callToolFallbackTimeout 长跑工具（exec / 大仓库 grep / glob / 文件分块传输）的兜底上限。
	callToolFallbackTimeout = 10 * time.Minute
	// callToolQuickFallbackTimeout 元数据类快工具的兜底上限：当 ToolResp 被丢或隧道
	// 异常时快速失败，不必干等 10 分钟。只用于“确定性快、输出有界”的工具，避免重蹈
	// 上面提到的“60s 硬切误杀长跑工具”覆辙。
	callToolQuickFallbackTimeout = 2 * time.Minute
	// ptyOpenFallbackTimeout pty_open 长会话的兜底上限。
	ptyOpenFallbackTimeout = 24 * time.Hour
)

// fallbackTimeoutFor 按工具名选择兜底超时。只有确定快、输出有界的元数据类工具走短
// 兜底；exec/grep/glob/read_file/write_file/文件传输等可能合理长跑的仍用 10 分钟。
func fallbackTimeoutFor(name string) time.Duration {
	switch name {
	case "stat", "list_dir", "process_list", "process_kill", "tail_log", "screen_capture", "input",
		"list_windows", "focus_window", "webrtc_signal",
		"pty_write", "pty_resize", "pty_close":
		return callToolQuickFallbackTimeout
	case "pty_open", "desktop_stream":
		// 真终端与桌面推流都是无终止的长流，不能被 10 分钟兜底误杀（与 agent.PTYOpenTimeout 一致）。
		return ptyOpenFallbackTimeout
	default:
		return callToolFallbackTimeout
	}
}

// MsgConn help 端发给 share 端的对外契约（client.Client 已经实现 SendMessage）
type MsgConn interface {
	SendMessage(t proto.MessageType, payload interface{}) error
}

// Bridge MCP server <-> 隧道工具消息
type Bridge struct {
	connMu sync.RWMutex // 保护 conn/sess：P2P 热升级会在读循环外并发替换二者
	conn   MsgConn
	// sess 会话密钥 + 协商出的协议版本。二者必须一起替换，理由见 proto.Session。
	sess      proto.Session
	nextID    uint64
	pending   sync.Map    // id -> chan toolReply
	streamCbs sync.Map    // id -> *streamRecv，仅流式调用登记
	closed    atomic.Bool // 隧道断开后置 true，CallTool 立即快速失败
	closeMu   sync.Mutex  // 串行化 Disconnect，避免重复广播

	// 桌面流数据报接收（工具协议 v3）：dgramCalls 只给 desktop_stream 调用登记重组器；
	// dgramMu 保护接收器与循环生命周期（SetDatagram / SwapConn 重启）。
	dgramMu       sync.Mutex
	dgramReceiver DatagramReceiver
	dgramCancel   context.CancelFunc
	dgramCalls    sync.Map     // id -> *dgramCall
	dgramActive   atomic.Int32 // 活跃的 desktop_stream 调用数；为空时数据报直接丢弃不做解析
}

// DatagramReceiver 阻塞读下一条 QUIC 数据报（*client.Client 实现）。ctx 取消或连接
// 关闭（含重连换连接）时返回错误。
type DatagramReceiver interface {
	ReceiveDatagram(ctx context.Context) ([]byte, error)
}

// dgramCall 是一次 desktop_stream 调用的数据报重组状态与反馈计数。
type dgramCall struct {
	dec *deskfec.Decoder

	mu            sync.Mutex
	started       time.Time
	framesOK      uint32
	framesBad     uint32
	shardsRecv    uint32
	bytes         uint64
	lastComplete  time.Time
	lastAlive     time.Time // 最近一次收到该调用的可靠桌面保活心跳（静止画面没有数据报帧，但流还活着）
	stalledLogged bool

	// 按 frameSeq 顺序交付（H.264/H.265 参考链严格依赖前一帧：乱序/缺帧直接送进解码器
	// 会花屏到下一个关键帧）。数据报可乱序/丢失，这里把完成帧排成一条有序链：
	// 缺帧超过容忍窗口后进入 waitKey，丢弃后续 P 帧直到下一个关键帧再恢复交付。
	synced   bool                     // 已有交付基准（首帧关键帧，或从关键帧恢复后）
	nextSeq  uint32                   // 下一个期望交付的 frameSeq
	waitKey  bool                     // 缺帧后等待关键帧
	gapSince time.Time                // 首次发现缺帧的时间
	pending  map[uint32]*dgramDeliver // 早于缺帧完成、待按序交付的帧

	// PLI（Picture Loss Indication）节流与立即唤醒通道：进入 waitKey 时不必干等
	// 500ms 周期报告，立即通过 pliCh 唤醒 dgramReportLoop 发一条 NeedKeyframe 报告。
	lastPLISent time.Time
	pliCh       chan struct{}

	// 排队延迟估算（30s 滑动最小重组耗时基线）：多片帧的重组耗时减去无拥塞基线即为
	// 近似网络排队增量，帮助发送端区分无线随机突发丢包与真拥塞排队。
	minSpreadMs int64
	minSpreadAt time.Time
	winQueueMs  int32
}

// dgramDeliver 一帧已通过 AEAD 验真、等待按序交付的桌面帧。
type dgramDeliver struct {
	seq   uint32
	key   bool
	plain []byte
}

// 数据报顺序交付参数（var 仅测试可调）。
var (
	// dgramReorderWait 发现缺帧后等待迟到帧的最长时间；超过即判丢帧并转等关键帧。
	dgramReorderWait = 100 * time.Millisecond
	// dgramMaxPending 乱序待交付帧上限，防止异常流量堆积内存。
	dgramMaxPending = 8
)

// dgramPlainKeyframe 判断已解密的桌面帧是否关键帧（RATF 头：magic[4] version codec flags
// ...，DesktopFlagKeyframe = 1<<1）。H.264 IDR / JPEG 全帧可独立解码，用于缺帧后重同步。
func dgramPlainKeyframe(p []byte) bool {
	return len(p) >= 36 && p[0] == 'R' && p[1] == 'A' && p[2] == 'T' && p[3] == 'F' && p[6]&(1<<1) != 0
}

// isDesktopHeartbeatData 判断桌面帧是否 36 字节无载荷保活心跳（RATF 头 flags 的
// Unchanged 位 1<<2，与 tools.DesktopFlagUnchanged 一致）。心跳走可靠流，不参与数据报
// 帧序；收到它说明流还活着，即使画面静止没有数据报视频帧也不该判数据报停摆。
func isDesktopHeartbeatData(p []byte) bool {
	return len(p) == 36 && p[0] == 'R' && p[1] == 'A' && p[2] == 'T' && p[3] == 'F' && p[6]&(1<<2) != 0
}

// desktopStreamDatagramDisabled 报告本次 desktop_stream 请求是否显式要求强制可靠流
// （datagram:false）。此时 help 不该起数据报反馈循环，更不该在 8 秒后误报「数据报停摆」。
func desktopStreamDatagramDisabled(args json.RawMessage) bool {
	var a struct {
		Datagram *bool `json:"datagram"`
	}
	if json.Unmarshal(args, &a) != nil || a.Datagram == nil {
		return false
	}
	return !*a.Datagram
}

// 数据报反馈节奏（var 仅测试可调）。
var (
	// dgramReportInterval 周期反馈间隔。
	dgramReportInterval = 500 * time.Millisecond
	// dgramPLIMinInterval 立即发送 PLI 关键帧请求的最小间隔，防止连续丢帧时反复轰炸。
	dgramPLIMinInterval = 250 * time.Millisecond
	// dgramSpreadBaselineTTL 最小帧重组耗时基线的刷新周期（同 MinRttWindow 30s 思路）。
	dgramSpreadBaselineTTL = 30 * time.Second
	// dgramStallAfter 收到过完整帧之后，这么久没有新的完整帧才判 stalled（UDP 中途被封等）。
	// 必须容忍发送侧 ABR 改档重建编码器的停顿：QSV HEVC 重新初始化约 2.8s，加上重启
	// 与首个关键帧可能接近 3s；判得太短会把一次正常改档误判为数据报断流并永久回退可靠流。
	dgramStallAfter = 4 * time.Second
	// dgramStartupStallAfter 从未收到完整帧时的启动宽限。首次 desktop_stream 要先探测
	// 可用硬件编码器（ffmpeg 试编）再拉起编码器，冷启动可能 3~5s，宽限给足 8s；真的
	// 数据报不通（UDP 被封）8s 后仍会判停摆并回退可靠流。
	dgramStartupStallAfter = 8 * time.Second
)

// SetDatagram 设置（或清空，传 nil）数据报接收器并启动接收循环。旧循环随 cancel 退出；
// 连接断开后循环自行结束，下一次 SwapConn/SetDatagram 会重启。
func (b *Bridge) SetDatagram(recv DatagramReceiver) {
	b.dgramMu.Lock()
	defer b.dgramMu.Unlock()
	b.setDatagramLocked(recv)
}

func (b *Bridge) setDatagramLocked(recv DatagramReceiver) {
	if b.dgramCancel != nil {
		b.dgramCancel()
		b.dgramCancel = nil
	}
	b.dgramReceiver = recv
	if recv == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	b.dgramCancel = cancel
	go b.dgramLoop(ctx, recv)
}

// dgramLoop 持续收数据报并交给 HandleDatagram。ReceiveDatagram 出错（连接关闭/重连换
// 连接）时退出，由 SwapConn/SetDatagram 负责重启。
func (b *Bridge) dgramLoop(ctx context.Context, recv DatagramReceiver) {
	for {
		buf, err := recv.ReceiveDatagram(ctx)
		if err != nil || ctx.Err() != nil {
			return
		}
		// 没人在看桌面流时不做任何解析：既省 CPU，也让对端（或异常流量）发来的数据报
		// 在空转期几乎零成本被丢弃。
		if b.dgramActive.Load() == 0 {
			continue
		}
		b.HandleDatagram(buf)
	}
}

// HandleDatagram 处理一条来自 relay 的 QUIC 数据报（help 侧）：按分片头 callID 找重组器
// → FEC 恢复整帧 → AEAD 验真 → 交给该调用的流回调（不经可靠流的 Seq 空洞账本——数据报
// 丢帧是常态，视频丢一帧不该把整次调用判成 stream_incomplete）。损坏/未认证/未知调用一律
// 静默丢弃。
func (b *Bridge) HandleDatagram(dgram []byte) {
	h, ok := deskfec.ParseHeader(dgram)
	if !ok {
		return
	}
	v, ok := b.dgramCalls.Load(h.CallID)
	if !ok {
		return
	}
	dc := v.(*dgramCall)
	now := time.Now()
	dc.mu.Lock()
	dc.shardsRecv++
	dc.bytes += uint64(len(dgram))
	done, err := dc.dec.FeedHeader(h, dgram, now)
	dc.mu.Unlock()
	if err != nil || done == nil {
		return
	}
	_, sess := b.snapshot()
	if !sess.Active() {
		dc.mu.Lock()
		dc.dec.Reject(done.FrameSeq)
		dc.framesBad++
		dc.mu.Unlock()
		return
	}
	hdr := done.Header
	plain, err := proto.AEADOpen(&sess.Key, done.Sealed, proto.DeskFrameAAD(hdr.CallID, hdr.FrameSeq, hdr.CipherLen, int(hdr.BlockCount), hdr.DataShards, hdr.ParityShards))
	dc.mu.Lock()
	if err != nil {
		// 换了 key / 篡改 / 混帧：整帧丢弃；Reject 允许后续真分片重新触发重组。
		dc.dec.Reject(done.FrameSeq)
		dc.framesBad++
		dc.mu.Unlock()
		return
	}
	if int(hdr.BlockCount)*hdr.DataShards > 1 {
		dc.observeSpreadLocked(done.Assembly, now)
	}
	wasWaitKey := dc.waitKey
	out := dc.acceptFrameLocked(done.FrameSeq, plain, dgramPlainKeyframe(plain), now)
	triggerPLI := dc.waitKey && !wasWaitKey && (dc.lastPLISent.IsZero() || now.Sub(dc.lastPLISent) >= dgramPLIMinInterval)
	if triggerPLI {
		dc.lastPLISent = now
	}
	pliCh := dc.pliCh
	dc.mu.Unlock()
	if triggerPLI && pliCh != nil {
		select {
		case pliCh <- struct{}{}:
		default:
		}
	}
	if len(out) == 0 {
		return
	}
	sv, ok := b.streamCbs.Load(hdr.CallID)
	if !ok {
		return
	}
	recv := sv.(*streamRecv)
	for i := range out {
		recv.deliverDatagram(out[i].plain)
	}
}

// acceptFrameLocked 把一帧已完成 AEAD 验真的数据报帧排入顺序交付链，返回可立即交付的
// 帧（按 frameSeq 递增）。调用方须持有 dc.mu。
//
// 规则：H.264/H.265 的 P 帧严格依赖前一帧，乱序/缺帧时送进浏览器只会花屏到下一个
// 关键帧；数据报本身可乱序、可丢，所以这里只在「连续」时交付，关键帧（可独立解码）
// 随时可以建立新基准并把缓存的后续连续帧接上。
func (dc *dgramCall) acceptFrameLocked(seq uint32, plain []byte, key bool, now time.Time) []dgramDeliver {
	f := &dgramDeliver{seq: seq, key: key, plain: plain}
	if dc.pending == nil {
		dc.pending = make(map[uint32]*dgramDeliver)
	}

	if key {
		// 关键帧：丢弃比它旧/同序号的缓存（属于断掉或旧链），交付它，再按序接上缓存中
		// 连续的后继帧（它们依赖的这个关键帧已经交付）。
		for s := range dc.pending {
			if s <= seq {
				delete(dc.pending, s)
			}
		}
		dc.waitKey = false
		dc.synced = true
		dc.nextSeq = seq + 1
		dc.dec.Commit(seq)
		dc.framesOK++
		dc.lastComplete = now
		out := []dgramDeliver{*f}
		if len(dc.pending) > 0 {
			dc.gapSince = now
		} else {
			dc.gapSince = time.Time{}
		}
		return dc.drainPendingLocked(out, now)
	}

	// 非关键帧：仅当已同步且正是下一个期望帧才交付；过期帧丢弃。
	if dc.synced && seq == dc.nextSeq {
		dc.dec.Commit(seq)
		dc.framesOK++
		dc.lastComplete = now
		dc.nextSeq++
		if len(dc.pending) == 0 {
			dc.gapSince = time.Time{}
		} else {
			dc.gapSince = now
		}
		return dc.drainPendingLocked([]dgramDeliver{*f}, now)
	}
	if dc.synced && seq < dc.nextSeq {
		dc.dec.Commit(seq)
		return nil
	}
	if dc.waitKey {
		// 已判定缺帧/乱序超时：只等关键帧，期间到达的 P 帧传输本身是完好的，
		// 仅做解码层跳过并用 Release 释放重组态（不推进 highWater，避免先凑齐的小 P 帧
		// 杀死仍在收片中的大关键帧），且绝不计入 framesBad。
		dc.dec.Release(seq)
		return nil
	}
	// 乱序晚到的 P 帧（缺帧或还没基准）：先缓存，超过容忍窗口/缓存上限就判丢帧、
	// 转等关键帧。
	if dc.gapSince.IsZero() {
		dc.gapSince = now
	}
	if len(dc.pending) >= dgramMaxPending || now.Sub(dc.gapSince) >= dgramReorderWait {
		dc.waitKey = true
		dc.dropPendingLocked()
		dc.dec.Release(seq)
		return nil
	}
	// 已验真并暂存到 pending：立即从重组器释放密文与在途槽位（不推进 highWater），
	// 避免占满 Decoder.maxInFlight 驱逐正在等待分片的缺口帧。
	dc.dec.Release(seq)
	dc.pending[seq] = f
	return nil
}

// drainPendingLocked 交付缓存中紧随 nextSeq 的连续帧（调用方须持有 dc.mu）。
func (dc *dgramCall) drainPendingLocked(out []dgramDeliver, now time.Time) []dgramDeliver {
	if !dc.synced {
		return out
	}
	for {
		p, ok := dc.pending[dc.nextSeq]
		if !ok {
			break
		}
		delete(dc.pending, dc.nextSeq)
		dc.dec.Commit(dc.nextSeq)
		dc.framesOK++
		dc.lastComplete = now
		out = append(out, *p)
		dc.nextSeq++
	}
	if len(dc.pending) == 0 {
		dc.gapSince = time.Time{}
	}
	return out
}

// dropPendingLocked 丢弃全部缓存的乱序帧：它们都依赖已经缺失的参考帧，送进解码器只会
// 花屏。pending 中的帧在入队时均已 Release，这里仅淘汰确认超时的缺口帧 nextSeq（不推到
// maxSeq，避免误杀仍在重组中的大关键帧），且仅记 1 次坏帧。调用方须持有 dc.mu。
func (dc *dgramCall) dropPendingLocked() {
	if len(dc.pending) > 0 {
		if dc.synced && dc.nextSeq > 0 {
			dc.dec.Commit(dc.nextSeq)
		}
		dc.framesBad++
	}
	dc.pending = nil
	dc.gapSince = time.Time{}
}

// observeSpreadLocked 根据多片帧的重组跨度更新排队延迟基线与本窗口最大排队增量。调用方须持 dc.mu。
func (dc *dgramCall) observeSpreadLocked(spread time.Duration, now time.Time) {
	ms := spread.Milliseconds()
	if ms < 0 {
		ms = 0
	}
	if dc.minSpreadAt.IsZero() || now.Sub(dc.minSpreadAt) >= dgramSpreadBaselineTTL || ms < dc.minSpreadMs {
		dc.minSpreadMs = ms
		dc.minSpreadAt = now
	}
	excess := ms - dc.minSpreadMs
	if excess > 60000 {
		excess = 60000
	}
	if int32(excess) > dc.winQueueMs {
		dc.winQueueMs = int32(excess)
	}
}

// dgramReportLoop 周期把数据报通道的统计反馈给 share（经可靠控制连接，MsgDeskReport）；
// 收到 pliCh 唤醒时立即发送带 NeedKeyframe+PLIOnly 的快捷反馈，不等下一个 500ms 周期，
// 且不截断完整 500ms 丢帧率统计窗。
func (b *Bridge) dgramReportLoop(ctx context.Context, id uint64, dc *dgramCall) {
	t := time.NewTicker(dgramReportInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-dc.pliCh:
			b.sendDeskReport(id, dc, time.Now(), true)
		case now := <-t.C:
			b.sendDeskReport(id, dc, now, false)
		}
	}
}

func (b *Bridge) sendDeskReport(id uint64, dc *dgramCall, now time.Time, pliOnly bool) {
	dc.mu.Lock()
	if !pliOnly {
		dc.dec.Expire(now) // 让超时未完成的帧计入坏帧
		// 缓存的乱序帧等缺帧超过容忍窗口仍没等到：判丢帧转等关键帧，别让它们一直占着。
		if dc.synced && !dc.waitKey && len(dc.pending) > 0 && now.Sub(dc.gapSince) >= dgramReorderWait {
			dc.waitKey = true
			dc.dropPendingLocked()
		}
	}
	needKey := dc.waitKey
	if pliOnly && !needKey {
		// 唤醒后关键帧已及时到达：无需再发多余 PLI。
		dc.mu.Unlock()
		return
	}
	if needKey {
		dc.lastPLISent = now
	}
	maxRun := dc.dec.TakeMaxRunLost()
	if maxRun > 0xffff {
		maxRun = 0xffff
	}
	var body proto.DeskReportBody
	var stallFor time.Duration
	logStall := false
	if pliOnly {
		body = proto.DeskReportBody{
			FramesOK:     dc.framesOK,
			FramesBad:    dc.framesBad + uint32(dc.dec.ExpiredFrames()),
			ShardsRecv:   dc.shardsRecv,
			Bytes:        dc.bytes,
			TsMs:         now.UnixMilli(),
			NeedKeyframe: true,
			PLIOnly:      true,
			MaxRunLost:   uint16(maxRun),
		}
	} else {
		alive := dc.lastComplete
		// 仅在至少收到过一帧完整数据报后，可靠流保活心跳才算数据报通道仍活着（静止画面）；
		// 若从未收到过完整数据报（UDP 被封且桌面静止），心跳不得掩盖停摆，按启动宽限触发回退。
		if !dc.lastComplete.IsZero() && dc.lastAlive.After(alive) {
			alive = dc.lastAlive
		}
		queueMs := dc.winQueueMs
		dc.winQueueMs = 0
		body = proto.DeskReportBody{
			FramesOK:     dc.framesOK,
			FramesBad:    dc.framesBad + uint32(dc.dec.ExpiredFrames()),
			ShardsRecv:   dc.shardsRecv,
			Bytes:        dc.bytes,
			TsMs:         now.UnixMilli(),
			NeedKeyframe: needKey,
			MaxRunLost:   uint16(maxRun),
			QueueMs:      queueMs,
		}
		if !alive.IsZero() {
			stallFor = now.Sub(alive)
			body.Stalled = stallFor >= dgramStallAfter
		} else {
			stallFor = now.Sub(dc.started)
			body.Stalled = stallFor >= dgramStartupStallAfter
		}
		logStall = body.Stalled && !dc.stalledLogged
		if logStall {
			dc.stalledLogged = true
		}
	}
	dc.mu.Unlock()
	if logStall {
		log.Printf("mcp: desktop_stream id=%d 数据报停摆（%.1fs 无完整帧/保活；OK=%d Bad=%d），已请 share 切回可靠流",
			id, stallFor.Seconds(), body.FramesOK, body.FramesBad)
	}
	conn, sess := b.snapshot()
	if conn == nil || !sess.Active() {
		return
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return
	}
	ct, err := proto.AEADSeal(&sess.Key, raw, proto.DeskReportAAD(id))
	if err != nil {
		return
	}
	_ = conn.SendMessage(proto.MsgDeskReport, &proto.DeskReport{ID: id, Body: ct})
}

// deliverDatagram 把数据报恢复出的桌面帧按序交给回调（不进按 lane 的 Seq 空洞账本）。
func (s *streamRecv) deliverDatagram(data []byte) {
	if s == nil || s.cb == nil || len(data) == 0 {
		return
	}
	s.cb("desktop", data)
}

// maxTrackedGaps 限制 missing 集合的规模。正常的乱序只发生在 relay⇄P2P 热切换那一瞬，
// 在途帧不过几个；真出现巨大的空洞说明是成片丢帧（或对端 Seq 乱来），此时没必要再逐个
// 登记等它补齐——结论已经确定是"这次调用不完整"，记个数就够。
const maxTrackedGaps = 4096

// streamGapSettle 发现空洞后允许迟到帧补齐的宽限期。
//
// help 端在 P2P 升级后同时跑两条读循环（relay 的那条按设计不会停，见 help_bootstrap.go
// 「始终投递」），share 端换出口也不是原子的，所以最终 ToolResp 可能走 P2P 先到，而同一
// 次调用的最后几帧还在 relay 上飞。不给宽限就会把一次完全正常的调用判成 stream_incomplete。
// 只在真的检测到空洞时才付这点等待，正常路径零开销。
const (
	streamGapSettle     = 300 * time.Millisecond
	streamGapSettleStep = 20 * time.Millisecond
)

// toolReply 一次调用的结局。
//
// local 标记这条结果是 bridge 自己合成的（Disconnect 唤醒在途调用），而不是从线上收来的。
// 两者必须分得开：线上响应要先过 AEAD 验真才能采信，本地合成的结果既没有也不需要密文，
// 混在一起的话隧道一断，调用方看到的是"响应未加封（对端过旧，或响应被篡改）"，而不是
// 真正的原因"隧道断了，请重新 connect"。
type toolReply struct {
	resp  proto.ToolResp
	local bool
}

// streamRecv 一次流式调用的接收状态：回调 + Seq 完整性。
//
// StreamChunk.Seq 以前是只写不读的：share 端每帧递增，help 端从来不看。于是任何一处丢帧
// （relay 限流丢弃、AEAD 解密失败）都表现为"输出中间静静少了几 KB，最终 ToolResp 仍然
// OK"——调用方拿到一份看起来完整、实际被挖空的结果。这里补上校验：一旦发现空洞就记下，
// 调用结束时把整次调用判为失败，宁可报错也不交出残缺输出。
//
// 注意这里必须容忍乱序，不能简单地"Seq != 期望值就算丢"：见 streamGapSettle 的说明。
type streamRecv struct {
	cb func(stream string, data []byte)

	mu sync.Mutex
	// lanes 按通道分支各维护一份「期望序号 + 空洞」。单 lane 会话只有 0 一项，行为与
	// 原先的 next/missing 完全一致；多 lane 会话里两条路各自独立递增 Seq，到达顺序
	// 必然交错，若共用一个序列，正常交错会被逐帧判成丢帧。
	lanes    map[uint8]*laneRecv
	overflow int  // 所有 lane 合计：超出 maxTrackedGaps 后不再逐个登记，只累加
	finished bool // 收到经过认证的 Fin=true 终止帧
	// laneEnds 是 Fin 帧声明的「每条 lane 的下一号」。空表示对端没声明（老语义）；
	// 非空时收尾要逐 lane 比对，后缀缺帧同样判不完整——单靠空洞反推看不到后缀。
	laneEnds map[uint8]uint32
	// damaged 记录「帧到了但内容用不了」（AEAD 解密失败）的 (lane, seq)。按序号记而不是
	// 只计数：出口写失败换路重发时，第一份可能损坏、第二份完好——那一帧其实已经送达，
	// 收下它并把计数冲掉，才符合「换路是为了让这一帧送到」的目的。真正一直解不开的帧
	// 会被计入 gapCount，收尾判 stream_incomplete。
	damaged map[streamFrameKey]struct{}
	// damagedOverflow 是 damaged 表超过 maxTrackedDamaged 之后只增不减的计数。损坏帧的
	// Seq 落在明文里，持续损坏的长会话（或伪造帧）能把表撑大，所以必须有上界；超限之后
	// 无法再把重发的好帧与已坏帧对上，只能保守地按失败计。
	damagedOverflow int
}

// streamFrameKey 定位一帧：Seq 只在同一 lane 内唯一。
type streamFrameKey struct {
	lane uint8
	seq  uint32
}

// laneRecv 一条通道分支的收帧进度。
//
// 已知限制：next 是 uint32 的「最大 Seq + 1」，越过 MaxUint32 后回绕到 0，此后同 lane
// 的每一帧都会被当成已交付，且会把整段区间记成缺失，一次完整调用被判
// stream_incomplete。按 30fps 连续推流算，单次调用要 4.5 年才会回绕，实际不可能达到；
// 多 lane 之后这条限制从「单序列一次」扩散到「每条 lane 各一次」。此处不做回绕处理，
// 改为在设计文档的「已知取舍」里写明，避免后续维护者误以为已处理。
type laneRecv struct {
	next    uint32              // 已见过的最大 Seq + 1
	missing map[uint32]struct{} // 小于 next 但还没到过的 Seq
}

func (s *streamRecv) lane(l uint8) *laneRecv {
	if s.lanes == nil {
		s.lanes = make(map[uint8]*laneRecv)
	}
	lr := s.lanes[l]
	if lr == nil {
		lr = &laneRecv{}
		s.lanes[l] = lr
	}
	return lr
}

// maxTrackedDamaged 限制 damaged 表的规模（与 maxTrackedGaps 同量级）。损坏帧的 Seq
// 是外层明文，持续损坏的长会话或伪造帧能把它撑大；超出之后退化成只增计数。
const maxTrackedDamaged = 4096

// account 记下某一 lane 上的一帧，并报告调用方是否应当交付它的内容。ok 表示这一帧
// 通过了验真（AEAD 解密成功）。
//
// 「到达记账」与「损坏账」必须在一把锁里完成：relay 与 P2P 两个读循环会并发投递同一
// 帧的两份（换路重发 + 原连接其实已送达），分两次加锁会让坏的先到、好的后到时对不上账
// ——好副本被当重复丢掉，坏账却留下了，一次完整调用被误判失败。
//
// 重复帧确实会出现（agent.Daemon.sendLane 的换路重发、UDP 隧道重传）。调用方据此跳过
// 重复交付：exec/pty 这类流没有别的去重层，重复输出就是用户看得见的多余内容。
//
// 一个边界：空洞记账溢出 maxTrackedGaps 后不再逐个登记，落在溢出区间的迟到帧无法与
// 重复帧区分，会被当成重复丢弃。此时本次调用本就已判定不完整（见 overflow），
// 少交几帧不影响这个结论。
func (s *streamRecv) account(lane uint8, seq uint32, ok bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	first := s.observeLocked(lane, seq)
	k := streamFrameKey{lane: lane, seq: seq}
	if ok {
		// 这一帧先前以损坏姿态到过、这份是完好的：内容是新补上的，必须交付。
		// 反过来（好副本先到、坏副本后到）不能把它重新标成损坏——那份内容早已交付，
		// 再记一笔损坏只会把一次完整的调用误判失败。
		if _, wasDamaged := s.damaged[k]; wasDamaged {
			delete(s.damaged, k)
			return true
		}
		return first
	}
	// 只有首次到达的帧才需要记损坏：已交付帧的坏副本、同一坏帧的重复副本都到此为止。
	if first {
		if len(s.damaged) < maxTrackedDamaged {
			if s.damaged == nil {
				s.damaged = make(map[streamFrameKey]struct{})
			}
			s.damaged[k] = struct{}{}
		} else {
			// 表满：记不住具体序号，只记一笔。此后这一帧的好副本到达时对不上账，
			// 会被当作重复丢弃——但 damagedOverflow 已经让整次调用判失败，用户拿到的是
			// 显式错误，不是静默残缺的输出。
			s.damagedOverflow++
		}
	}
	return false
}

// observeLocked 是 account 的记账核心，调用方必须持有 s.mu。
func (s *streamRecv) observeLocked(lane uint8, seq uint32) bool {
	lr := s.lane(lane)
	if seq < lr.next {
		_, gap := lr.missing[seq]
		delete(lr.missing, seq)
		// 落在已登记空洞里的迟到帧是新内容；已经交付过的序号才是重复。
		return gap
	}
	for h := lr.next; h < seq; h++ {
		if s.totalGapsLocked() >= maxTrackedGaps {
			s.overflow += int(seq - h)
			break
		}
		if lr.missing == nil {
			lr.missing = make(map[uint32]struct{})
		}
		lr.missing[h] = struct{}{}
	}
	lr.next = seq + 1
	return true
}

func (s *streamRecv) totalGapsLocked() int {
	n := 0
	for _, lr := range s.lanes {
		n += len(lr.missing)
	}
	return n
}

func (s *streamRecv) damagedCountLocked() int {
	return len(s.damaged) + s.damagedOverflow
}

func (s *streamRecv) markFinished() {
	s.mu.Lock()
	s.finished = true
	s.mu.Unlock()
}

// markLaneEnds 记下 Fin 帧声明的各 lane 终值。只接受格式正确的声明（两条等长、
// lane 合法），其余按「未声明」处理：一条乱格式的声明不能把我们推进「无法比对」的
// 死胡同，而对端与我们同版本时它总是合法的。
func (s *streamRecv) markLaneEnds(lanes []uint8, ends []uint32) {
	if len(lanes) == 0 || len(lanes) != len(ends) {
		return
	}
	m := make(map[uint8]uint32, len(lanes))
	for i, l := range lanes {
		if l > 1 {
			return
		}
		m[l] = ends[i]
	}
	s.mu.Lock()
	s.laneEnds = m
	s.mu.Unlock()
}

// laneTailGapsLocked 数出「声明了终值、但没收到那么多帧」的 lane 还差多少帧。
// 每条 lane 的空洞只能由同 lane 更大的 Seq 反推，后缀缺帧永远形不成空洞；Fin 上
// 的终值声明正是补这个盲区。
//
// 遍历的是「实际收到过帧的 lane」，不是「已声明的 lane」：某条 lane 明明收到过帧、
// 声明里却没有它，说明对端不知道这条 lane 该有多少帧（旧版本漏算、sawLane1 有误），
// 那条 lane 的前缀之外有没有丢就无从判断，必须计一笔缺失。只遍历已声明项的话，
// 这种「用过却不声明」恰好绕过了整个校验，正是本功能要消除的静默丢帧。
//
// 未声明任何终值时（旧版本 Fin）返回 0：老语义保持，此时 lanes 只有 lane0 一项且
// 本来就没有声明可言。
func (s *streamRecv) laneTailGapsLocked() int {
	if len(s.laneEnds) == 0 {
		return 0
	}
	n := 0
	for lane, lr := range s.lanes {
		end, declared := s.laneEnds[lane]
		if !declared {
			// 收到过帧却没声明终值：无法确认完整。计 1 笔即可，够让收尾判不完整。
			if lr.next > 0 {
				n++
			}
			continue
		}
		if uint32(lr.next) < end {
			n += int(end - lr.next)
		}
	}
	// 反过来也要查：声明了某条 lane 却有帧从它那里到达。上面遍历的是实际收到的 lane，
	// 声明里多出来的那项没有 lr，会漏掉——这时「声明应有 N 帧、实际一帧没到」同样
	// 说明不完整。
	for lane, end := range s.laneEnds {
		if _, seen := s.lanes[lane]; !seen && end > 0 {
			n += int(end)
		}
	}
	return n
}

func (s *streamRecv) gapCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.totalGapsLocked() + s.overflow + s.damagedCountLocked() + s.laneTailGapsLocked()
}

func (s *streamRecv) status() (gaps int, finished bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.totalGapsLocked() + s.overflow + s.damagedCountLocked() + s.laneTailGapsLocked(), s.finished
}

// settledStatus 在给迟到帧和终止帧留出 streamGapSettle 的补齐窗口后返回最终状态。
// ToolResp 可能走另一条通道先到，因此不能只看响应到达瞬间是否已收到 Fin。
//
// requireTerminator 为 false 时（v1 对端，它根本不发 Fin）只等缺帧补齐，不等终止帧，
// 否则每次流式调用都要白等满一个补齐窗口才发现「它永远不会来」。
func (s *streamRecv) settledStatus(requireTerminator bool) (gaps int, finished bool) {
	settled := func(g int, f bool) bool { return g == 0 && (f || !requireTerminator) }
	gaps, finished = s.status()
	if settled(gaps, finished) {
		return gaps, finished
	}
	deadline := time.Now().Add(streamGapSettle)
	for time.Now().Before(deadline) {
		time.Sleep(streamGapSettleStep)
		if gaps, finished = s.status(); settled(gaps, finished) {
			return gaps, finished
		}
	}
	return gaps, finished
}

// settledGapCount 保留给只关心缺帧数的调用方；需要确认流完整结束时应使用
// settledStatus，因为没有终止帧也必须判失败。
func (s *streamRecv) settledGapCount() int {
	n, _ := s.settledStatus(true)
	return n
}

func NewBridge(c MsgConn, sess proto.Session) *Bridge {
	return &Bridge{conn: c, sess: sess, nextID: newIDEpoch()}
}

// newIDEpoch 给每个 Bridge 实例的请求 ID 取一个随机高位起点。
//
// 为什么不能从 0 开始数：share 端的 agent.Daemon 由 daemonOnce 保证进程内只建一次，它的
// cancels 表和在途 handleReq 跨会话存活；而 help 端每次 connect 都新建 Bridge。两边从 1
// 开始重新数的话，重连后的第一条调用和上一会话的残留请求撞上同一个 ID：滞后的
// ToolResp 会命中新调用的 pending，滞后的 cancel 清理会抹掉新调用的 cancels 登记。
//
// 随机高 32 位 + 从 0 递增的低 32 位，让两次会话撞号的概率降到可忽略，且不改动线上协议
// （ID 本来就是 uint64，两端都只当作不透明标识）。
// 拿不到随机源时退回 0（等价于旧行为），不因为熵不足就让整个 bridge 起不来。
func newIDEpoch() uint64 {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0
	}
	return uint64(binary.BigEndian.Uint32(b[:])) << 32
}

// SwapConn 原子替换工具消息的出口连接与会话密钥，用于 relay ⇄ P2P 热切换：
// 连接先在 relay 上完成握手并可用，P2P 打洞成功且双向证实后再切到隧道；
// P2P 隧道中途断掉时再切回 relay。对端由 agent.Daemon.SwapConn 做对称切换。
//
// P2P 升级复用 relay 握手协商出的同一个会话（key 由 code+双方 nonce+协商版本派生，与
// 传输通道无关），此时传入原会话即可；只有重新握手（降级回 relay）才会换。
func (b *Bridge) SwapConn(c MsgConn, sess proto.Session) {
	b.connMu.Lock()
	b.conn = c
	b.sess = sess
	b.connMu.Unlock()
	// 连接换代（重连换取新的 QUIC 连接）后重启数据报接收循环：旧循环在旧连接关闭时已退出。
	b.dgramMu.Lock()
	if b.dgramReceiver != nil {
		b.setDatagramLocked(b.dgramReceiver)
	}
	b.dgramMu.Unlock()
}

// snapshot 取当前 conn/会话的一致快照。单次 CallTool 全程用同一份快照，保证请求的
// 加密 key、发送通道、响应解密 key、以及决定 AAD 形态的协议版本四者配对，不会被中途的
// SwapConn 撕裂。
func (b *Bridge) snapshot() (MsgConn, proto.Session) {
	b.connMu.RLock()
	defer b.connMu.RUnlock()
	return b.conn, b.sess
}

// Disconnect 标记隧道已断开，并唤醒所有在途 CallTool 立即返回 err。
//
// 设计意图：读循环 goroutine 检测到 ReadMessage 出错（隧道死）时调用本方法，
// 让已在飞的 CallTool 不必干等兜底 deadline（2~10 分钟），立刻拿到友好错误。
// pending 里每个 channel 是 buffered size 1，投递用非阻塞 select（HandleInbound
// 已占用名额时 default 兜底），避免死锁。
func (b *Bridge) Disconnect(err error) {
	b.closeMu.Lock()
	defer b.closeMu.Unlock()
	if b.closed.Load() {
		return // 已断开，避免重复广播
	}
	if err == nil {
		err = errors.New("tunnel_lost: 隧道已断开，请重新 connect")
	}
	b.closed.Store(true)
	// 遍历所有在途调用，投递失败结果（OK=false）唤醒它们。
	b.pending.Range(func(_, v interface{}) bool {
		ch := v.(chan toolReply)
		select {
		case ch <- toolReply{resp: proto.ToolResp{OK: false, ErrorCode: "tunnel_lost", ErrorMsg: err.Error()}, local: true}:
		default: // channel 已有结果（HandleInbound 抢先投递过），无需再唤醒
		}
		return true
	})
}

// CallTool 发 ToolReq，阻塞等 ToolResp 或 ctx 完成。
// ctx 没设 deadline 时自动加 callToolFallbackTimeout（10 分钟）兜底。
// CallTool 同步调用一个远端工具，返回最终结果（不接收流式块）。
func (b *Bridge) CallTool(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	return b.callToolInner(ctx, name, args, nil)
}

// CallToolStream 调用工具并把中途的流式块通过 onChunk 实时回调（exec stream=true）；
// 最终结果仍由返回值给出。
//
// onChunk 的到达顺序：多 lane 之下**不保证是发送顺序**。两条通道的读循环并发投递，
// streamRecv 只保证「同一 lane 内不重复、不漏帧」，跨 lane 交错以及本 lane 内迟到补洞
// 的帧都可能乱序交给回调（实测 lane0 的 seq1 先到、seq0 后到，回调顺序为 ["b","a"]）。
// 需要顺序的消费方必须自行按 Seq 重排——gui 的桌面流就是这么做的。不依赖顺序的
// 消费方（例如按块追加的终端输出）可以照旧直接使用。
//
// onChunk 契约：**不可长时间阻塞**。它在 help 端的隧道读循环上被同步调用，堵住它就等于
// 堵住整条隧道（心跳也读不到，最终被判 tunnel_lost）。需要慢速消费的调用方自己排队——
// gui.MCPClient 就为此配了每条流一个 pump goroutine。
func (b *Bridge) CallToolStream(ctx context.Context, name string, args json.RawMessage, onChunk func(stream string, data []byte)) (json.RawMessage, error) {
	return b.callToolInner(ctx, name, args, onChunk)
}

func (b *Bridge) callToolInner(ctx context.Context, name string, args json.RawMessage, onChunk func(string, []byte)) (json.RawMessage, error) {
	// 隧道已断开：立即快速失败，不再发消息、不再干等兜底 deadline。
	if b.closed.Load() {
		return nil, fmt.Errorf("not_connected: 隧道已断开，请让远端重跑 share 后重新 connect")
	}

	id := atomic.AddUint64(&b.nextID, 1)
	ch := make(chan toolReply, 1)
	b.pending.Store(id, ch)
	defer b.pending.Delete(id)
	var recv *streamRecv
	if onChunk != nil {
		recv = &streamRecv{cb: onChunk}
		b.streamCbs.Store(id, recv)
		defer b.streamCbs.Delete(id)
		if name == "desktop_stream" {
			_, sess0 := b.snapshot()
			dgramOn := sess0.DeskDatagram && !desktopStreamDatagramDisabled(args)
			if dgramOn {
				// 数据报路径的帧不进可靠流账本，独立重组器按调用 ID 登记。
				dc := &dgramCall{
					dec:     deskfec.NewDecoder(),
					started: time.Now(),
					pliCh:   make(chan struct{}, 1),
				}
				b.dgramCalls.Store(id, dc)
				b.dgramActive.Add(1)
				defer func() {
					b.dgramCalls.Delete(id)
					b.dgramActive.Add(-1)
				}()
				rctx, rcancel := context.WithCancel(ctx)
				go b.dgramReportLoop(rctx, id, dc)
				defer rcancel()
			}
			log.Printf("mcp: desktop_stream start id=%d proto=v%s datagram=%v", id, sess0.Version, dgramOn)
		}
	}

	// 再查一次 closed：堵住 Store 与 Disconnect.Range 之间的竞态窗口——若 Disconnect
	// 在我们 Store 之前已遍历完 pending，本次调用不会被它唤醒，这里兜底快速失败。
	if b.closed.Load() {
		return nil, fmt.Errorf("not_connected: 隧道已断开，请让远端重跑 share 后重新 connect")
	}

	// 调用方没设 deadline 才加兜底；尊重调用方显式 deadline。
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, fallbackTimeoutFor(name))
		defer cancel()
	}

	// 全程用同一份 conn/会话快照，避免中途 SwapConn 导致「用旧 key 加密、却按新 key 解密」。
	conn, sess := b.snapshot()

	// 先把请求整体建好，AAD 直接取自它的字段——这样以后给 ToolReq 添了新的明文字段
	// （比如真的开始下发 DeadlineMs），漏进 AAD 的话是编译期看得见的改动，而不是
	// 上线后远端每条请求都 decrypt_failed。
	req := proto.ToolReq{ID: id, Tool: name, ArgsJSON: args}
	if sess.Active() {
		// 空参数也要封，**两个版本都封**。v2 把「args 是合法密文」当作硬前置条件，否则
		// 一条不带 args 的伪造请求就能绕过认证触发工具执行；封 "{}" 而不是空串，远端
		// 解出来能直接 json.Unmarshal 成零值参数。
		//
		// v1 这边刻意不去复刻 0.0.x 的原样行为——那个行为本身是坏的：它的发送侧对空
		// 参数发 args:null 不加封（`len(args) > 0` 才封），而它的接收侧判据同样是
		// len > 0，于是收到 4 字节的 "null" 会去解密并回 decrypt_failed。也就是说
		// v1↔v1 之间的无参调用本来就失败。真实 0.0.x 的接收侧完全能解开我们封的
		// "{}"（len > 0 → 用 nil AAD 解密），所以照常封是严格更好且完全兼容的。
		// 发送从严、接收严格对齐旧行为，两边各自取更稳的一侧。
		plain := args
		if len(plain) == 0 {
			plain = json.RawMessage("{}")
		}
		wrapped, err := proto.AEADSealJSON(&sess.Key, plain, sess.ReqAAD(req.ID, req.Tool, req.DeadlineMs))
		if err != nil {
			return nil, err
		}
		req.ArgsJSON = wrapped
	}
	if err := conn.SendMessage(proto.MsgToolReq, &req); err != nil {
		return nil, err
	}
	select {
	case <-ctx.Done():
		// 区分 deadline 到期（疑似 tunnel 死）与上层主动取消（用户中断）。
		reason := "ctx_cancelled"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			reason = "deadline_exceeded"
		}
		// cancel 是后发的，要走**当前**活跃通道：请求发出后若已切到 P2P，
		// 往旧 relay conn 发 cancel share 端收不到。
		curConn, _ := b.snapshot()
		curConn.SendMessage(proto.MsgToolCancel, &proto.Cancel{ID: id, Reason: reason})
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("tunnel_lost: no response within deadline")
		}
		return nil, ctx.Err()
	case reply := <-ch:
		// 本地合成的结局（Disconnect 唤醒）没有也不需要密文，直接原样透出。
		if reply.local {
			return nil, fmt.Errorf("%s: %s", reply.resp.ErrorCode, reply.resp.ErrorMsg)
		}
		resp := reply.resp
		// 先验真、再看 ok。ok / error_code / error_msg 都是外层明文，唯一的认证依据
		// 是它们进了 result 密文的 AAD。先按 ok 分支就等于信了未经认证的字段：中间人
		// 把一次成功的 read_file 改成 ok:true + result 清空，调用方拿到的是"空结果 +
		// 成功"，而它没有任何别的办法察觉。
		result := resp.ResultJSON
		if sess.Active() && len(result) == 0 && sess.RequireSealedResp() {
			return nil, fmt.Errorf("unauthenticated: 响应未加封（对端过旧，或响应被篡改）")
		}
		if sess.Active() && len(result) > 0 {
			plain, err := proto.AEADOpenJSON(&sess.Key, result, sess.RespAAD(resp.ID, resp.OK, resp.ErrorCode, resp.ErrorMsg))
			if err != nil {
				return nil, fmt.Errorf("unauthenticated: 响应校验失败: %w", err)
			}
			result = plain
		}
		if !resp.OK {
			return nil, fmt.Errorf("%s: %s", resp.ErrorCode, resp.ErrorMsg)
		}
		// 流式输出缺了帧就不能当成功返回：调用方（GUI 终端 / AI）没有别的办法察觉，
		// 一份被挖空却标着 OK 的输出比一次明确的失败危险得多。
		if recv != nil {
			// v1 对端不发终止帧，只能按「缺帧数」判完整性；缺帧检测本身两个版本都有效。
			needFin := sess.RequireStreamTerminator()
			n, finished := recv.settledStatus(needFin)
			if !finished && needFin {
				if n > 0 {
					return nil, fmt.Errorf("stream_incomplete: 流式输出缺少结束帧，且缺失 %d 帧", n)
				}
				return nil, fmt.Errorf("stream_incomplete: 流式输出缺少结束帧，结果完整性无法确认")
			}
			if n > 0 {
				return nil, fmt.Errorf("stream_incomplete: 流式输出缺失 %d 帧（relay 限流或隧道异常），结果不完整", n)
			}
		}
		return result, nil
	}
}

// HandleInbound help 端 dispatch 收到 ToolResp / ToolStream 时调用
func (b *Bridge) HandleInbound(msg *proto.Message) {
	switch msg.Type {
	case proto.MsgToolResp:
		var r proto.ToolResp
		if err := proto.DecodePayload(msg, &r); err != nil {
			return
		}
		if v, ok := b.pending.Load(r.ID); ok {
			ch := v.(chan toolReply)
			select {
			case ch <- toolReply{resp: r}:
			default:
			}
		}
	case proto.MsgToolStream:
		var c proto.StreamChunk
		if err := proto.DecodePayload(msg, &c); err != nil {
			return
		}
		v, ok := b.streamCbs.Load(c.ID)
		if !ok {
			// 非流式调用、或调用已结束（ToolResp 先到 / 超时后 share 端仍在吐）：丢弃。
			return
		}
		recv := v.(*streamRecv)
		data := c.Data
		_, sess := b.snapshot()
		// 会话没协商多 lane 时 Lane 必须为 0：否则一个能改外层明文的老对端畸变帧会让
		// 接收侧把它记到另一条 lane 上，从而绕开既有空洞检测（那条 lane 的 Seq 从 0
		// 重新计数）。协商过的会话也要限个上界，Lane 是 uint8，合法值只有 0/1。
		if c.Lane > 0 && (!sess.StreamLanes || c.Lane > 1) {
			return
		}
		// 空 Data 两个版本都按损坏处理，没有 v1 豁免：0.0.x 的 chunkSink.Send 在 key
		// 非零时是**无条件**加封的（`AEADSeal(&key, data)`，空 data 也产出至少带
		// nonce+tag 的非空密文），而且它从不发 Fin 帧，所以 v1 线上同样不存在合法的空
		// Data 帧。放行它等于把丢帧检测交给攻击者：丢掉真帧 N、补一条 {seq:N, data:""}，
		// observe 就会把登记好的空洞抹平，一份被挖空的输出以 OK 返回。
		if sess.Active() {
			// 必须先验真再 observe。observe 会把 Seq 记成"这一帧到了"，还会把先前
			// 登记的空洞删掉——放一条未经认证的帧进去，等于把丢帧检测交给攻击者：
			// 丢掉真帧 N、补一条 {seq:N, data:空} 的伪造帧，空洞就被抹平，一份被挖空
			// 的输出会以 OK 返回，而这正是 streamRecv 存在的理由。
			//
			// 空 Data 同样按损坏处理，不能像以前那样"len>0 才解密"直接放行：
			// 加封侧对空 data 也会产出非空密文（AEADSeal 至少带 nonce+tag），
			// 所以握手后线上不存在合法的空帧。
			plain, err := proto.AEADOpen(&sess.Key, data, sess.StreamAAD(c.ID, c.Seq, c.Stream, c.Fin, c.Lane, c.Lanes, c.LaneEnds))
			if err != nil {
				// 帧损坏/换了 key/伪造：这一帧的内容没了，但后续帧与最终 ToolResp 不受
				// 影响。仍然记账（否则同一个 Seq 之后会被再算成一个空洞，重复计数），
				// 另记一笔 damaged，由 callToolInner 在收尾时把整次调用判为不完整。
				// 已交付帧的坏副本不会把它重新标成损坏——见 account 的说明。
				recv.account(c.Lane, c.Seq, false)
				return
			}
			data = plain
		}
		// 一次加锁完成「到达 + 损坏账」：好副本到达时撤掉先前的损坏记录并照常交付，
		// 换路重发正是为了这种「第一份坏了、第二份是好的」情形。
		fresh := recv.account(c.Lane, c.Seq, true)
		if c.Fin {
			// 终值声明必须在 markFinished 之前落到 recv 上：settledStatus 一看到
			// finished 且缺口为 0 就立即返回，晚一步写就来不及参与这次判定。
			//
			// 只在协商过多 lane 时采信：未协商会话的 AAD 是旧格式，不含 Lanes/LaneEnds，
			// 它们是完全未认证的外层明文。无条件采信等于把「整次调用是否成功」交给任何
			// 能改外层字段的一方——畸形对端或中间人无需密钥即可把一次完整的调用判成失败。
			if sess.StreamLanes {
				recv.markLaneEnds(c.Lanes, c.LaneEnds)
			}
			recv.markFinished()
		}
		// 重复帧跳过交付：share 端出口写失败会改走另一条连接重发同一帧，UDP 重传也能
		// 让「Write 报错但消息最终送达」发生。桌面流另有 GUI 层按帧头 Seq 去重，exec/pty
		// 没有——直接再交付一次就是用户看得见的多余输出。
		if len(data) > 0 && fresh {
			// 静止画面没有数据报视频帧，share 会周期性经可靠流发 36B 保活心跳：至少让
			// 数据报反馈把该调用视为活着，别把「画面没变」误判成 UDP 断流而回退可靠流。
			if c.Stream == "desktop" && isDesktopHeartbeatData(data) {
				if v, ok := b.dgramCalls.Load(c.ID); ok {
					dc := v.(*dgramCall)
					dc.mu.Lock()
					dc.lastAlive = time.Now()
					dc.mu.Unlock()
				}
			}
			recv.cb(c.Stream, data)
		}
	}
}
