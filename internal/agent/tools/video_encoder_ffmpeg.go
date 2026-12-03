package tools

import (
	"bufio"
	"bytes"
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
// - 若系统未安装 ffmpeg 或设置 REMOTE_DESKTOP_VIDEO_ENCODER=off，立即返回 errNoVideoEncoder，
//   由 desktop_stream 无感保持纯 Go JPEG/Delta 基线（若开启 REMOTE_DESKTOP_FFMPEG_AUTO_DOWNLOAD=1
//   则在后台异步下载缓存，不阻塞当前推流）。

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
	cachedVPS  []byte
	cachedSPS  []byte
	cachedPPS  []byte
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
		// 若 override 显式指定了 H.264 编码器，则跳过 H.265 让上层继续选 H.264
		if strings.HasPrefix(ov, "h264") || ov == "x264" || ov == "libx264" {
			return ""
		}
		var order []string
		switch runtime.GOOS {
		case "windows":
			order = []string{"hevc_mf", "libx265"}
		case "darwin":
			order = []string{"hevc_videotoolbox", "libx265"}
		case "linux":
			if runtime.GOARCH == "arm64" {
				order = []string{"hevc_vaapi", "libx265"}
			} else {
				order = []string{"libx265", "hevc_vaapi"}
			}
		default:
			order = []string{"libx265"}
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
		order = []string{"h264_mf", "libx264"}
	case "darwin":
		order = []string{"h264_videotoolbox", "libx264"}
	case "linux":
		if runtime.GOARCH == "arm64" {
			order = []string{"h264_vaapi", "libx264"}
		} else {
			order = []string{"libx264", "h264_vaapi"}
		}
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
		"-f", "rawvideo",
		"-pix_fmt", "rgba",
		"-s", fmt.Sprintf("%dx%d", e.w, e.h),
		"-r", strconv.Itoa(e.fps),
		"-i", "pipe:0",
		"-an",
		"-c:v", e.name,
		"-pix_fmt", "yuv420p",
		"-b:v", strconv.Itoa(e.bitrateBps),
		"-g", strconv.Itoa(e.fps * 2),
		"-bf", "0",
	}
	if e.family == "h265" {
		if e.name == "libx265" {
			args = append(args, "-preset", "ultrafast", "-tune", "zerolatency",
				"-x265-params", "aud=1:repeat-headers=1:bframes=0:log-level=error")
		} else {
			args = append(args, "-bsf:v", "hevc_metadata=aud=insert")
		}
		args = append(args, "-f", "hevc", "pipe:1")
	} else {
		if e.name == "libx264" {
			args = append(args, "-preset", "ultrafast", "-tune", "zerolatency",
				"-profile:v", "baseline", "-x264-params", "aud=1:repeat-headers=1")
		} else {
			args = append(args, "-bsf:v", "h264_metadata=aud=insert")
		}
		args = append(args, "-f", "h264", "pipe:1")
	}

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
	go e.readLoop(stdout)
	return nil
}

func (e *ffmpegVideoEncoder) readLoop(r io.Reader) {
	br := bufio.NewReaderSize(r, 64*1024)
	var acc []byte
	buf := make([]byte, 32*1024)
	isHEVC := e.family == "h265"
	flush := func(frame []byte) {
		if len(frame) == 0 {
			return
		}
		cp := append([]byte(nil), frame...)
		select {
		case e.frameCh <- cp:
		default:
			select {
			case <-e.frameCh:
			default:
			}
			select {
			case e.frameCh <- cp:
			default:
			}
		}
	}
	for {
		n, err := br.Read(buf)
		if n > 0 {
			acc = append(acc, buf[:n]...)
			for {
				idx := findNextAUDBoundary(acc, isHEVC)
				if idx <= 0 {
					break
				}
				flush(acc[:idx])
				acc = append(acc[:0], acc[idx:]...)
			}
		}
		if err != nil {
			if len(acc) > 0 {
				flush(acc)
			}
			e.errCh <- err
			close(e.frameCh)
			return
		}
	}
}

// findNextAUDBoundary 查找跳过开头后的下一个 AUD 偏移（H.264 NAL=9，HEVC NAL=35）。
func findNextAUDBoundary(b []byte, isHEVC bool) int {
	matchAUD := func(hdr byte) bool {
		if isHEVC {
			return ((hdr >> 1) & 0x3F) == 35
		}
		return (hdr & 0x1F) == 9
	}
	for i := 4; i+4 < len(b); i++ {
		if b[i] == 0 && b[i+1] == 0 {
			if b[i+2] == 0 && b[i+3] == 1 && matchAUD(b[i+4]) {
				return i
			}
			if b[i+2] == 1 && matchAUD(b[i+3]) {
				return i
			}
		}
	}
	return -1
}

func (e *ffmpegVideoEncoder) Name() string { return e.name }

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
	if rgba.Stride == e.w*4 {
		if _, err := e.stdin.Write(rgba.Pix[:e.w*e.h*4]); err != nil {
			return nil, false, err
		}
	} else {
		rowBytes := e.w * 4
		for y := 0; y < e.h; y++ {
			off := y * rgba.Stride
			if _, err := e.stdin.Write(rgba.Pix[off : off+rowBytes]); err != nil {
				return nil, false, err
			}
		}
	}
	timer := time.NewTimer(500 * time.Millisecond)
	defer timer.Stop()
	select {
	case frame, ok := <-e.frameCh:
		if !ok {
			return nil, false, io.EOF
		}
		if e.family == "h265" {
			if vps, sps, pps := extractHEVCParamSets(frame); len(vps) > 0 && len(sps) > 0 && len(pps) > 0 {
				e.cachedVPS, e.cachedSPS, e.cachedPPS = vps, sps, pps
			}
			isKey := hevcHasIDR(frame)
			if isKey {
				frame = ensureHEVCParamSetsBeforeIDR(frame, e.cachedVPS, e.cachedSPS, e.cachedPPS)
			}
			return frame, isKey, nil
		}
		if sps, pps := extractSPSPPS(frame); len(sps) > 0 && len(pps) > 0 {
			e.cachedSPS, e.cachedPPS = sps, pps
		}
		isKey := annexBHasIDR(frame)
		if isKey {
			frame = ensureSPSPPSBeforeIDR(frame, e.cachedSPS, e.cachedPPS)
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
