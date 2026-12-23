package tools

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/remote-assist/tool/internal/agent"
	"github.com/remote-assist/tool/internal/proto"
)

// 远程桌面二进制推流协议（36 字节固定大端帧头 + 裸编码 payload）。
// 复用于 JPEG/Delta（M3）、H.264 Annex-B（M7）与 H.265/HEVC Annex-B（M8）。
const (
	desktopFrameHeaderSize = 36
	desktopFrameVersion    = 1

	DesktopCodecJPEG uint8 = 1
	DesktopCodecH264 uint8 = 2
	DesktopCodecH265 uint8 = 3

	DesktopFlagDelta     uint8 = 1 << 0
	DesktopFlagKeyframe  uint8 = 1 << 1
	DesktopFlagUnchanged uint8 = 1 << 2

	desktopStreamDefaultFPS    = 30
	desktopStreamMaxFPS        = 60
	desktopStreamHeartbeatWait = 1500 * time.Millisecond
	desktopStreamMaxJPEGBytes  = 2 << 20 // 二进制推流无 base64 膨胀，放宽至 2 MiB 保证 4K 画面锐度
)

var desktopFrameMagic = [4]byte{'R', 'A', 'T', 'F'}

// desktopStreamCaptureRetryWait / desktopStreamCaptureMaxRetries 控制推流中途偶发抓屏失败
// （如 Windows 锁屏/解锁/UAC 切换 Default<->Winlogon 瞬间的 BitBlt/DXGI 报错）时的容忍窗口。
// 仅在已发出首帧之后生效；持续失败超过上限仍返回原错误，避免隐藏真正的权限/会话故障。
var (
	desktopStreamCaptureRetryWait  = 100 * time.Millisecond
	desktopStreamCaptureMaxRetries = 20 // 约 2s
)

// DesktopFrameHeader 36 字节大端二进制帧头。
type DesktopFrameHeader struct {
	Version  uint8
	Codec    uint8
	Flags    uint8
	Displays uint8
	Seq      uint64
	CanvasW  uint16
	CanvasH  uint16
	X        uint16
	Y        uint16
	W        uint16
	H        uint16
	ScreenW  uint16
	ScreenH  uint16
	ProcMS   uint16
	Reserved uint16
}

// 帧头 Reserved 字段：低 4 位为服务端编码器类别，高 4 位为采集后端类别。
// 仅用于 Web GUI 展示「硬编/软编 + 采集方式」，旧客户端忽略；0 表示未知。
const (
	encClassUnknown uint8 = iota
	encClassSoftware
	encClassNVENC
	encClassQSV
	encClassAMF
	encClassMediaFoundation
	encClassVideoToolbox
	encClassVAAPI
	encClassV4L2
)

func encoderClassID(name string) uint8 {
	switch {
	case strings.Contains(name, "nvenc"):
		return encClassNVENC
	case strings.Contains(name, "qsv"):
		return encClassQSV
	case strings.Contains(name, "amf"):
		return encClassAMF
	case strings.Contains(name, "_mf"):
		return encClassMediaFoundation
	case strings.Contains(name, "videotoolbox"):
		return encClassVideoToolbox
	case strings.Contains(name, "vaapi"):
		return encClassVAAPI
	case strings.Contains(name, "v4l2m2m"):
		return encClassV4L2
	case name == "libx264" || name == "libx265":
		return encClassSoftware
	}
	return encClassUnknown
}

// desktopReserved 把编码器与采集方式压进帧头保留位，不增加帧头长度。
func desktopReserved(venc VideoEncoder) uint16 {
	var enc uint8
	if venc != nil {
		enc = encoderClassID(venc.Name())
	}
	return uint16(enc&0x0f) | uint16(desktopCaptureClass()&0x0f)<<4
}

// EncodeDesktopFrame 将帧头与裸 payload 打包为单条二进制消息。
func EncodeDesktopFrame(h DesktopFrameHeader, payload []byte) []byte {
	out := make([]byte, desktopFrameHeaderSize+len(payload))
	copy(out[0:4], desktopFrameMagic[:])
	out[4] = h.Version
	out[5] = h.Codec
	out[6] = h.Flags
	out[7] = h.Displays
	binary.BigEndian.PutUint64(out[8:16], h.Seq)
	binary.BigEndian.PutUint16(out[16:18], h.CanvasW)
	binary.BigEndian.PutUint16(out[18:20], h.CanvasH)
	binary.BigEndian.PutUint16(out[20:22], h.X)
	binary.BigEndian.PutUint16(out[22:24], h.Y)
	binary.BigEndian.PutUint16(out[24:26], h.W)
	binary.BigEndian.PutUint16(out[26:28], h.H)
	binary.BigEndian.PutUint16(out[28:30], h.ScreenW)
	binary.BigEndian.PutUint16(out[30:32], h.ScreenH)
	binary.BigEndian.PutUint16(out[32:34], h.ProcMS)
	binary.BigEndian.PutUint16(out[34:36], h.Reserved)
	copy(out[desktopFrameHeaderSize:], payload)
	return out
}

// DecodeDesktopFrame 解析二进制桌面帧，校验魔数与版本。
func DecodeDesktopFrame(pkt []byte) (DesktopFrameHeader, []byte, error) {
	if len(pkt) < desktopFrameHeaderSize {
		return DesktopFrameHeader{}, nil, fmt.Errorf("frame too short: %d", len(pkt))
	}
	if pkt[0] != desktopFrameMagic[0] || pkt[1] != desktopFrameMagic[1] ||
		pkt[2] != desktopFrameMagic[2] || pkt[3] != desktopFrameMagic[3] {
		return DesktopFrameHeader{}, nil, errors.New("invalid desktop frame magic")
	}
	if pkt[4] != desktopFrameVersion {
		return DesktopFrameHeader{}, nil, fmt.Errorf("unsupported desktop frame version: %d", pkt[4])
	}
	h := DesktopFrameHeader{
		Version:  pkt[4],
		Codec:    pkt[5],
		Flags:    pkt[6],
		Displays: pkt[7],
		Seq:      binary.BigEndian.Uint64(pkt[8:16]),
		CanvasW:  binary.BigEndian.Uint16(pkt[16:18]),
		CanvasH:  binary.BigEndian.Uint16(pkt[18:20]),
		X:        binary.BigEndian.Uint16(pkt[20:22]),
		Y:        binary.BigEndian.Uint16(pkt[22:24]),
		W:        binary.BigEndian.Uint16(pkt[24:26]),
		H:        binary.BigEndian.Uint16(pkt[26:28]),
		ScreenW:  binary.BigEndian.Uint16(pkt[28:30]),
		ScreenH:  binary.BigEndian.Uint16(pkt[30:32]),
		ProcMS:   binary.BigEndian.Uint16(pkt[32:34]),
		Reserved: binary.BigEndian.Uint16(pkt[34:36]),
	}
	return h, pkt[desktopFrameHeaderSize:], nil
}

func clampU16(v int) uint16 {
	if v <= 0 {
		return 0
	}
	if v > 0xFFFF {
		return 0xFFFF
	}
	return uint16(v)
}

func clampU8(v int) uint8 {
	if v <= 0 {
		return 0
	}
	if v > 0xFF {
		return 0xFF
	}
	return uint8(v)
}

// DesktopStreamArgs desktop_stream 流式推帧参数。
type DesktopStreamArgs struct {
	Display  int      `json:"display,omitempty"`
	MaxWidth int      `json:"max_width,omitempty"`
	Quality  int      `json:"quality,omitempty"`
	MaxFPS   int      `json:"max_fps,omitempty"`
	Delta    *bool    `json:"delta,omitempty"`
	Codecs   []string `json:"codecs,omitempty"` // 协商顺序，如 ["h264", "jpeg"]
	// Datagram 是否允许桌面视频帧走 QUIC 数据报（工具协议 v3，需两端协商 DeskDatagram）。
	// nil/true = 允许（默认；条件不满足时自动走可靠流），false = 强制可靠流（前端回退用）。
	// share 端 daemon 的 chunkSink 据此决定是否走数据报；本工具在 datagram:false 时
	// 直接按可靠流保守上限（30fps）启动。
	Datagram *bool `json:"datagram,omitempty"`
}

// DesktopStreamTool 被控端主动二进制推流工具（消除请求-应答 RTT 天花板）。
type DesktopStreamTool struct {
	enabled             bool
	ops                 *DesktopOps
	encoderFactory      func(w, h, bitrateBps, fps int) (VideoEncoder, error)
	videoEncoderFactory func(codec string, w, h, bitrateBps, fps int) (VideoEncoder, error)
}

func NewDesktopStream(enabled bool) *DesktopStreamTool {
	return &DesktopStreamTool{enabled: enabled}
}

// PrewarmVideoEncoders 后台预热编码器探测：share 会话建立后调用，先把 ffmpeg 编码器列表与
// 硬件编码器试编缓存起来，避免首次 desktop_stream 冷启动把 QSV HEVC 试编（1~3s）叠加到
// 首帧上，超过 help 的数据报启动宽限而误回退可靠流。
func PrewarmVideoEncoders() {
	go prewarmVideoEncoders()
}

// prewarmVideoEncoders 预热 H.264/H.265 自动选型会用到的编码器试编缓存。
func prewarmVideoEncoders() {
	bin, avail := probeFFmpegEncoders()
	if bin == "" || len(avail) == 0 {
		return
	}
	usable := func(c string) bool { return encoderUsable(bin, c) }
	for _, family := range []string{"h264", "h265"} {
		selectVideoCodecName(family, "", avail, usable)
	}
}

func (t *DesktopStreamTool) Name() string { return "desktop_stream" }

// desktopLatestMailbox 1 槽最新帧邮箱：网络写慢时丢弃未发出的旧帧，防止延迟雪崩。
// 若发生丢帧（dropped=true），调用方须重置参考帧状态以便下一帧发全帧。
//
// 槽位分两类：画面帧（put/putBlocking）走 pending，光标帧走 cursor。
//
// 为什么光标帧要单独占一个槽：光标帧和画面帧共用一条发送队列，但它既不该被画面帧
// put() 覆盖顶掉（否则指针僵在旧位置，直到下次移动），也不该反过来顶掉画面帧（P 帧被
// 顶掉会破坏参考链）。光标帧本身只表达"当前指针在哪"，旧位置被新位置覆盖是无害的，
// 所以它用**最新覆盖、无需背压**的游标槽，与画面帧的"最新覆盖 + 丢帧置全帧"语义彻底分开。
type desktopLatestMailbox struct {
	mu             sync.Mutex
	pending        []byte // 画面帧 / 心跳
	cursor         []byte // 至多一帧待发光标（RATC），新覆盖旧
	cursorHasShape bool   // 当前滞留在 cursor 槽的包是否携带新形状（未被 take 前不得被 KeepShape 覆盖）
	lastWasCursor  bool   // 两槽均有数据时与画面帧 1:1 交替发送，防止弱网晃鼠标饿死画面
	notify         chan struct{}
	space          chan struct{} // 画面槽腾空
	closed         bool
}

func newDesktopLatestMailbox() *desktopLatestMailbox {
	return &desktopLatestMailbox{
		notify: make(chan struct{}, 1),
		space:  make(chan struct{}, 1),
	}
}

func isDesktopFrameMagic(pkt []byte) bool {
	return len(pkt) >= desktopFrameHeaderSize &&
		pkt[0] == desktopFrameMagic[0] && pkt[1] == desktopFrameMagic[1] &&
		pkt[2] == desktopFrameMagic[2] && pkt[3] == desktopFrameMagic[3]
}

func isHeartbeatDesktopFrame(pkt []byte) bool {
	return len(pkt) == desktopFrameHeaderSize && isDesktopFrameMagic(pkt)
}

func isDataDesktopFrame(pkt []byte) bool {
	return len(pkt) > desktopFrameHeaderSize && isDesktopFrameMagic(pkt)
}

func (m *desktopLatestMailbox) put(pkt []byte) (dropped bool) {
	dropped, _ = m.putFrame(pkt)
	return dropped
}

// putFrame 把一帧放入画面槽（最新覆盖）。
//   - 若槽里压的是 36 字节保活心跳帧，覆盖不算丢数据帧（dropped=false），不触发全帧重编；
//   - 若槽里压的是尚未发出的 RATF 数据帧，新数据帧复用旧帧的帧头 Seq（reusedSeq=true），
//     使真正上链路的每一帧序号连续无空洞，避免接收端重排层因邮箱覆盖白等 150ms 并误降级。
func (m *desktopLatestMailbox) putFrame(pkt []byte) (dropped, reusedSeq bool) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return false, false
	}
	if m.pending != nil && !isHeartbeatDesktopFrame(m.pending) {
		dropped = true
		if isDataDesktopFrame(m.pending) && isDataDesktopFrame(pkt) {
			copy(pkt[8:16], m.pending[8:16])
			reusedSeq = true
		}
	}
	m.pending = pkt
	m.mu.Unlock()
	select {
	case m.notify <- struct{}{}:
	default:
	}
	return dropped, reusedSeq
}

// putIfEmpty 仅在画面槽为空且邮箱未关闭时写入（用于静止保活心跳）。
// 若画面槽仍压着尚未发出的实体画面帧（H.264/H.265 或 JPEG），绝不能被心跳覆盖，
// 否则会破坏视频参考链或丢失未标记 needFullFrame 的 JPEG 帧；此时发送协程正忙着发实帧，本就起保活作用。
func (m *desktopLatestMailbox) putIfEmpty(pkt []byte) bool {
	m.mu.Lock()
	if m.closed || m.pending != nil {
		m.mu.Unlock()
		return false
	}
	m.pending = pkt
	m.mu.Unlock()
	select {
	case m.notify <- struct{}{}:
	default:
	}
	return true
}

// putCursor 把一帧光标（RATC）放进光标槽，新覆盖旧。光标帧不参与画面槽的丢帧语义：
// 它只是"指针现在在哪"，被更新的采样覆盖无害；也不占画面槽，因此绝不会顶掉待发的画面帧。
// 返回 false 表示邮箱已关闭（流已结束），调用方不必更新"上次已发"记录。
func (m *desktopLatestMailbox) putCursor(pkt []byte) bool {
	return m.putCursorShape(pkt, false)
}

// putCursorShape 与 putCursor 相同，额外标记本包是否携带了新形状位图。
func (m *desktopLatestMailbox) putCursorShape(pkt []byte, hasShape bool) bool {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return false
	}
	m.cursor = pkt
	m.cursorHasShape = hasShape
	m.mu.Unlock()
	select {
	case m.notify <- struct{}{}:
	default:
	}
	return true
}

// hasPendingCursorShape 报告光标槽里是否仍压着一帧尚未发出的新形状位图。
// 为真时调用方不能用 KeepShape 覆盖它，否则前端还没收到新形状就被覆盖成复用帧。
func (m *desktopLatestMailbox) hasPendingCursorShape() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cursor != nil && m.cursorHasShape
}

// putBlocking 用于 H.264/H.265 视频帧：绝不覆盖丢弃未发出的 P 帧（否则会破坏参考链导致
// 浏览器 VideoDecoder 报错重连），而是在槽位被占时等待发送协程取走，将背压传导到编码前。
func (m *desktopLatestMailbox) putBlocking(ctx context.Context, pkt []byte) bool {
	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return false
		}
		if m.pending == nil {
			m.pending = pkt
			m.mu.Unlock()
			select {
			case m.notify <- struct{}{}:
			default:
			}
			return true
		}
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return false
		case <-m.space:
		}
	}
}

func (m *desktopLatestMailbox) close() {
	m.mu.Lock()
	m.closed = true
	m.pending = nil
	m.cursor = nil
	m.mu.Unlock()
	select {
	case m.notify <- struct{}{}:
	default:
	}
	select {
	case m.space <- struct{}{}:
	default:
	}
}

func (m *desktopLatestMailbox) take(ctx context.Context) ([]byte, bool) {
	for {
		m.mu.Lock()
		// 光标帧优先于画面帧，但两槽均有数据时与画面帧 1:1 交替发送：
		// 若无条件优先光标，弱网下持续移动鼠标会不断重填 m.cursor，导致 m.pending 永久饥饿（0 fps）。
		if m.cursor != nil && (m.pending == nil || !m.lastWasCursor) {
			pkt := m.cursor
			m.cursor = nil
			m.cursorHasShape = false
			m.lastWasCursor = true
			m.mu.Unlock()
			return pkt, true
		}
		if m.pending != nil {
			pkt := m.pending
			m.pending = nil
			m.lastWasCursor = false
			m.mu.Unlock()
			select {
			case m.space <- struct{}{}:
			default:
			}
			return pkt, true
		}
		if m.closed {
			m.mu.Unlock()
			return nil, false
		}
		m.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, false
		case <-m.notify:
		}
	}
}

func (t *DesktopStreamTool) Run(ctx context.Context, raw json.RawMessage, sink agent.StreamSink) (json.RawMessage, error) {
	if !t.enabled {
		return nil, ErrDesktopDisabled
	}
	if sink == nil {
		return nil, errors.New("desktop_stream requires stream sink")
	}
	ops := t.ops
	if ops == nil {
		ops = lazyDesktopOps()
	}
	if ops == nil {
		return nil, ErrDesktopUnsupported
	}
	defer touchDesktopIdle()

	var a DesktopStreamArgs
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, fmt.Errorf("invalid args: %w", err)
		}
	}
	if a.Display < 0 {
		return nil, errors.New("invalid args: display must be >= 0")
	}
	if a.MaxWidth == 0 {
		a.MaxWidth = desktopDefaultMaxWidth
	}
	if a.MaxWidth < desktopMinMaxWidth {
		a.MaxWidth = desktopMinMaxWidth
	}
	if a.Quality == 0 {
		a.Quality = desktopDefaultQuality
	}
	if a.Quality < 1 || a.Quality > 100 {
		return nil, errors.New("invalid args: quality must be 1..100")
	}
	if a.MaxFPS <= 0 {
		a.MaxFPS = desktopStreamDefaultFPS
	}
	if a.MaxFPS > desktopStreamMaxFPS {
		a.MaxFPS = desktopStreamMaxFPS
	}
	allowDelta := true
	if a.Delta != nil {
		allowDelta = *a.Delta
	}
	// 会话是否协商了桌面流数据报（v3 + 双方能力位 + relay 数据报可用），以及本次请求
	// 是否显式关闭数据报（datagram:false）。没有数据报时前端「自动帧率」按 30fps 保守
	// 上限；用户显式选 60 仍照 60 推（按源分辨率压码率 + ABR 控带宽，不静默改成 30）。
	sessionDatagram := false
	if sess, ok := proto.SessionContext(ctx); ok {
		sessionDatagram = sess.DeskDatagram
	}
	effectiveDatagram := sessionDatagram
	if a.Datagram != nil && !*a.Datagram {
		effectiveDatagram = false
	}

	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()

	mb := newDesktopLatestMailbox()
	sendErrCh := make(chan error, 1)
	go func() {
		for {
			pkt, ok := mb.take(streamCtx)
			if !ok {
				sendErrCh <- nil
				return
			}
			if err := sink.Send("desktop", pkt); err != nil {
				cancelStream()
				sendErrCh <- err
				return
			}
		}
	}()

	fc := newFrameCache()
	defer fc.close()
	fk := frameKey{a.Display, a.MaxWidth, a.Quality, ""}
	// maxFPS 是当前允许的动态帧率上限（初始为 a.MaxFPS；数据报回退可靠流时压至 30，避免 12s 后 ABR 再次拉回 60fps 震荡）。
	maxFPS := a.MaxFPS
	curFPS := maxFPS
	frameInterval := time.Second / time.Duration(curFPS)

	// 按客户端声明顺序筛选视频编码候选（例如 ["h265", "h264", "jpeg"]）
	var videoPrefs []string
	for _, c := range a.Codecs {
		lc := strings.ToLower(strings.TrimSpace(c))
		if lc == "hevc" {
			lc = "h265"
		}
		if lc == "h265" || lc == "h264" {
			dup := false
			for _, ex := range videoPrefs {
				if ex == lc {
					dup = true
					break
				}
			}
			if !dup {
				videoPrefs = append(videoPrefs, lc)
			}
		}
	}
	makeEncoder := func(codec string, w, h, bitrateBps, fps int) (VideoEncoder, error) {
		if t.videoEncoderFactory != nil {
			return t.videoEncoderFactory(codec, w, h, bitrateBps, fps)
		}
		if t.encoderFactory != nil && codec == "h264" {
			return t.encoderFactory(w, h, bitrateBps, fps)
		}
		return newSystemVideoEncoder(codec, w, h, bitrateBps, fps)
	}
	ladder := newVideoLadder(a.MaxWidth)
	log.Printf("desktop_stream: start display=%d max_width=%d quality=%d max_fps=%d datagram=%v codecs=%v tier=%s@%dkbps",
		a.Display, a.MaxWidth, a.Quality, a.MaxFPS, effectiveDatagram, videoPrefs, ladder.current().Name, ladder.current().BitrateBps/1000)
	abr := newVideoABR(defaultABRConfig())
	cb := newEncoderCircuitBreaker(3, 20, 120*time.Millisecond)
	type videoEncoderInterrupter interface {
		Interrupt()
	}
	var (
		vencMu        sync.Mutex
		venc          VideoEncoder
		streamStopped bool
		vencCodec     uint8
		vencW, vencH  int
		vencBitrate   int
		vencFPS       int
		vencFam       string
		videoDisabled = len(videoPrefs) == 0
	)
	setActiveVenc := func(e VideoEncoder) bool {
		vencMu.Lock()
		if streamStopped {
			vencMu.Unlock()
			if e != nil {
				e.Close()
			}
			return false
		}
		venc = e
		vencMu.Unlock()
		return true
	}
	closeActiveVenc := func() {
		vencMu.Lock()
		e := venc
		venc = nil
		vencMu.Unlock()
		if e != nil {
			e.Close()
		}
	}
	runDone := make(chan struct{})
	defer close(runDone)
	go func() {
		select {
		case <-streamCtx.Done():
			vencMu.Lock()
			streamStopped = true
			e := venc
			vencMu.Unlock()
			if intr, ok := e.(videoEncoderInterrupter); ok {
				intr.Interrupt()
			}
		case <-runDone:
		}
	}()
	defer closeActiveVenc()

	type pipelineDepthReporter interface {
		PipelineDepth() int
	}
	var (
		sentSeq       uint64
		fcSince       uint64 // fc 内与当前已发送画面对应的版本号；走 DXGI 快速路径后清零，避免回退 fc 时误判未变
		sentFrames    uint64
		lastSendAt    time.Time
		lastRect      image.Rectangle
		lastDisplays  = 1
		captureErrs   int
		idleRounds    int
		flushRemain   int // FFmpeg 管线尾帧冲刷计数：画面刚静止时立刻把压在管线里的最新画面顶出来
		needFullFrame = true
		// fallbackHandled 数据报回退为可靠流后只处理一次（把帧率上限收到 30）。
		fallbackHandled bool
		// forceReconfig 数据报发送队列丢过帧：下一帧强制重建编码器立刻出关键帧，
		// 让接收端（缺帧后等待关键帧）尽快恢复干净画面。
		forceReconfig bool
		// ladderFitted 首帧抓到源分辨率后按有效宽度重定码率档位上限（只做一次）。
		ladderFitted bool
		// vencWarmup 新建或重配编码器后的首个冷启动帧不计入 P90 延迟熔断样本（避免 QSV 2.8s 初始化误触发熔断）。
		vencWarmup bool
		// vencStartAt 记录最近一次创建/重配视频编码器的时刻；首帧冷启动完成后计算出
		// vencStartupDur，用于判断该编码器是否适合通过重建进程响应 PLI（慢冷启动硬编如 QSV
		// 重建耗时远超自然 1s GOP，不应因 PLI 杀进程重建）。
		vencStartAt    time.Time
		vencStartupDur time.Duration
		// lastReportSeq 已消费的最近一次数据报反馈序号（防止 300ms 采样窗重复消费同一份 500ms 报告）。
		lastReportSeq uint64
		// lastPLIAt 最近一次响应对端 PLI 重建编码器出 IDR 后的时刻（1.5s 冷却，防重建期间滞后 PLI 引发死循环）。
		lastPLIAt time.Time
	)
	// 独立光标帧：只在对端（help）通告了 CapDeskCursor、且本平台有 Cursor 采样时才发。
	// 旧前端遇到不认识的 RATC 会直接终止整条流，所以"没通告就完全不发"是硬约束。
	// 会话取 ctx 里的快照（agent 派发时放入），不是包级变量——多会话并发时不串。
	cursorOn := false
	cursorCacheOn := false
	if ops.Cursor != nil {
		if sess, ok := proto.SessionContext(ctx); ok {
			cursorOn = sess.DeskCursor
			cursorCacheOn = sess.DeskCursorCache
		}
	}
	var (
		// cursorSeq 在整次 Run 内单调递增（含内部重开流那一轮），不做 uint16 回绕处理：
		// 16 位在 30fps 下约 36 分钟才用尽，回绕时前端按"远小=新纪元"收下，不会僵住。
		// 关键是不能每轮重置为 0——那会让新流的 seq 落回旧游标之下，被前端当旧帧永久丢弃。
		cursorSeq    uint16
		lastCursor   DesktopCursor // 上次发过的采样，只在变化时再发，静止时不刷屏
		lastShape    uint64        // 上次发过的形状哈希（0=nil/无形状），变化才重发形状
		cursorPrimed bool          // 是否已发过至少一帧光标（首帧无条件发，让前端一开始就知道指针在哪）
	)
	// maybeCursor 按需发一帧光标，返回本次是否确实发出了新光标（静止画面下用于清零 idleRounds，
	// 防止持续移动鼠标时 5 帧后跌至 20Hz）。采样与上次完全一致就不发。
	// 当对端支持 CapDeskCursorCache 且形状未变（且邮箱里没有压着未发出的新形状）时，
	// 只发 34 字节 KEEP_SHAPE 紧凑帧，避免 60fps 下重复发送未压缩 RGBA 位图。
	maybeCursor := func() bool {
		if !cursorOn {
			return false
		}
		x, y, visible, cw, ch, ok := ops.Cursor(a.Display)
		if !ok {
			return false
		}
		// 形状可选：有就随帧带上（v2），没有就退回 v1 坐标帧。
		// 若后端提供 CursorShapeHash，先走零拷贝哈希快速路径：光标静止或仅移动且命中
		// KEEP_SHAPE 缓存时完全免去 RGBA 位图深拷贝与逐像素 FNV 哈希。
		var (
			shape       CursorShapeInfo
			hasShape    bool
			shapeLoaded bool
			shapeHash   uint64
			hotX, hotY  int16
		)
		if ops.CursorShapeHash != nil {
			shapeHash, hotX, hotY, hasShape = ops.CursorShapeHash(a.Display)
		} else if ops.CursorShape != nil {
			if s, ok := ops.CursorShape(a.Display); ok && s.W > 0 && s.H > 0 && len(s.Pix) == s.W*s.H*4 {
				shape, hasShape, shapeLoaded = s, true, true
				hotX, hotY = s.HotX, s.HotY
			}
			shapeHash = shapeHashOf(shape, hasShape)
		}

		if cursorPrimed &&
			x == lastCursor.X && y == lastCursor.Y && visible == lastCursor.Visible &&
			clampU16(cw) == lastCursor.ScreenW && clampU16(ch) == lastCursor.ScreenH &&
			shapeHash == lastShape {
			return false
		}
		keepShape := hasShape && cursorCacheOn && cursorPrimed && shapeHash == lastShape && lastShape != 0 && !mb.hasPendingCursorShape()
		if hasShape && !keepShape && !shapeLoaded {
			if ops.CursorShape != nil {
				if s, ok := ops.CursorShape(a.Display); ok && s.W > 0 && s.H > 0 && len(s.Pix) == s.W*s.H*4 {
					shape, hasShape, shapeLoaded = s, true, true
					hotX, hotY = s.HotX, s.HotY
					shapeHash = shapeHashOf(shape, true)
				} else {
					hasShape = false
					hotX, hotY = 0, 0
					shapeHash = 0
				}
			} else {
				hasShape = false
				hotX, hotY = 0, 0
				shapeHash = 0
			}
		}
		cursorSeq++
		c := DesktopCursor{Display: a.Display, Seq: cursorSeq, X: x, Y: y, Visible: visible,
			ScreenW: clampU16(cw), ScreenH: clampU16(ch),
			HotX: hotX, HotY: hotY}
		var pkt []byte
		sentFullShape := false
		if hasShape {
			if keepShape {
				c.KeepShape = true
				pkt = EncodeDesktopCursorFrameV2(c)
			} else {
				c.Shape, c.ShapeW, c.ShapeH, c.ShapeColor = shape.Pix, shape.W, shape.H, shape.Color
				pkt = EncodeDesktopCursorFrameV2(c)
				// 只有真正编码成了带形状的 v2 帧才标 sentFullShape（超限退回 v1 时为 false）。
				sentFullShape = len(pkt) > desktopCursorV2HeaderSize
			}
		} else {
			pkt = EncodeDesktopCursorFrame(c)
		}
		// 光标帧走独立的游标槽：不会被画面帧/心跳覆盖顶掉（否则指针僵在旧位置），也不会
		// 反过去顶掉待发画面帧。只在真正入槽成功后才记"上次已发"，否则下次还会重发。
		if mb.putCursorShape(pkt, sentFullShape) {
			lastCursor = c
			lastShape = shapeHash
			cursorPrimed = true
			return true
		}
		return false
	}

	for {
		if streamCtx.Err() != nil {
			break
		}
		wakeCh := desktopInputSignal()
		began := time.Now()
		touchDesktopIdle()

		// 数据报通道反馈在每帧开头统一消费（视频/JPEG 两条路径都覆盖）：
		//  - 发送队列丢过整帧 → 下一帧重建编码器强制出关键帧；
		//  - 数据报已回退可靠流 → 帧率上限收到 30，且必须重建编码器让可靠流从 IDR
		//    重新起链（发出去的那些帧已切回可靠流，但编码器还没重新出关键帧）。
		if df, ok := sink.(agent.DatagramDropFeedback); ok && df.TakeDatagramDrop() {
			forceReconfig = true
			needFullFrame = true
			log.Printf("desktop_stream: 数据报发送队列丢过帧，下一帧重建编码器强制出关键帧")
		}
		if kf, ok := sink.(agent.DatagramKeyframeFeedback); ok && kf.TakeDatagramKeyframeRequest() {
			// 仅在快启动编码器（冷启动首帧 <300ms，如软编 libx264）上通过重建进程响应 PLI；
			// 慢冷启动硬编（如 QSV 1~2.8s）杀进程重建反而比等待自然 1s GOP 更慢且易触发停摆。
			const pliCooldown = 1500 * time.Millisecond
			const pliFastStartLimit = 300 * time.Millisecond
			fastEncoder := venc == nil || (vencStartupDur > 0 && vencStartupDur < pliFastStartLimit)
			if fastEncoder && (lastPLIAt.IsZero() || time.Since(lastPLIAt) >= pliCooldown) {
				lastPLIAt = time.Now()
				needFullFrame = true
				if venc != nil {
					forceReconfig = true
				}
				log.Printf("desktop_stream: 收到对端 PLI/切路关键帧请求，下一帧立即出 IDR")
			}
		}
		if fb, ok := sink.(agent.DatagramFeedback); ok {
			if st := fb.DatagramStats(); st.Fallback && !fallbackHandled {
				fallbackHandled = true
				if maxFPS > 30 {
					maxFPS = 30
				}
				if curFPS > maxFPS {
					curFPS = maxFPS
					frameInterval = time.Second / time.Duration(curFPS)
				}
				flushRemain = 0
				needFullFrame = true
				// 真实 ffmpeg 编码器的 Encode forceIDR 参数并不生效，只能靠重配重建
				// 进程让首帧成为 IDR；否则可靠流从丢帧后的 P 帧续传会花屏。
				forceReconfig = true
				log.Printf("desktop_stream: 数据报回退可靠流，帧率上限降至 %d 并强制关键帧（stalled=%v loss=%.1f%%）", curFPS, st.Stalled, st.LossPct)
			}
		}

		var (
			img, prevImg *image.RGBA
			rect, dirty  image.Rectangle
			err          error
		)
		if ops.CaptureScaledHint != nil {
			img, rect, prevImg, dirty, err = ops.CaptureScaledHint(a.Display, a.MaxWidth)
		} else if ops.CaptureHint != nil {
			img, rect, prevImg, dirty, err = ops.CaptureHint(a.Display)
		} else {
			img, rect, err = ops.Capture(a.Display)
		}
		if err != nil {
			if sentFrames > 0 && captureErrs < desktopStreamCaptureMaxRetries {
				captureErrs++
				if !lastSendAt.IsZero() && time.Since(lastSendAt) >= desktopStreamHeartbeatWait {
					hb := EncodeDesktopFrame(DesktopFrameHeader{
						Version:  desktopFrameVersion,
						Codec:    DesktopCodecJPEG,
						Flags:    DesktopFlagUnchanged,
						Displays: clampU8(lastDisplays),
						Seq:      sentSeq,
						ScreenW:  clampU16(lastRect.Dx()),
						ScreenH:  clampU16(lastRect.Dy()),
						ProcMS:   clampU16(int(time.Since(began).Milliseconds())),
						Reserved: desktopReserved(venc),
					}, nil)
					if mb.putIfEmpty(hb) {
						lastSendAt = time.Now()
					}
				}
				timer := time.NewTimer(desktopStreamCaptureRetryWait)
				select {
				case <-streamCtx.Done():
					timer.Stop()
				case <-timer.C:
				}
				continue
			}
			mb.close()
			<-sendErrCh
			return nil, fmt.Errorf("capture failed: %w", err)
		}
		if captureErrs > 0 {
			// 从瞬时抓屏失败（如锁屏/解锁切桌面）恢复：清空 fc 快照、强制全帧并重建视频编码器出 IDR。
			captureErrs = 0
			fcSince = 0
			needFullFrame = true
			if venc != nil {
				forceReconfig = true
			}
		}
		n := 1
		if ops.Displays != nil {
			if c, e := ops.Displays(); e == nil && c > 0 {
				n = c
			}
		}
		lastRect = rect
		lastDisplays = n

		var (
			fcSeq    uint64
			usedFC   bool
			same     bool
			reg      image.Rectangle
			canDelta bool
		)
		// 视频流（H.264/H.265）不需要 JPEG 的瓦片脏区矩阵：当 DXGI 已通过 prevImg 明确告知
		// 是否为新帧时，直接跳过整帧瓦片哈希计算，省掉每帧 5~10ms CPU。
		if venc != nil && !videoDisabled && prevImg != nil {
			same = prevImg == img && dirty.Empty()
		} else {
			grid := fc.gridFor(fk, img, prevImg, dirty)
			since := fcSince
			if needFullFrame {
				since = 0
			}
			fcSeq, same, reg, canDelta = fc.checkDelta(fk, grid, img, since)
			usedFC = true
		}

		flushingTail := false
		if same && !needFullFrame && venc != nil && !videoDisabled && flushRemain > 0 {
			flushingTail = true
		}
		if same && !needFullFrame && !flushingTail {
			// 画面静止：周期性发 36 字节心跳保活，否则等待下个周期或输入唤醒。
			//
			// 心跳的 Seq 与上一数据帧相同（此处 Seq = sentSeq，画面没变）。这是靠重排层
			// 的特殊处理成立的：gui 的 desktopFrameReorder 把「无 payload 的 36 字节帧」
			// 识别为保活帧，只推进游标、不缓冲、不判迟到，原样透传（见其 push 的
			// isHeartbeatFrame 分支）。**不要**顺手把它改成 sentSeq+1 去「参与排序」——
			// 那会让静止期的心跳进入重排缓冲，等缺口超时后才放出，白白拖慢保活。
			if !lastSendAt.IsZero() && time.Since(lastSendAt) >= desktopStreamHeartbeatWait {
				hb := EncodeDesktopFrame(DesktopFrameHeader{
					Version:  desktopFrameVersion,
					Codec:    DesktopCodecJPEG,
					Flags:    DesktopFlagUnchanged,
					Displays: clampU8(n),
					Seq:      sentSeq,
					ScreenW:  clampU16(rect.Dx()),
					ScreenH:  clampU16(rect.Dy()),
					ProcMS:   clampU16(int(time.Since(began).Milliseconds())),
					Reserved: desktopReserved(venc),
				}, nil)
				if mb.putIfEmpty(hb) {
					lastSendAt = time.Now()
				}
			}
			// 画面静止时也要发光标：纯移动鼠标不产生画面帧，不在这里补发指针就跟不上；
			// 若本次发出了新光标则清零 idleRounds，避免静止桌面快速移动鼠标时 5 帧后跌到 20Hz。
			if maybeCursor() {
				idleRounds = 0
			}
			poll := frameInterval
			if ops.CaptureHint == nil && ops.CaptureScaledHint == nil {
				backoff := desktopWaitPollNoHint * time.Duration(idleRounds+1)
				if backoff > desktopWaitPollIdleMax {
					backoff = desktopWaitPollIdleMax
				}
				if backoff > poll {
					poll = backoff
				}
			} else if idleRounds >= 5 && poll < 50*time.Millisecond {
				poll = 50 * time.Millisecond
			}
			idleRounds++
			timer := time.NewTimer(poll)
			select {
			case <-streamCtx.Done():
				timer.Stop()
			case <-wakeCh:
				timer.Stop()
				idleRounds = 0
			case <-timer.C:
			}
			continue
		}

		// 帧头 Seq 必须严格单调递增（每次发出带 payload 的画面帧 +1，含普通帧、关键帧、尾帧冲刷与
		// JPEG 增量/全帧），与 fc 内部版本号彻底解耦。否则视频流经 DXGI 快速路径推高 sentSeq 后，
		// 一旦因锁屏/解锁/UAC 切桌面触发 dxgiReleaseAll 或回退 GDI（prevImg==nil），落入 fc.checkDelta
		// 会返回远小于 sentSeq 的旧序号并倒拨 sentSeq，导致接收端重排层把后续画面全部当迟到帧丢弃。
		seq := sentSeq + 1

		idleRounds = 0
		var (
			hdr  DesktopFrameHeader
			data []byte
		)
		// 缩放宽度固定按用户请求的 a.MaxWidth；ABR 只调码率/帧率，绝不在同一路流里改
		// 编码尺寸（浏览器 VideoDecoder 对中途 coded size 变化并不可靠，且会让「原画」
		// 被悄悄降成 720p/480p）。分辨率变化只由前端自动档重开新流完成。
		mw := a.MaxWidth
		sw, sh := img.Bounds().Dx(), img.Bounds().Dy()
		if !ladderFitted && sw > 0 {
			ladderFitted = true
			effW := sw
			if a.MaxWidth < effW {
				effW = a.MaxWidth
			}
			ladder.fitToWidth(effW)
			log.Printf("desktop_stream: 有效画面宽度 %d（源 %d，请求 %d），档位起始 → %s @%dkbps",
				effW, sw, a.MaxWidth, ladder.current().Name, ladder.current().BitrateBps/1000)
		}
		dw, dh := sw, sh
		if sw > mw {
			dw = mw
			dh = sh * dw / sw
			if dh < 1 {
				dh = 1
			}
		}

		// 若客户端协商了 H.265/H.264 且尚未熔断，按偏好顺序尝试视频编码；失败或熔断则在同帧无缝切回 JPEG。
		sentVideo := false
		if !videoDisabled && !cb.tripped() {
			scaled := scaleToWidth(img, mw)
			ew, eh := scaled.Bounds().Dx()&^1, scaled.Bounds().Dy()&^1
			if ew >= 16 && eh >= 16 {
				if ew != scaled.Bounds().Dx() || eh != scaled.Bounds().Dy() {
					scaled = scaled.SubImage(image.Rect(0, 0, ew, eh)).(*image.RGBA)
				}
				if venc == nil {
					for _, pref := range videoPrefs {
						// HEVC 用 0.65 系数压码率；H.264 保持原阶梯
						bps := videoBitrateForFamily(ladder.current().BitrateBps, pref)
						mkT0 := time.Now()
						e, err := makeEncoder(pref, ew, eh, bps, curFPS)
						if err == nil {
							if !setActiveVenc(e) {
								break
							}
							vencW, vencH, vencFam = ew, eh, pref
							vencBitrate, vencFPS = bps, curFPS
							if pref == "h265" {
								vencCodec = DesktopCodecH265
							} else {
								vencCodec = DesktopCodecH264
							}
							flushRemain = 0
							needFullFrame = true
							forceReconfig = false
							vencWarmup = true
							vencStartAt = mkT0
							cb = newEncoderCircuitBreaker(3, 20, 120*time.Millisecond)
							log.Printf("desktop_stream: 编码器 %s %dx%d @%dfps %dkbps", e.Name(), ew, eh, curFPS, bps/1000)
							break
						}
						log.Printf("desktop_stream: 编码器候选 %s 不可用: %v", pref, err)
					}
					if streamCtx.Err() != nil {
						break
					}
					if venc == nil {
						videoDisabled = true
					}
				} else {
					// 尺寸/码率/帧率任一与当前编码器不符就重配（ABR 改档、回退限帧都走这里，
					// 不再在发送处立即重建进程；重配失败按编码器故障回落）。
					wantBps := videoBitrateForFamily(ladder.current().BitrateBps, vencFam)
					if vencW != ew || vencH != eh || vencBitrate != wantBps || vencFPS != curFPS || forceReconfig {
						rcT0 := time.Now()
						if err := venc.Reconfigure(ew, eh, wantBps, curFPS); err != nil {
							// 重配失败按该编码器故障处理：从候选里移除这一族，
							// 若还有备选（如 H.265 → H.264）则重置熔断器让下一帧启用备选，全部耗尽才回落 JPEG。
							cb.recordFailure()
							forceReconfig = false
							failedFam := vencFam
							closeActiveVenc()
							var rest []string
							for _, p := range videoPrefs {
								if p != failedFam {
									rest = append(rest, p)
								}
							}
							videoPrefs = rest
							if len(videoPrefs) == 0 {
								videoDisabled = true
							} else {
								cb = newEncoderCircuitBreaker(3, 20, 120*time.Millisecond)
							}
							flushRemain = 0
							needFullFrame = true
							log.Printf("desktop_stream: 编码器重配失败（%s）: %v，尝试下一个候选或回落 JPEG", failedFam, err)
						} else {
							forceReconfig = false
							vencW, vencH, vencBitrate, vencFPS = ew, eh, wantBps, curFPS
							vencWarmup = true
							vencStartAt = rcT0
							flushRemain = 0
							needFullFrame = true
							log.Printf("desktop_stream: 编码器重配 %dx%d @%dfps %dkbps", ew, eh, curFPS, wantBps/1000)
						}
					}
				}
				if streamCtx.Err() != nil {
					break
				}
				if venc != nil && !videoDisabled {
					encT0 := time.Now()
					nal, isKey, encErr := venc.Encode(scaled, needFullFrame)
					if encErr != nil || len(nal) == 0 {
						cb.recordFailure()
						// 本帧编码失败立即关闭；若还有备选视频编码（如 H.265 失败改试 H.264），
						// 重置熔断器使下帧能切到下一个候选，全部耗尽才彻底回落 JPEG。
						failedFam := vencFam
						closeActiveVenc()
						var rest []string
						for _, p := range videoPrefs {
							if p != failedFam {
								rest = append(rest, p)
							}
						}
						videoPrefs = rest
						if len(videoPrefs) == 0 {
							videoDisabled = true
						} else {
							cb = newEncoderCircuitBreaker(3, 20, 120*time.Millisecond)
						}
						needFullFrame = true
					} else {
						if vencWarmup {
							// 刚创建/重配后的首个冷启动帧包含进程与硬件上下文初始化，不计入稳态编码耗时熔断窗口。
							vencWarmup = false
							if !vencStartAt.IsZero() {
								vencStartupDur = time.Since(vencStartAt)
							} else {
								vencStartupDur = time.Since(encT0)
							}
							// 新 IDR 已实际产出：刷新 PLI 冷却起点并排空重建期间堆积的滞后 PLI 标志，
							// 防止刚建好的编码器在下一循环立刻被旧 PLI 再次杀掉重建。
							if !lastPLIAt.IsZero() {
								lastPLIAt = time.Now()
							}
							if kf, ok := sink.(agent.DatagramKeyframeFeedback); ok {
								_ = kf.TakeDatagramKeyframeRequest()
							}
						} else {
							cb.recordSuccess(time.Since(encT0))
						}
						if cb.tripped() {
							// 当前编码族触发慢帧熔断：从候选列表剔除并重置熔断器，让下一帧尝试下一个视频候选（如 H.265 -> H.264），全部耗尽才回落 JPEG。
							failedFam := vencFam
							closeActiveVenc()
							var rest []string
							for _, p := range videoPrefs {
								if p != failedFam {
									rest = append(rest, p)
								}
							}
							videoPrefs = rest
							if len(videoPrefs) == 0 {
								videoDisabled = true
							} else {
								cb = newEncoderCircuitBreaker(3, 20, 120*time.Millisecond)
							}
							needFullFrame = true
						} else {
							var fl uint8
							if isKey {
								fl |= DesktopFlagKeyframe
							}
							hdr = DesktopFrameHeader{
								Version:  desktopFrameVersion,
								Codec:    vencCodec,
								Flags:    fl,
								Displays: clampU8(n),
								Seq:      seq,
								CanvasW:  clampU16(ew),
								CanvasH:  clampU16(eh),
								X:        0,
								Y:        0,
								W:        clampU16(ew),
								H:        clampU16(eh),
								ScreenW:  clampU16(rect.Dx()),
								ScreenH:  clampU16(rect.Dy()),
								ProcMS:   clampU16(int(time.Since(began).Milliseconds())),
								Reserved: desktopReserved(venc),
							}
							data = nal
							sentVideo = true
						}
					}
				}
			}
		}

		sentDelta := false
		if !sentVideo && allowDelta && !needFullFrame && canDelta && !reg.Empty() {
			if dr := srcRectToDst(reg, sw, sh, dw, dh); !dr.Empty() && deltaWorth(dr, dw, dh) {
				part := scaleRect(img, dw, dh, dr)
				data, err = encodeJPEGCapped(part, a.Quality, desktopStreamMaxJPEGBytes)
				if err != nil {
					mb.close()
					<-sendErrCh
					return nil, err
				}
				hdr = DesktopFrameHeader{
					Version:  desktopFrameVersion,
					Codec:    DesktopCodecJPEG,
					Flags:    DesktopFlagDelta,
					Displays: clampU8(n),
					Seq:      seq,
					CanvasW:  clampU16(dw),
					CanvasH:  clampU16(dh),
					X:        clampU16(dr.Min.X),
					Y:        clampU16(dr.Min.Y),
					W:        clampU16(dr.Dx()),
					H:        clampU16(dr.Dy()),
					ScreenW:  clampU16(rect.Dx()),
					ScreenH:  clampU16(rect.Dy()),
					ProcMS:   clampU16(int(time.Since(began).Milliseconds())),
					Reserved: desktopReserved(venc),
				}
				sentDelta = true
			}
		}
		if !sentVideo && !sentDelta {
			out := scaleToWidth(img, mw)
			data, err = encodeJPEGCapped(out, a.Quality, desktopStreamMaxJPEGBytes)
			if err != nil {
				mb.close()
				<-sendErrCh
				return nil, err
			}
			ow, oh := out.Bounds().Dx(), out.Bounds().Dy()
			hdr = DesktopFrameHeader{
				Version:  desktopFrameVersion,
				Codec:    DesktopCodecJPEG,
				Flags:    DesktopFlagKeyframe,
				Displays: clampU8(n),
				Seq:      seq,
				CanvasW:  clampU16(ow),
				CanvasH:  clampU16(oh),
				X:        0,
				Y:        0,
				W:        clampU16(ow),
				H:        clampU16(oh),
				ScreenW:  clampU16(rect.Dx()),
				ScreenH:  clampU16(rect.Dy()),
				ProcMS:   clampU16(int(time.Since(began).Milliseconds())),
				Reserved: desktopReserved(venc),
			}
		}

		pkt := EncodeDesktopFrame(hdr, data)
		if sentVideo {
			// H.264/H.265 必须保证 P 帧参考链完整，使用编码前背压而非丢弃已编码帧。
			putT0 := time.Now()
			if !mb.putBlocking(streamCtx, pkt) {
				break
			}
			needFullFrame = false
			// 往邮箱塞帧被挡住的时长就是链路/对端消费不过来的信号，交给 ABR 决定降档或回升；
			// 改档会在上面的重配分支重建编码器并强制下一帧关键帧（needFullFrame）。
			// 数据报路径下邮箱几乎不会阻塞，拥塞信号改由 help 反馈的坏帧率提供（ObserveLoss）。
			action := abr.Observe(time.Since(putT0), time.Now())
			if fb, ok := sink.(agent.DatagramFeedback); ok {
				if st := fb.DatagramStats(); st.Active {
					// 报告携带有效 ReportSeq 时按序号去重，防止同一份 500ms 报告被重复消费击穿滞回；
					// ReportSeq==0 兼容旧测试 stub。
					if st.ReportSeq == 0 || st.ReportSeq != lastReportSeq {
						if st.ReportSeq != 0 {
							lastReportSeq = st.ReportSeq
						}
						// 非拥塞无线突发丢包（低排队延迟 + 坏帧率 <25%）已由发送端抬高 FEC 保底片数
						// 对症抗丢包，此处抑制 ABR 降档，保住画面清晰度不被无谓压糊。
						if !st.BurstOnly {
							if a2 := abr.ObserveLoss(st.LossPct, time.Now()); a2 != abrHold {
								action = a2
							}
						}
					}
					// 仍有有效丢帧（≥噪底阈值但未达降档线）时抑制 Observe 的回升动作，避免在丢包期盲目升档。
					if st.LossPct >= abrLossNoiseFloorPct && action == abrUp {
						action = abrHold
					}
				}
			}
			// ABR 改档只改 ladder/curFPS：下一次循环发现尺寸/码率/帧率与编码器不符会自动
			// Reconfigure（见上面的重配分支），避免在发送处同步重建编码器卡住采集。
			switch action {
			case abrDown:
				if ladder.stepDown() {
					flushRemain = 0
					needFullFrame = true
					log.Printf("desktop_stream: ABR 降档 → %s @%dkbps", ladder.current().Name, ladder.current().BitrateBps/1000)
				} else if curFPS > abrMinFPS {
					// 码率阶梯已到底：再省一档帧率，让每帧分到双倍码率，比继续压码率更能保住清晰度。
					curFPS = abrMinFPS
					frameInterval = time.Second / time.Duration(curFPS)
					flushRemain = 0
					needFullFrame = true
					log.Printf("desktop_stream: ABR 降帧率 → %d fps（阶梯已到底）", curFPS)
				}
				abr.Applied(time.Now())
			case abrUp:
				if curFPS < maxFPS {
					// 先还帧率再升码率档，别在链路刚好转时一次改两样。
					curFPS = maxFPS
					frameInterval = time.Second / time.Duration(curFPS)
					flushRemain = 0
					needFullFrame = true
					log.Printf("desktop_stream: ABR 恢复帧率 → %d fps", curFPS)
				} else if ladder.stepUp() {
					flushRemain = 0
					needFullFrame = true
					log.Printf("desktop_stream: ABR 回升档位 → %s @%dkbps", ladder.current().Name, ladder.current().BitrateBps/1000)
				}
				abr.Applied(time.Now())
			}
			if !needFullFrame {
				if flushingTail {
					flushRemain--
				} else if rep, ok := venc.(pipelineDepthReporter); ok {
					flushRemain = rep.PipelineDepth()
				}
			}
		} else {
			flushRemain = 0
			dropped, reusedSeq := mb.putFrame(pkt)
			if dropped {
				// 发生积压丢帧：下一帧必须发全帧，防止接收端缺少中间 delta 依赖而花屏。
				needFullFrame = true
			} else {
				needFullFrame = false
			}
			if reusedSeq {
				// 槽内未发出的旧数据帧被覆盖，新帧沿用其序号，sentSeq 保持不变避免制造假缺口。
				seq = sentSeq
			}
		}
		sentSeq = seq
		if usedFC {
			fcSince = fcSeq
		} else if !flushingTail || !sentVideo {
			fcSince = 0
		}
		sentFrames++
		lastSendAt = time.Now()
		// 画面帧之后紧跟着更新光标：画面与指针在同一次循环里一起推进，避免出现
		// 「画面已经是新的、指针还停在上一个位置」。
		maybeCursor()

		// 正在冲刷 FFmpeg 管线尾帧时不等 frameInterval，立刻把刚打的字/刚停下的窗口冲出。
		if flushRemain > 0 && flushingTail {
			continue
		}
		if rem := frameInterval - time.Since(began); rem > 0 {
			timer := time.NewTimer(rem)
			select {
			case <-streamCtx.Done():
				timer.Stop()
			case <-wakeCh:
				timer.Stop()
			case <-timer.C:
			}
		}
	}

	mb.close()
	sendErr := <-sendErrCh
	if sendErr != nil && ctx.Err() == nil {
		return nil, sendErr
	}
	return json.Marshal(map[string]any{"frames": sentFrames})
}
