package tools

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"strings"
	"sync"
	"time"

	"github.com/remote-assist/tool/internal/agent"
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

func (t *DesktopStreamTool) Name() string { return "desktop_stream" }

// desktopLatestMailbox 1 槽最新帧邮箱：网络写慢时丢弃未发出的旧帧，防止延迟雪崩。
// 若发生丢帧（dropped=true），调用方须重置参考帧状态以便下一帧发全帧。
type desktopLatestMailbox struct {
	mu      sync.Mutex
	pending []byte
	notify  chan struct{}
	space   chan struct{}
	closed  bool
}

func newDesktopLatestMailbox() *desktopLatestMailbox {
	return &desktopLatestMailbox{
		notify: make(chan struct{}, 1),
		space:  make(chan struct{}, 1),
	}
}

func (m *desktopLatestMailbox) put(pkt []byte) (dropped bool) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return false
	}
	dropped = m.pending != nil
	m.pending = pkt
	m.mu.Unlock()
	select {
	case m.notify <- struct{}{}:
	default:
	}
	return dropped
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
		if m.pending != nil {
			pkt := m.pending
			m.pending = nil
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
	defer fc.release()
	fk := frameKey{a.Display, a.MaxWidth, a.Quality}
	frameInterval := time.Second / time.Duration(a.MaxFPS)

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
	cb := newEncoderCircuitBreaker(3, 20, 120*time.Millisecond)
	var (
		venc          VideoEncoder
		vencCodec     uint8
		vencW, vencH  int
		vencFam       string
		videoDisabled = len(videoPrefs) == 0
	)
	defer func() {
		if venc != nil {
			venc.Close()
		}
	}()

	type pipelineDepthReporter interface {
		PipelineDepth() int
	}
	var (
		sentSeq       uint64
		sentFrames    uint64
		lastSendAt    time.Time
		idleRounds    int
		flushRemain   int // FFmpeg 管线尾帧冲刷计数：画面刚静止时立刻把压在管线里的最新画面顶出来
		needFullFrame = true
	)

	for {
		if streamCtx.Err() != nil {
			break
		}
		wakeCh := desktopInputSignal()
		began := time.Now()
		touchDesktopIdle()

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
			mb.close()
			<-sendErrCh
			return nil, fmt.Errorf("capture failed: %w", err)
		}
		n := 1
		if ops.Displays != nil {
			if c, e := ops.Displays(); e == nil && c > 0 {
				n = c
			}
		}

		var (
			seq      uint64
			same     bool
			reg      image.Rectangle
			canDelta bool
		)
		// 视频流（H.264/H.265）不需要 JPEG 的瓦片脏区矩阵：当 DXGI 已通过 prevImg 明确告知
		// 是否为新帧时，直接跳过整帧瓦片哈希计算，省掉每帧 5~10ms CPU。
		if venc != nil && !videoDisabled && prevImg != nil {
			if prevImg == img && dirty.Empty() {
				seq = sentSeq
				same = true
			} else {
				seq = sentSeq + 1
				same = false
			}
		} else {
			grid := fc.gridFor(fk, img, prevImg, dirty)
			since := sentSeq
			if needFullFrame {
				since = 0
			}
			seq, same, reg, canDelta = fc.checkDelta(fk, grid, img, since)
		}

		flushingTail := false
		if same && !needFullFrame && venc != nil && !videoDisabled && flushRemain > 0 {
			flushingTail = true
			// 冲刷帧是压在编码管线里的**真实画面**（画面刚静止时把最新内容顶出来），
			// 每帧都有 payload。它们不能沿用 sentSeq：重排层按帧头 Seq 去重，同号的
			// 第二帧起会被当成重复丢弃，画面停在更旧的内容上，而且没有空洞、不会报
			// stream_incomplete——完全静默。这里给它一个新号，和普通帧一样推进 sentSeq。
			seq = sentSeq + 1
		}
		if same && !needFullFrame && !flushingTail {
			// 画面静止：周期性发 36 字节心跳保活，否则等待下个周期或输入唤醒。
			//
			// 心跳的 Seq 与上一数据帧相同（此处 seq = sentSeq，画面没变）。这是靠重排层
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
					Seq:      seq,
					ScreenW:  clampU16(rect.Dx()),
					ScreenH:  clampU16(rect.Dy()),
					ProcMS:   clampU16(int(time.Since(began).Milliseconds())),
					Reserved: desktopReserved(venc),
				}, nil)
				mb.put(hb)
				lastSendAt = time.Now()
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

		idleRounds = 0
		var (
			hdr  DesktopFrameHeader
			data []byte
		)
		sw, sh := img.Bounds().Dx(), img.Bounds().Dy()
		dw, dh := sw, sh
		if sw > a.MaxWidth {
			dw = a.MaxWidth
			dh = sh * dw / sw
			if dh < 1 {
				dh = 1
			}
		}

		// 若客户端协商了 H.265/H.264 且尚未熔断，按偏好顺序尝试视频编码；失败或熔断则在同帧无缝切回 JPEG。
		sentVideo := false
		if !videoDisabled && !cb.tripped() {
			scaled := scaleToWidth(img, a.MaxWidth)
			ew, eh := scaled.Bounds().Dx()&^1, scaled.Bounds().Dy()&^1
			if ew >= 16 && eh >= 16 {
				if ew != scaled.Bounds().Dx() || eh != scaled.Bounds().Dy() {
					scaled = scaled.SubImage(image.Rect(0, 0, ew, eh)).(*image.RGBA)
				}
				if venc == nil {
					for _, pref := range videoPrefs {
						// HEVC 用 0.65 系数压码率；H.264 保持原阶梯
						e, err := makeEncoder(pref, ew, eh, videoBitrateForFamily(ladder.current().BitrateBps, pref), a.MaxFPS)
						if err == nil {
							venc, vencW, vencH, vencFam = e, ew, eh, pref
							if pref == "h265" {
								vencCodec = DesktopCodecH265
							} else {
								vencCodec = DesktopCodecH264
							}
							break
						}
					}
					if venc == nil {
						videoDisabled = true
					}
				} else if vencW != ew || vencH != eh {
					if err := venc.Reconfigure(ew, eh, videoBitrateForFamily(ladder.current().BitrateBps, vencFam), a.MaxFPS); err != nil {
						venc.Close()
						venc = nil
						videoDisabled = true
					} else {
						vencW, vencH = ew, eh
					}
				}
				if venc != nil && !videoDisabled {
					encT0 := time.Now()
					nal, isKey, encErr := venc.Encode(scaled, needFullFrame)
					if encErr != nil || len(nal) == 0 {
						cb.recordFailure()
						// 本帧编码失败立即关闭；若还有备选视频编码（如 H.265 失败改试 H.264），
						// 下帧切到下一个候选，全部耗尽才彻底回落 JPEG。
						venc.Close()
						venc = nil
						var rest []string
						for _, p := range videoPrefs {
							if p != vencFam {
								rest = append(rest, p)
							}
						}
						videoPrefs = rest
						if len(videoPrefs) == 0 {
							videoDisabled = true
						}
						needFullFrame = true
					} else {
						cb.recordSuccess(time.Since(encT0))
						if cb.tripped() {
							venc.Close()
							venc = nil
							videoDisabled = true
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
			out := scaleToWidth(img, a.MaxWidth)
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
			if !mb.putBlocking(streamCtx, pkt) {
				break
			}
			needFullFrame = false
			if flushingTail {
				flushRemain--
			} else if rep, ok := venc.(pipelineDepthReporter); ok {
				flushRemain = rep.PipelineDepth()
			}
		} else {
			flushRemain = 0
			dropped := mb.put(pkt)
			if dropped {
				// 发生积压丢帧：下一帧必须发全帧，防止接收端缺少中间 delta 依赖而花屏。
				needFullFrame = true
			} else {
				needFullFrame = false
			}
		}
		sentSeq = seq
		sentFrames++
		lastSendAt = time.Now()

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
