package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 可选系统视频编码器探针（基于本机或缓存目录中的 ffmpeg，零 cgo 与零硬依赖）：
// - 支持 H.265 (HEVC) 与 H.264 (AVC) 双模探测与协商。
// - 采用 fragmented MP4 (frag_every_frame+empty_moov+default_base_moof) 管道输出，
//   按 4 字节 box 长度精确自定界单帧，0ms 等待且绝不依赖下一帧，再将 AVCC/HVCC 转为 Annex-B。
// - 若系统未安装 ffmpeg 或设置 REMOTE_DESKTOP_VIDEO_ENCODER=off，立即返回 errNoVideoEncoder，
//   由 desktop_stream 无感保持纯 Go JPEG/Delta 基线。

type ffmpegVideoEncoder struct {
	mu          sync.Mutex
	procMu      sync.Mutex // 独立短锁：允许 Interrupt/Close 在 Encode 阻塞写管道时立即打断子进程，避免死锁
	family      string     // "h265" | "h264"
	name        string
	w, h        int
	bitrateBps  int
	fps         int
	cmd         *exec.Cmd
	stdin       io.WriteCloser
	frameCh     chan []byte
	errCh       chan error
	closeCh     chan struct{}
	readDone    chan struct{} // readMP4Boxes 退出信号：closeLocked 先等它结束再 cmd.Wait() 遵守 os/exec 管道契约
	psMu        sync.Mutex
	cachedVPS   []byte
	cachedSPS   []byte
	cachedPPS   []byte
	mdatFmt     mdatFormat // 首帧无歧义检测后锁存的 mdat 封装格式
	primed      bool
	pipeDepth   int // 首帧预热后测得的管线缓冲帧数，用于静止时冲刷尾帧
	closed      bool
	interrupted bool // 外部调用 Interrupt/Close 置位，防止并发 Reconfigure 复活已取消的编码器
}

var (
	ffmpegProbeMu  sync.Mutex
	ffmpegProbed   bool
	ffmpegPath     string
	ffmpegEncoders map[string]bool
)

func resetFFmpegProbeCache() {
	ffmpegProbeMu.Lock()
	ffmpegProbed = false
	ffmpegPath = ""
	ffmpegEncoders = nil
	ffmpegProbeMu.Unlock()
}

func probeFFmpegEncoders() (string, map[string]bool) {
	ffmpegProbeMu.Lock()
	defer ffmpegProbeMu.Unlock()
	if ffmpegProbed {
		return ffmpegPath, ffmpegEncoders
	}
	ffmpegProbed = true
	p := findFFmpegBinary()
	if p == "" {
		maybeAutoDownloadFFmpegAsync()
		return "", nil
	}
	out, err := exec.Command(p, "-hide_banner", "-encoders").CombinedOutput()
	if err != nil {
		return "", nil
	}
	ffmpegPath = p
	ffmpegEncoders = map[string]bool{}
	cands := []string{
		"hevc_mf", "hevc_nvenc", "hevc_qsv", "hevc_amf", "hevc_videotoolbox", "hevc_vaapi", "hevc_v4l2m2m", "libx265",
		"h264_mf", "h264_nvenc", "h264_qsv", "h264_amf", "h264_videotoolbox", "h264_vaapi", "h264_v4l2m2m", "libx264",
	}
	for _, cand := range cands {
		if bytes.Contains(out, []byte(cand)) {
			ffmpegEncoders[cand] = true
		}
	}
	return ffmpegPath, ffmpegEncoders
}

// ---------- 硬件编码器运行时校验 ----------
// 仅凭 `ffmpeg -encoders` 的列表会误判：Windows 上 hevc_mf 可能列出了编码器、实际提交首帧
// 却返回 0x80004005；虚拟机/远程桌面里 NVENC/QSV 也可能没有可用设备。这里对候选编码器做一次
// 极小的真实编码（64x64、3 帧、输出到 null），成功才认为可用；结果按进程缓存。

// encoderUsableEntry 试编结果缓存：成功永久可信；失败只短缓存——硬件编码器可能因为
// 上一次流刚停（QSV 会话/驱动未释放）瞬时试编失败，若把 false 永久缓存，整个 share
// 进程生命周期都会跳过该编码器（H.265 就一直协商不上，只能回退 H.264）。
type encoderUsableEntry struct {
	ok bool
	at time.Time
}

const (
	// encoderFailTTL 试编失败结果的缓存时长，过期后重新试编。
	encoderFailTTL = 15 * time.Second
	// encoderProbeTimeout 单次试编超时（硬件编码器首次初始化较慢，QSV HEVC 约 1~3s）。
	encoderProbeTimeout = 6 * time.Second
)

var (
	encoderUsableMu sync.Mutex
	encoderUsableOK = map[string]encoderUsableEntry{}
	// encoderProbeMu 串行化真实试编：硬件编码器（尤其 QSV）不支持并发会话，预热 goroutine 与
	// 首次 desktop_stream 同时试编同一/不同硬件编码器会互相挤掉，误判为不可用。
	encoderProbeMu sync.Mutex
)

func resetEncoderUsabilityCacheForTest() {
	encoderUsableMu.Lock()
	encoderUsableOK = map[string]encoderUsableEntry{}
	encoderUsableMu.Unlock()
}

func vaapiDevice() string {
	if d := strings.TrimSpace(os.Getenv("REMOTE_DESKTOP_VAAPI_DEVICE")); d != "" {
		return d
	}
	return "/dev/dri/renderD128"
}

func isVAAPIEncoder(name string) bool { return strings.Contains(strings.ToLower(name), "vaapi") }

// videoEncoderTuning 各编码器的低延迟参数；试编与正式流共用同一组参数，保证探针结论有效。
func videoEncoderTuning(name string) []string {
	low := strings.ToLower(name)
	switch {
	case strings.Contains(low, "nvenc"):
		// p3 在 tune=ull 下兼顾极低编码延迟与运动估计精度，避免 p1 在拖动窗口等动态画面下
		// 产生明显块效应马赛克。
		args := []string{"-preset", "p3", "-tune", "ull", "-rc", "vbr", "-zerolatency", "1", "-delay", "0"}
		if strings.HasPrefix(low, "h264_") {
			args = append(args, "-profile:v", "main")
		}
		return args
	case strings.Contains(low, "qsv"):
		// async_depth 默认 4 会把首帧压住好几帧，实时流必须降到 1
		args := []string{"-preset", "veryfast", "-look_ahead", "0", "-async_depth", "1"}
		if strings.HasPrefix(low, "h264_") {
			// QSV 默认输出 High profile；约束成 Main，与前端 WebCodecs 首选
			// avc1.4D40..（Main）一致，避免 profile 不符造成解码异常。
			args = append(args, "-profile:v", "main")
		}
		return args
	case strings.Contains(low, "amf"):
		args := []string{"-quality", "speed", "-usage", "ultralowlatency"}
		if strings.HasPrefix(low, "h264_") {
			args = append(args, "-profile:v", "main")
		}
		return args
	case strings.Contains(low, "videotoolbox"):
		return []string{"-realtime", "1"}
	}
	return nil
}

func encoderSmokeArgs(name string) []string {
	args := []string{"-hide_banner", "-loglevel", "error"}
	if isVAAPIEncoder(name) {
		args = append(args, "-vaapi_device", vaapiDevice())
	}
	// 256x144：部分 QSV 驱动在 64x64 这种极小分辨率下会卡死，真实流最小也有几百像素
	args = append(args, "-f", "lavfi", "-i", "color=c=black:s=256x144:r=10", "-frames:v", "3", "-an", "-c:v", name)
	if isVAAPIEncoder(name) {
		args = append(args, "-vf", "format=nv12,hwupload")
	}
	args = append(args, videoEncoderTuning(name)...)
	args = append(args, "-f", "null", "-")
	return args
}

func encoderUsable(bin, name string) bool {
	now := time.Now()
	encoderUsableMu.Lock()
	if e, ok := encoderUsableOK[name]; ok {
		if e.ok || now.Sub(e.at) < encoderFailTTL {
			encoderUsableMu.Unlock()
			return e.ok
		}
	}
	encoderUsableMu.Unlock()
	encoderProbeMu.Lock()
	defer encoderProbeMu.Unlock()
	// 拿到串行锁后复查：可能已被并发的预热/建流探测过。
	now = time.Now()
	encoderUsableMu.Lock()
	if e, ok := encoderUsableOK[name]; ok {
		if e.ok || now.Sub(e.at) < encoderFailTTL {
			encoderUsableMu.Unlock()
			return e.ok
		}
	}
	encoderUsableMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), encoderProbeTimeout)
	defer cancel()
	ok := exec.CommandContext(ctx, bin, encoderSmokeArgs(name)...).Run() == nil
	encoderUsableMu.Lock()
	encoderUsableOK[name] = encoderUsableEntry{ok: ok, at: time.Now()}
	encoderUsableMu.Unlock()
	return ok
}

// autoEncoderOrder 平台默认的编码器顺序：**硬件优先、软编兜底**。
//
// 2026-12 调整：此前 H.264 固定 libx264 优先（画质稳），但软编在 1080p60 / 高码率下
// 吃 CPU 且码率效率不如硬件编码（实测同画质 QSV 码流约小 2 倍），慢上行链路下更容易
// 掉帧。现在：
//   - Windows: nvenc → qsv → amf → libx264 → h264_mf（MFT 放最后：部分机器运行时探针
//     能过，但 1080p 实际编码会超时/质量差，只在前面的都不可用时才用它）
//   - Linux: nvenc → qsv → vaapi → libx264
//   - macOS: videotoolbox → libx264
//
// 想强制软编可设 REMOTE_DESKTOP_VIDEO_ENCODER=x264。
// H.265 仍只在硬件编码器真实可用时自动启用（libx265 软编太慢）。
func autoEncoderOrder(family, goos string) []string {
	if family == "h265" || family == "hevc" {
		switch goos {
		case "windows":
			return []string{"hevc_nvenc", "hevc_qsv", "hevc_amf", "hevc_mf"}
		case "linux":
			return []string{"hevc_nvenc", "hevc_qsv", "hevc_vaapi", "hevc_v4l2m2m"}
		case "darwin":
			return []string{"hevc_videotoolbox"}
		}
		return nil
	}
	switch goos {
	case "windows":
		return []string{"h264_nvenc", "h264_qsv", "h264_amf", "libx264", "h264_mf"}
	case "linux":
		return []string{"h264_nvenc", "h264_qsv", "h264_vaapi", "libx264"}
	case "darwin":
		return []string{"h264_videotoolbox", "libx264"}
	default:
		return []string{"libx264"}
	}
}

func selectVideoCodecName(family, override string, avail map[string]bool, usable func(string) bool) string {
	return selectVideoCodecNameFor(family, override, avail, usable, runtime.GOOS)
}

// selectVideoCodecNameFor 同 selectVideoCodecName，但可指定平台，便于单测覆盖各 OS 的顺序。
func selectVideoCodecNameFor(family, override string, avail map[string]bool, usable func(string) bool, goos string) string {
	ov := strings.ToLower(strings.TrimSpace(override))
	switch ov {
	case "off", "0", "false", "none":
		return ""
	}
	if usable == nil {
		usable = func(string) bool { return true }
	}
	pick := func(name string) bool { return avail[name] && usable(name) }

	if family == "h265" || family == "hevc" {
		switch ov {
		case "x265", "libx265":
			if pick("libx265") {
				return "libx265"
			}
			return ""
		case "nvenc", "hevc_nvenc":
			if pick("hevc_nvenc") {
				return "hevc_nvenc"
			}
			return ""
		case "qsv", "hevc_qsv":
			if pick("hevc_qsv") {
				return "hevc_qsv"
			}
			return ""
		case "amf", "hevc_amf":
			if pick("hevc_amf") {
				return "hevc_amf"
			}
			return ""
		case "mf", "hevc_mf":
			if pick("hevc_mf") {
				return "hevc_mf"
			}
			return ""
		case "vt", "videotoolbox", "hevc_videotoolbox":
			if pick("hevc_videotoolbox") {
				return "hevc_videotoolbox"
			}
			return ""
		case "vaapi", "hevc_vaapi":
			if pick("hevc_vaapi") {
				return "hevc_vaapi"
			}
			return ""
		case "v4l2m2m", "hevc_v4l2m2m":
			if pick("hevc_v4l2m2m") {
				return "hevc_v4l2m2m"
			}
			return ""
		}
		if strings.HasPrefix(ov, "h264") || ov == "x264" || ov == "libx264" {
			return ""
		}
		// 自动：libx265 软编耗时是 libx264 的 5~7 倍，仍只在显式指定时使用。
		for _, c := range autoEncoderOrder("h265", goos) {
			if pick(c) {
				return c
			}
		}
		return ""
	}

	switch ov {
	case "x264", "libx264":
		if pick("libx264") {
			return "libx264"
		}
		return ""
	case "mf", "h264_mf":
		if pick("h264_mf") {
			return "h264_mf"
		}
		return ""
	case "nvenc", "h264_nvenc":
		if pick("h264_nvenc") {
			return "h264_nvenc"
		}
		return ""
	case "qsv", "h264_qsv":
		if pick("h264_qsv") {
			return "h264_qsv"
		}
		return ""
	case "amf", "h264_amf":
		if pick("h264_amf") {
			return "h264_amf"
		}
		return ""
	case "vt", "videotoolbox", "h264_videotoolbox":
		if pick("h264_videotoolbox") {
			return "h264_videotoolbox"
		}
		return ""
	case "vaapi", "h264_vaapi":
		if pick("h264_vaapi") {
			return "h264_vaapi"
		}
		return ""
	case "v4l2m2m", "h264_v4l2m2m":
		if pick("h264_v4l2m2m") {
			return "h264_v4l2m2m"
		}
		return ""
	}
	for _, c := range autoEncoderOrder("h264", goos) {
		if pick(c) {
			return c
		}
	}
	return ""
}

// newSystemH264Encoder 保持向后兼容。
func newSystemH264Encoder(w, h, bitrateBps, fps int) (VideoEncoder, error) {
	return newSystemVideoEncoder("h264", w, h, bitrateBps, fps)
}

// newSystemVideoEncoder 探测并启动指定编码家族（"h265" 或 "h264"）的系统编码器。
func newSystemVideoEncoder(family string, w, h, bitrateBps, fps int) (VideoEncoder, error) {
	w &^= 1
	h &^= 1
	if w < 16 || h < 16 {
		return nil, fmt.Errorf("invalid video dimensions %dx%d", w, h)
	}
	fam := strings.ToLower(strings.TrimSpace(family))
	if fam == "hevc" {
		fam = "h265"
	}
	if fam != "h264" && fam != "h265" {
		return nil, errNoVideoEncoder
	}
	override := os.Getenv("REMOTE_DESKTOP_VIDEO_ENCODER")
	if strings.EqualFold(strings.TrimSpace(override), "off") {
		return nil, errNoVideoEncoder
	}
	bin, avail := probeFFmpegEncoders()
	if bin == "" || len(avail) == 0 {
		return nil, errNoVideoEncoder
	}
	codec := selectVideoCodecName(fam, override, avail, func(c string) bool { return encoderUsable(bin, c) })
	if codec == "" {
		return nil, errNoVideoEncoder
	}
	enc := &ffmpegVideoEncoder{
		family:     fam,
		name:       codec,
		w:          w,
		h:          h,
		bitrateBps: clampBitrate(bitrateBps),
		fps:        fps,
	}
	if err := enc.start(bin); err != nil {
		return nil, err
	}
	return enc, nil
}

// libx264Preset 按分辨率与帧率选 x264 预设：
//   - 帧率 ≥50：优先保延迟/吞吐，用 ultrafast（otherwise 软编在 1080p60 下可能吃不消）；
//   - 帧率较低：≤1080p 用 superfast（同码率画质更好），更高分辨率回 ultrafast。
func libx264Preset(w, h, fps int) string {
	if fps >= 50 {
		return "ultrafast"
	}
	if w*h <= 1920*1200 {
		return "superfast"
	}
	return "ultrafast"
}

func (e *ffmpegVideoEncoder) start(bin string) error {
	vaapi := isVAAPIEncoder(e.name)
	args := []string{
		"-hide_banner", "-loglevel", "error",
		"-fflags", "nobuffer",
		"-flags", "low_delay",
		"-probesize", "32",
		"-analyzeduration", "0",
	}
	if vaapi {
		args = append(args, "-vaapi_device", vaapiDevice())
	}
	args = append(args,
		"-f", "rawvideo",
		"-pix_fmt", "rgba",
		"-s", fmt.Sprintf("%dx%d", e.w, e.h),
		"-r", strconv.Itoa(e.fps),
		"-i", "pipe:0",
		"-an",
		"-vsync", "0",
		"-c:v", e.name,
	)
	if vaapi {
		// VAAPI 编码器只吃硬件帧：RGBA 先转 NV12 再上传 GPU
		args = append(args, "-vf", "format=nv12,hwupload")
	} else if strings.HasSuffix(e.name, "_qsv") || strings.HasSuffix(e.name, "_amf") || strings.HasSuffix(e.name, "_mf") {
		// QSV/AMF/MediaFoundation 原生吃 NV12，避免额外的 yuv420p -> nv12 二次转换或格式报错。
		args = append(args, "-pix_fmt", "nv12")
	} else {
		args = append(args, "-pix_fmt", "yuv420p")
	}
	args = append(args, "-b:v", strconv.Itoa(e.bitrateBps))
	hw := e.name != "libx264" && e.name != "libx265"
	maxRate := e.bitrateBps + e.bitrateBps/4 // 允许 1.25× 瞬态突发，吸收拖动窗口/IDR 峰值防马赛克
	if hw {
		// 硬件编码器用 VBR + 1× 码率 VBV + 1.25× 峰值许可：0.5× 窗口过窄会逼 1s GOP 的大 IDR
		// 和拖动窗口瞬态运动大幅拉高 QP 产生马赛克；放宽后不增加帧级缓冲延迟且显著稳住动态清晰度。
		args = append(args, "-maxrate", strconv.Itoa(maxRate), "-bufsize", strconv.Itoa(e.bitrateBps))
	}
	// GOP 1 秒：数据报丢帧/缺参考后会停等下一个关键帧，GOP 太长等于花屏/冻结更久。
	args = append(args, "-g", strconv.Itoa(e.fps), "-bf", "0")
	args = append(args, videoEncoderTuning(e.name)...)
	if e.family == "h265" {
		if e.name == "libx265" {
			args = append(args, "-preset", "ultrafast", "-tune", "zerolatency",
				"-x265-params", "frame-threads=1:bframes=0:log-level=error")
		}
		args = append(args, "-tag:v", "hvc1")
	} else if e.name == "libx264" {
		// bufsize 取 1×码率：0.5× 在运动画面下率控窗口太窄、块效应明显；zerolatency 已经
		// 保证无帧级缓冲，放宽到 1× 只影响 VBV 窗口、不增加端到端延迟。
		// 高码率档（>=3Mbps）将 qpmax 压在 36 抑制拖动窗口马赛克；ABR 降到弱网低码率档时
		// 放宽到 42，防止 x264 的 qpmax 覆盖 VBV -maxrate 导致突发超码率引发反向拥塞。
		// 注意：FFmpeg CLI 不认 -qpmax，必须写入 -x264-params（或使用 -qmax）。
		qpMax := "36"
		if e.bitrateBps < 3_000_000 {
			qpMax = "42"
		}
		args = append(args,
			"-preset", libx264Preset(e.w, e.h, e.fps),
			"-tune", "zerolatency",
			"-x264-params", "rc-lookahead=0:sync-lookahead=0:sliced-threads=1:repeat-headers=1:qpmax="+qpMax,
			"-threads", "0",
			"-maxrate", strconv.Itoa(maxRate),
			"-bufsize", strconv.Itoa(e.bitrateBps),
			"-profile:v", "main",
		)
	}
	args = append(args,
		"-flush_packets", "1",
		"-f", "mp4",
		"-movflags", "frag_every_frame+empty_moov+default_base_moof",
		"pipe:1",
	)

	cmd := exec.Command(bin, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return err
	}
	frameCh := make(chan []byte, 16)
	errCh := make(chan error, 1)
	closeCh := make(chan struct{})
	readDone := make(chan struct{})
	e.psMu.Lock()
	e.mdatFmt = mdatFormatUnknown
	e.psMu.Unlock()
	e.procMu.Lock()
	if e.interrupted {
		e.procMu.Unlock()
		_ = stdin.Close()
		_ = stdout.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
		return errors.New("encoder closed")
	}
	e.cmd = cmd
	e.stdin = stdin
	e.frameCh = frameCh
	e.errCh = errCh
	e.closeCh = closeCh
	e.readDone = readDone
	e.procMu.Unlock()
	go func() {
		defer close(readDone)
		e.readMP4Boxes(stdout, frameCh, errCh, closeCh)
	}()
	return nil
}

// readMP4Boxes 按 ISO-BMFF 4 字节大端长度精确逐 box 读取，将 moov 中的参数集与每个 mdat 帧转为 Annex-B。
func (e *ffmpegVideoEncoder) readMP4Boxes(r io.Reader, frameCh chan []byte, errCh chan error, closeCh <-chan struct{}) {
	br := bufio.NewReaderSize(r, 128*1024)
	var hdr [8]byte
	fail := func(err error) {
		select {
		case errCh <- err:
		default:
		}
		close(frameCh)
	}
	for {
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			fail(err)
			return
		}
		size := uint64(binary.BigEndian.Uint32(hdr[0:4]))
		boxType := string(hdr[4:8])
		headerLen := uint64(8)
		if size == 1 {
			var ext [8]byte
			if _, err := io.ReadFull(br, ext[:]); err != nil {
				fail(err)
				return
			}
			size = binary.BigEndian.Uint64(ext[:])
			headerLen = 16
		}
		if size < headerLen || size > 64<<20 {
			fail(fmt.Errorf("invalid mp4 box %q size=%d", boxType, size))
			return
		}
		body := make([]byte, size-headerLen)
		if _, err := io.ReadFull(br, body); err != nil {
			fail(err)
			return
		}
		switch boxType {
		case "moov":
			e.parseMoovParamSets(body)
		case "mdat":
			annexB := e.decodeMDAT(body)
			if len(annexB) == 0 {
				// 两种格式都解析不出 NAL：绝不能静默丢帧继续，否则会出现「编码器看似正常、
				// 实际每帧都被吞掉」的黑屏。令 Encode 收到错误，交给熔断器切下一个候选/回落 JPEG。
				fail(fmt.Errorf("unrecognized mdat format (%d bytes)", len(body)))
				return
			}
			// H.264/H.265 帧存在严格参考链，绝不丢弃已编码的旧帧（特别是首帧预热期的 IDR）；
			// 通道满时等待消费或关闭信号退出，避免破坏参考链也避免关闭时泄漏读协程。
			select {
			case frameCh <- annexB:
			case <-closeCh:
				return
			}
		}
	}
}

func (e *ffmpegVideoEncoder) parseMoovParamSets(moovBody []byte) {
	if e.family == "h265" {
		if hvcc := findMP4SubBox(moovBody, "hvcC"); len(hvcc) > 23 {
			vps, sps, pps := parseHVCC(hvcc)
			e.psMu.Lock()
			if len(vps) > 0 {
				e.cachedVPS = vps
			}
			if len(sps) > 0 {
				e.cachedSPS = sps
			}
			if len(pps) > 0 {
				e.cachedPPS = pps
			}
			e.psMu.Unlock()
		}
		return
	}
	if avcc := findMP4SubBox(moovBody, "avcC"); len(avcc) > 7 {
		sps, pps := parseAVCC(avcc)
		e.psMu.Lock()
		if len(sps) > 0 {
			e.cachedSPS = sps
		}
		if len(pps) > 0 {
			e.cachedPPS = pps
		}
		e.psMu.Unlock()
	}
}

func findMP4SubBox(b []byte, tag string) []byte {
	t := []byte(tag)
	for off := 0; off+8 <= len(b); {
		idx := bytes.Index(b[off:], t)
		if idx < 0 {
			return nil
		}
		pos := off + idx
		if pos >= 4 {
			sz := int(binary.BigEndian.Uint32(b[pos-4 : pos]))
			if sz >= 8 && pos-4+sz <= len(b) {
				return b[pos+4 : pos-4+sz]
			}
		}
		off = pos + 4
	}
	return nil
}

func parseAVCC(b []byte) (sps, pps []byte) {
	if len(b) < 7 {
		return nil, nil
	}
	pos := 5
	numSPS := int(b[pos] & 0x1F)
	pos++
	for i := 0; i < numSPS && pos+2 <= len(b); i++ {
		n := int(binary.BigEndian.Uint16(b[pos : pos+2]))
		pos += 2
		if pos+n > len(b) {
			return sps, pps
		}
		if sps == nil && n > 0 {
			sps = append([]byte(nil), b[pos:pos+n]...)
		}
		pos += n
	}
	if pos >= len(b) {
		return sps, pps
	}
	numPPS := int(b[pos])
	pos++
	for i := 0; i < numPPS && pos+2 <= len(b); i++ {
		n := int(binary.BigEndian.Uint16(b[pos : pos+2]))
		pos += 2
		if pos+n > len(b) {
			return sps, pps
		}
		if pps == nil && n > 0 {
			pps = append([]byte(nil), b[pos:pos+n]...)
		}
		pos += n
	}
	return sps, pps
}

func parseHVCC(b []byte) (vps, sps, pps []byte) {
	if len(b) < 23 {
		return nil, nil, nil
	}
	numArr := int(b[22])
	pos := 23
	for i := 0; i < numArr && pos+3 <= len(b); i++ {
		nalType := b[pos] & 0x3F
		numNalus := int(binary.BigEndian.Uint16(b[pos+1 : pos+3]))
		pos += 3
		for j := 0; j < numNalus && pos+2 <= len(b); j++ {
			n := int(binary.BigEndian.Uint16(b[pos : pos+2]))
			pos += 2
			if pos+n > len(b) {
				return vps, sps, pps
			}
			nal := append([]byte(nil), b[pos:pos+n]...)
			switch nalType {
			case 32:
				if vps == nil {
					vps = nal
				}
			case 33:
				if sps == nil {
					sps = nal
				}
			case 34:
				if pps == nil {
					pps = nal
				}
			}
			pos += n
		}
	}
	return vps, sps, pps
}

// mdatFormat 表示同一 FFmpeg 进程产出的 mdat 封装格式（在首帧无歧义确定后锁存）。
type mdatFormat int

const (
	mdatFormatUnknown mdatFormat = iota
	mdatFormatAVCC
	mdatFormatAnnexB
)

func (e *ffmpegVideoEncoder) decodeMDAT(body []byte) []byte {
	e.psMu.Lock()
	fmtKind := e.mdatFmt
	e.psMu.Unlock()

	switch fmtKind {
	case mdatFormatAnnexB:
		if mdatStartsAnnexBAt(body) {
			return body
		}
		if out, ok := avccToAnnexBStrictFor(body, e.family); ok {
			return out
		}
		return nil
	case mdatFormatAVCC:
		if out, ok := avccToAnnexBStrict(body); ok {
			return out
		}
		if mdatStartsAnnexB(body) || looksLikeAnnexBFor(body, e.family) {
			return body
		}
		return nil
	}

	out, detected := mdatToAnnexBDetect(body, e.family)
	if detected != mdatFormatUnknown {
		e.psMu.Lock()
		if e.mdatFmt == mdatFormatUnknown {
			e.mdatFmt = detected
		}
		e.psMu.Unlock()
	}
	return out
}

// mdatToAnnexB 把 mdat 内容统一转成 Annex-B。
// fMP4 的 mdat 通常是 AVCC/HVCC 长度前缀，但部分硬件编码器（远端实测 ffmpeg 4.1.9 +
// hevc_vaapi/h264_vaapi，movflags=frag_every_frame）直接写 Annex-B 起始码。此时按长度
// 前缀解析会把 00 00 00 01 当成「长度 1」，只留一个 AUD 字节，参数集与 IDR 全丢，
// 表现为每帧 5 字节、永不关键帧、前端黑屏。
//
// 判定顺序：
//  1. 以 4 字节起始码 (00 00 00 01) 开头 → 按 Annex-B 原样返回。
//  2. 严格按 AVCC/HVCC 长度前缀解析，且每个拆出的 NAL 首字节满足目标编码族的合法头校验
//     → 展开返回。这样 256..511B 合法单 NAL 帧（长度前缀为 00 00 01 xx）不会被误判为
//     3 字节 Annex-B 透传；同时「00 00 01 41 + 321×00 + 00 00 00 01 0A」这类真 Annex-B
//     因拆出的首字节为 0x00（非合法 NAL 头）不会误命中 AVCC。
//  3. 以 3 字节起始码开头且形状像合法 Annex-B → 原样返回。
//  4. 最后兜底纯长度消费的 avccToAnnexBStrict（兼容少见非标准 NAL 类型），否则返回 nil。
func mdatToAnnexB(mdat []byte) []byte {
	out, _ := mdatToAnnexBDetect(mdat, "")
	return out
}

func mdatToAnnexBDetect(mdat []byte, family string) ([]byte, mdatFormat) {
	if mdatStartsAnnexB(mdat) {
		return mdat, mdatFormatAnnexB
	}
	if out, ok := avccToAnnexBStrictFor(mdat, family); ok {
		return out, mdatFormatAVCC
	}
	if looksLikeAnnexBFor(mdat, family) {
		return mdat, mdatFormatAnnexB
	}
	if out, ok := avccToAnnexBStrict(mdat); ok {
		return out, mdatFormatAVCC
	}
	return nil, mdatFormatUnknown
}

// mdatStartsAnnexB 判断 mdat 是否以 4 字节 Annex-B 起始码开头。
func mdatStartsAnnexB(mdat []byte) bool {
	return len(mdat) >= 4 && mdat[0] == 0 && mdat[1] == 0 && mdat[2] == 0 && mdat[3] == 1
}

// avccToAnnexBStrictFor 在严格消费整段 mdat 的基础上，要求拆出的每个 NAL 都具有合法
// H.264/H.265 NAL 头，防止把 3 字节 Annex-B 起始码误读成长度前缀。
func avccToAnnexBStrictFor(mdat []byte, family string) ([]byte, bool) {
	out := make([]byte, 0, len(mdat)+16)
	pos := 0
	nals := 0
	for pos+4 <= len(mdat) {
		n := int(binary.BigEndian.Uint32(mdat[pos : pos+4]))
		pos += 4
		if n < 1 || n > len(mdat)-pos {
			return nil, false
		}
		nal := mdat[pos : pos+n]
		if !plausibleNALHeaderFor(nal, family) {
			return nil, false
		}
		out = append(out, 0, 0, 0, 1)
		out = append(out, nal...)
		pos += n
		nals++
	}
	if pos != len(mdat) || nals == 0 {
		return nil, false
	}
	return out, true
}

// avccToAnnexBStrict 按 AVCC 长度前缀解析，只有整段恰好消费完、每个长度都 ≥1 字节
// 且确实落在 mdat 内才算成功。
func avccToAnnexBStrict(mdat []byte) ([]byte, bool) {
	if len(mdat) == 0 {
		return nil, false
	}
	out := make([]byte, 0, len(mdat)+16)
	pos := 0
	for pos+4 <= len(mdat) {
		n := int(binary.BigEndian.Uint32(mdat[pos : pos+4]))
		pos += 4
		if n < 1 || n > len(mdat)-pos {
			return nil, false
		}
		out = append(out, 0, 0, 0, 1)
		out = append(out, mdat[pos:pos+n]...)
		pos += n
	}
	if pos != len(mdat) {
		return nil, false
	}
	return out, true
}

// looksLikeAnnexB 判断一段 mdat 是否真是 Annex-B（用于 3 字节起始码开头的帧）。
func looksLikeAnnexB(mdat []byte) bool {
	return looksLikeAnnexBFor(mdat, "")
}

func looksLikeAnnexBFor(mdat []byte, family string) bool {
	if !mdatStartsAnnexBAt(mdat) {
		return false
	}
	nals := splitAnnexBNALs(mdat)
	if len(nals) == 0 {
		return false
	}
	for _, n := range nals {
		if len(n) == 0 || !plausibleNALHeaderFor(n, family) {
			return false
		}
	}
	return true
}

// mdatStartsAnnexBAt 判断是否以 3 字节或 4 字节 Annex-B 起始码开头。
func mdatStartsAnnexBAt(b []byte) bool {
	if len(b) >= 4 && b[0] == 0 && b[1] == 0 && b[2] == 0 && b[3] == 1 {
		return true
	}
	return len(b) >= 3 && b[0] == 0 && b[1] == 0 && b[2] == 1
}

// plausibleNALHeader 判断 NAL 首字节是否满足标准 H.264/H.265 语法约束：
//   - forbidden_zero_bit（bit7）必须为 0；
//   - H.264：nal_unit_type ∈ [1..12]；
//   - H.265：nal_unit_type ∈ [0..40] 且第 2 字节 nuh_temporal_id_plus1 != 0（至少 2 字节）。
func plausibleNALHeader(nal []byte) bool {
	return plausibleNALHeaderFor(nal, "")
}

func plausibleNALHeaderFor(nal []byte, family string) bool {
	if len(nal) == 0 {
		return false
	}
	b := nal[0]
	if b&0x80 != 0 {
		return false
	}
	if family != "h265" {
		if t := b & 0x1f; t >= 1 && t <= 12 {
			return true
		}
	}
	if family != "h264" {
		if len(nal) >= 2 && (nal[1]&0x07) != 0 {
			if t := (b >> 1) & 0x3f; t <= 40 {
				return true
			}
		}
	}
	return false
}

func (e *ffmpegVideoEncoder) Name() string { return e.name }

// PipelineDepth 返回 FFmpeg 编码管线内部缓冲的帧数（至少 2），供推流循环在画面刚静止时
// 补喂同帧把最新画面（如刚打的字、刚停下的窗口）立即冲出管线。
func (e *ffmpegVideoEncoder) PipelineDepth() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.pipeDepth > 0 {
		return e.pipeDepth
	}
	return 2
}

func writeRGBATo(w io.Writer, rgba *image.RGBA, width, height int) error {
	if rgba.Stride == width*4 {
		_, err := w.Write(rgba.Pix[:width*height*4])
		return err
	}
	rowBytes := width * 4
	for y := 0; y < height; y++ {
		off := y * rgba.Stride
		if _, err := w.Write(rgba.Pix[off : off+rowBytes]); err != nil {
			return err
		}
	}
	return nil
}

func (e *ffmpegVideoEncoder) Encode(rgba *image.RGBA, _ bool) ([]byte, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.procMu.Lock()
	stdin := e.stdin
	frameCh := e.frameCh
	errCh := e.errCh
	closeCh := e.closeCh
	closed := e.closed
	e.procMu.Unlock()
	if closed || stdin == nil {
		return nil, false, errors.New("encoder closed")
	}
	b := rgba.Bounds()
	if b.Dx() != e.w || b.Dy() != e.h {
		return nil, false, fmt.Errorf("frame size %dx%d != encoder %dx%d", b.Dx(), b.Dy(), e.w, e.h)
	}
	if err := writeRGBATo(stdin, rgba, e.w, e.h); err != nil {
		return nil, false, err
	}
	// FFmpeg rawvideo(1) + fMP4 muxer(1) 管线至少有 2 帧启动缓冲，部分硬件编码器
	// 还会额外缓冲 1~3 帧。首帧先多喂 2 次同帧；若短暂等待后仍未吐出首帧 mdat，
	// 再按需补喂最多 4 次，既不让深管线硬编死等超时，也不给浅管线编码器增加额外延迟。
	firstFrame := false
	if !e.primed {
		e.primed = true
		firstFrame = true
		for i := 0; i < 2; i++ {
			if err := writeRGBATo(stdin, rgba, e.w, e.h); err != nil {
				return nil, false, err
			}
		}
	}
	timeout := 1500 * time.Millisecond
	if firstFrame {
		timeout = 3500 * time.Millisecond
		// 硬件编码器首次初始化（驱动/设备上下文）明显更慢，实测 QSV 约 2.8s，给足余量
		if e.name != "libx264" && e.name != "libx265" {
			timeout = 6000 * time.Millisecond
		}
	}
	var (
		frame []byte
		ok    bool
	)
	if firstFrame {
		deadline := time.NewTimer(timeout)
		defer deadline.Stop()
		// 硬件编码器首次初始化（驱动/GPU 上下文）耗时明显更长（如 QSV 1~2.8s），前 1200ms 属于
		// 驱动冷启动而非深管线缓冲；若每 250ms 盲目补喂 4 帧，驱动就绪瞬间会把 pipeDepth 误判
		// 到 6 帧，整条流永久多出 100~200ms 固定延迟。硬编给 1200ms 冷启动静默期且上限降为 2。
		const maxExtraPrime = 2
		extraFed := 0
		firstStep := 250 * time.Millisecond
		if e.name != "libx264" && e.name != "libx265" {
			firstStep = 1200 * time.Millisecond
		}
		step := time.NewTimer(firstStep)
		defer step.Stop()
	primeWait:
		for {
			select {
			case frame, ok = <-frameCh:
				if !ok {
					return nil, false, io.EOF
				}
				e.pipeDepth = 2 + extraFed
				break primeWait
			case err := <-errCh:
				return nil, false, err
			case <-closeCh:
				return nil, false, errors.New("encoder closed")
			case <-deadline.C:
				return nil, false, fmt.Errorf("%s encode timeout", e.family)
			case <-step.C:
				if extraFed < maxExtraPrime {
					extraFed++
					if err := writeRGBATo(stdin, rgba, e.w, e.h); err != nil {
						return nil, false, err
					}
					step.Reset(300 * time.Millisecond)
				}
			}
		}
	} else {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case frame, ok = <-frameCh:
			if !ok {
				return nil, false, io.EOF
			}
		case err := <-errCh:
			return nil, false, err
		case <-closeCh:
			return nil, false, errors.New("encoder closed")
		case <-timer.C:
			return nil, false, fmt.Errorf("%s encode timeout", e.family)
		}
	}
	{
		e.psMu.Lock()
		vps, sps, pps := e.cachedVPS, e.cachedSPS, e.cachedPPS
		e.psMu.Unlock()
		if e.family == "h265" {
			if nv, ns, np := extractHEVCParamSets(frame); len(nv) > 0 && len(ns) > 0 && len(np) > 0 {
				vps, sps, pps = nv, ns, np
				e.psMu.Lock()
				e.cachedVPS, e.cachedSPS, e.cachedPPS = nv, ns, np
				e.psMu.Unlock()
			}
			isKey := hevcHasIDR(frame)
			if isKey {
				frame = ensureHEVCParamSetsBeforeIDR(frame, vps, sps, pps)
			}
			return frame, isKey, nil
		}
		if ns, np := extractSPSPPS(frame); len(ns) > 0 && len(np) > 0 {
			sps, pps = ns, np
			e.psMu.Lock()
			e.cachedSPS, e.cachedPPS = ns, np
			e.psMu.Unlock()
		}
		isKey := annexBHasIDR(frame)
		if isKey {
			frame = ensureSPSPPSBeforeIDR(frame, sps, pps)
		}
		return frame, isKey, nil
	}
}

func (e *ffmpegVideoEncoder) Reconfigure(w, h, bitrateBps, fps int) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	w &^= 1
	h &^= 1
	if w < 16 || h < 16 {
		return fmt.Errorf("invalid video dimensions %dx%d", w, h)
	}
	e.closeLocked()
	e.procMu.Lock()
	if e.interrupted {
		e.procMu.Unlock()
		return errors.New("encoder closed")
	}
	e.closed = false
	e.procMu.Unlock()
	e.w, e.h, e.bitrateBps, e.fps = w, h, clampBitrate(bitrateBps), fps
	e.primed = false
	e.pipeDepth = 0
	e.psMu.Lock()
	e.cachedVPS, e.cachedSPS, e.cachedPPS = nil, nil, nil
	e.psMu.Unlock()
	bin, _ := probeFFmpegEncoders()
	if bin == "" {
		return errNoVideoEncoder
	}
	return e.start(bin)
}

// Interrupt 可与正在阻塞于写管道或等待输出的 Encode 并发调用：
// 仅拿短锁 procMu 立即标记永久中断、关闭 closeCh，并先 Kill 子进程再关 stdin（Windows 匿名管道下更快打断阻塞写）。
func (e *ffmpegVideoEncoder) Interrupt() {
	e.procMu.Lock()
	e.interrupted = true
	e.closed = true
	if e.closeCh != nil {
		close(e.closeCh)
		e.closeCh = nil
	}
	stdin := e.stdin
	e.stdin = nil
	var proc *os.Process
	if e.cmd != nil {
		proc = e.cmd.Process
	}
	e.procMu.Unlock()
	if proc != nil {
		_ = proc.Kill()
	}
	if stdin != nil {
		_ = stdin.Close()
	}
}

func (e *ffmpegVideoEncoder) Close() {
	e.Interrupt()
	e.mu.Lock()
	defer e.mu.Unlock()
	e.closeLocked()
}

func (e *ffmpegVideoEncoder) closeLocked() {
	e.procMu.Lock()
	e.closed = true
	if e.closeCh != nil {
		close(e.closeCh)
		e.closeCh = nil
	}
	stdin := e.stdin
	e.stdin = nil
	cmd := e.cmd
	e.cmd = nil
	readDone := e.readDone
	e.readDone = nil
	e.procMu.Unlock()
	if stdin != nil {
		_ = stdin.Close()
	}
	if cmd != nil {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		// 遵守 os/exec 契约：先等 StdoutPipe 读协程退出再 Wait，避免并发关闭管道引发竞态。
		if readDone != nil {
			select {
			case <-readDone:
			case <-time.After(2 * time.Second):
			}
		}
		_ = cmd.Wait()
	}
}
