package tools

import (
	"bufio"
	"bytes"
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
	mu         sync.Mutex
	family     string // "h265" | "h264"
	name       string
	w, h       int
	bitrateBps int
	fps        int
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	frameCh    chan []byte
	errCh      chan error
	psMu       sync.Mutex
	cachedVPS  []byte
	cachedSPS  []byte
	cachedPPS  []byte
	primed     bool
	closed     bool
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

func selectVideoCodecName(family, override string, avail map[string]bool) string {
	ov := strings.ToLower(strings.TrimSpace(override))
	switch ov {
	case "off", "0", "false", "none":
		return ""
	}
	if family == "h265" || family == "hevc" {
		switch ov {
		case "x265", "libx265":
			if avail["libx265"] {
				return "libx265"
			}
			return ""
		case "hevc_mf":
			if avail["hevc_mf"] {
				return "hevc_mf"
			}
			return ""
		case "hevc_videotoolbox":
			if avail["hevc_videotoolbox"] {
				return "hevc_videotoolbox"
			}
			return ""
		case "hevc_vaapi":
			if avail["hevc_vaapi"] {
				return "hevc_vaapi"
			}
			return ""
		case "hevc_nvenc":
			if avail["hevc_nvenc"] {
				return "hevc_nvenc"
			}
			return ""
		}
		if strings.HasPrefix(ov, "h264") || ov == "x264" || ov == "libx264" {
			return ""
		}
		// 自动选择时仅在存在硬件 HEVC 编码器时优先 H.265；软编 libx265 耗时是 libx264 的 5~7 倍，
		// 仅在用户显式指定 REMOTE_DESKTOP_VIDEO_ENCODER=libx265 时启用，默认让位给高帧率 libx264。
		var order []string
		switch runtime.GOOS {
		case "darwin":
			order = []string{"hevc_videotoolbox"}
		}
		for _, c := range order {
			if avail[c] {
				return c
			}
		}
		return ""
	}

	// H.264 家族
	switch ov {
	case "x264", "libx264":
		if avail["libx264"] {
			return "libx264"
		}
		return ""
	case "mf", "h264_mf":
		if avail["h264_mf"] {
			return "h264_mf"
		}
		return ""
	case "vt", "videotoolbox", "h264_videotoolbox":
		if avail["h264_videotoolbox"] {
			return "h264_videotoolbox"
		}
		return ""
	case "vaapi", "h264_vaapi":
		if avail["h264_vaapi"] {
			return "h264_vaapi"
		}
		return ""
	case "h264_nvenc":
		if avail["h264_nvenc"] {
			return "h264_nvenc"
		}
		return ""
	}
	var order []string
	switch runtime.GOOS {
	case "windows":
		order = []string{"libx264", "h264_mf"}
	case "darwin":
		order = []string{"h264_videotoolbox", "libx264"}
	default:
		order = []string{"libx264"}
	}
	for _, c := range order {
		if avail[c] {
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
	codec := selectVideoCodecName(fam, override, avail)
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

func (e *ffmpegVideoEncoder) start(bin string) error {
	args := []string{
		"-hide_banner", "-loglevel", "error",
		"-fflags", "nobuffer",
		"-flags", "low_delay",
		"-probesize", "32",
		"-analyzeduration", "0",
		"-f", "rawvideo",
		"-pix_fmt", "rgba",
		"-s", fmt.Sprintf("%dx%d", e.w, e.h),
		"-r", strconv.Itoa(e.fps),
		"-i", "pipe:0",
		"-an",
		"-vsync", "0",
		"-c:v", e.name,
		"-pix_fmt", "yuv420p",
		"-b:v", strconv.Itoa(e.bitrateBps),
		"-g", strconv.Itoa(e.fps * 2),
		"-bf", "0",
	}
	if e.family == "h265" {
		if e.name == "libx265" {
			args = append(args, "-preset", "ultrafast", "-tune", "zerolatency",
				"-x265-params", "frame-threads=1:bframes=0:log-level=error")
		}
		args = append(args, "-tag:v", "hvc1")
	} else if e.name == "libx264" {
		args = append(args,
			"-preset", "ultrafast",
			"-tune", "zerolatency",
			"-threads", "0",
			"-maxrate", strconv.Itoa(e.bitrateBps),
			"-bufsize", strconv.Itoa(e.bitrateBps/2),
			"-profile:v", "baseline",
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
	e.cmd = cmd
	e.stdin = stdin
	e.frameCh = make(chan []byte, 4)
	e.errCh = make(chan error, 1)
	go e.readMP4Boxes(stdout)
	return nil
}

// readMP4Boxes 按 ISO-BMFF 4 字节大端长度精确逐 box 读取，将 moov 中的参数集与每个 mdat 帧转为 Annex-B。
func (e *ffmpegVideoEncoder) readMP4Boxes(r io.Reader) {
	br := bufio.NewReaderSize(r, 128*1024)
	var hdr [8]byte
	for {
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			e.errCh <- err
			close(e.frameCh)
			return
		}
		size := uint64(binary.BigEndian.Uint32(hdr[0:4]))
		boxType := string(hdr[4:8])
		headerLen := uint64(8)
		if size == 1 {
			var ext [8]byte
			if _, err := io.ReadFull(br, ext[:]); err != nil {
				e.errCh <- err
				close(e.frameCh)
				return
			}
			size = binary.BigEndian.Uint64(ext[:])
			headerLen = 16
		}
		if size < headerLen || size > 64<<20 {
			e.errCh <- fmt.Errorf("invalid mp4 box %q size=%d", boxType, size)
			close(e.frameCh)
			return
		}
		body := make([]byte, size-headerLen)
		if _, err := io.ReadFull(br, body); err != nil {
			e.errCh <- err
			close(e.frameCh)
			return
		}
		switch boxType {
		case "moov":
			e.parseMoovParamSets(body)
		case "mdat":
			annexB := avccToAnnexB(body)
			if len(annexB) == 0 {
				continue
			}
			select {
			case e.frameCh <- annexB:
			default:
				select {
				case <-e.frameCh:
				default:
				}
				select {
				case e.frameCh <- annexB:
				default:
				}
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

func avccToAnnexB(mdat []byte) []byte {
	out := make([]byte, 0, len(mdat)+16)
	pos := 0
	for pos+4 <= len(mdat) {
		n := int(binary.BigEndian.Uint32(mdat[pos : pos+4]))
		pos += 4
		if n <= 0 || pos+n > len(mdat) {
			break
		}
		out = append(out, 0, 0, 0, 1)
		out = append(out, mdat[pos:pos+n]...)
		pos += n
	}
	return out
}

func (e *ffmpegVideoEncoder) Name() string { return e.name }

func (e *ffmpegVideoEncoder) writeRGBA(rgba *image.RGBA) error {
	if rgba.Stride == e.w*4 {
		_, err := e.stdin.Write(rgba.Pix[:e.w*e.h*4])
		return err
	}
	rowBytes := e.w * 4
	for y := 0; y < e.h; y++ {
		off := y * rgba.Stride
		if _, err := e.stdin.Write(rgba.Pix[off : off+rowBytes]); err != nil {
			return err
		}
	}
	return nil
}

func (e *ffmpegVideoEncoder) Encode(rgba *image.RGBA, _ bool) ([]byte, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed || e.stdin == nil {
		return nil, false, errors.New("encoder closed")
	}
	b := rgba.Bounds()
	if b.Dx() != e.w || b.Dy() != e.h {
		return nil, false, fmt.Errorf("frame size %dx%d != encoder %dx%d", b.Dx(), b.Dy(), e.w, e.h)
	}
	if err := e.writeRGBA(rgba); err != nil {
		return nil, false, err
	}
	// FFmpeg rawvideo(1) + fMP4 muxer(1) 管线共有 2 帧启动缓冲：
	// 首帧多喂 2 次同帧以立即灌满管线并吐出 moov + 首帧 mdat，此后每写 1 帧立刻 1:1 吐出 1 帧。
	firstFrame := false
	if !e.primed {
		e.primed = true
		firstFrame = true
		for i := 0; i < 2; i++ {
			if err := e.writeRGBA(rgba); err != nil {
				return nil, false, err
			}
		}
	}
	timeout := 1500 * time.Millisecond
	if firstFrame {
		timeout = 3500 * time.Millisecond
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case frame, ok := <-e.frameCh:
		if !ok {
			return nil, false, io.EOF
		}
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
	case err := <-e.errCh:
		return nil, false, err
	case <-timer.C:
		return nil, false, fmt.Errorf("%s encode timeout", e.family)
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
	e.w, e.h, e.bitrateBps, e.fps = w, h, clampBitrate(bitrateBps), fps
	e.primed = false
	e.closed = false
	bin, _ := probeFFmpegEncoders()
	if bin == "" {
		return errNoVideoEncoder
	}
	return e.start(bin)
}

func (e *ffmpegVideoEncoder) Close() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.closeLocked()
}

func (e *ffmpegVideoEncoder) closeLocked() {
	e.closed = true
	if e.stdin != nil {
		_ = e.stdin.Close()
		e.stdin = nil
	}
	if e.cmd != nil && e.cmd.Process != nil {
		_ = e.cmd.Process.Kill()
		_ = e.cmd.Wait()
		e.cmd = nil
	}
}
