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

// 可选系统 H.264 编码器探针（基于本机 PATH 中的 ffmpeg，零 cgo 与零硬依赖）：
// - 若系统未安装 ffmpeg 或设置 REMOTE_DESKTOP_VIDEO_ENCODER=off，立即返回 errNoVideoEncoder，
//   由 desktop_stream 无感保持纯 Go JPEG/Delta 基线。
// - 若存在可用编码器，按平台优先级探测硬件编码器（Windows h264_mf / macOS h264_videotoolbox /
//   Linux h264_vaapi）与超低延迟软编 libx264，并支持通过 REMOTE_DESKTOP_VIDEO_ENCODER 指定。

type ffmpegH264Encoder struct {
	mu         sync.Mutex
	name       string
	w, h       int
	bitrateBps int
	fps        int
	cmd        *exec.Cmd
	stdin      io.WriteCloser
	frameCh    chan []byte
	errCh      chan error
	cachedSPS  []byte
	cachedPPS  []byte
	closed     bool
}

var (
	ffmpegProbeOnce sync.Once
	ffmpegPath      string
	ffmpegEncoders  map[string]bool
)

func probeFFmpegEncoders() (string, map[string]bool) {
	ffmpegProbeOnce.Do(func() {
		p, err := exec.LookPath("ffmpeg")
		if err != nil {
			return
		}
		out, err := exec.Command(p, "-hide_banner", "-encoders").CombinedOutput()
		if err != nil {
			return
		}
		ffmpegPath = p
		ffmpegEncoders = map[string]bool{}
		for _, cand := range []string{"h264_mf", "h264_nvenc", "h264_qsv", "h264_amf", "h264_videotoolbox", "h264_vaapi", "libx264"} {
			if bytes.Contains(out, []byte(cand)) {
				ffmpegEncoders[cand] = true
			}
		}
	})
	return ffmpegPath, ffmpegEncoders
}

func selectH264CodecName(override string, avail map[string]bool) string {
	switch strings.ToLower(strings.TrimSpace(override)) {
	case "off", "0", "false", "none":
		return ""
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
	}
	// 默认按平台优先：兼顾低延迟与硬件加速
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

// newSystemH264Encoder 探测并启动系统 H.264 编码器；不可用时返回 errNoVideoEncoder。
func newSystemH264Encoder(w, h, bitrateBps, fps int) (VideoEncoder, error) {
	// H.264 yuv420p 要求偶数宽高
	w &^= 1
	h &^= 1
	if w < 16 || h < 16 {
		return nil, fmt.Errorf("invalid h264 dimensions %dx%d", w, h)
	}
	override := os.Getenv("REMOTE_DESKTOP_VIDEO_ENCODER")
	if strings.EqualFold(strings.TrimSpace(override), "off") {
		return nil, errNoVideoEncoder
	}
	bin, avail := probeFFmpegEncoders()
	if bin == "" || len(avail) == 0 {
		return nil, errNoVideoEncoder
	}
	codec := selectH264CodecName(override, avail)
	if codec == "" {
		return nil, errNoVideoEncoder
	}
	enc := &ffmpegH264Encoder{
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

func (e *ffmpegH264Encoder) start(bin string) error {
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
	if e.name == "libx264" {
		args = append(args, "-preset", "ultrafast", "-tune", "zerolatency", "-profile:v", "baseline", "-x264-params", "aud=1:repeat-headers=1")
	} else {
		args = append(args, "-bsf:v", "h264_metadata=aud=insert")
	}
	args = append(args, "-f", "h264", "pipe:1")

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

// readLoop 按 AUD (NAL type 9) 或新的 VCL 边界切分 stdout 的 Annex-B 码流为单帧。
func (e *ffmpegH264Encoder) readLoop(r io.Reader) {
	br := bufio.NewReaderSize(r, 64*1024)
	var acc []byte
	buf := make([]byte, 32*1024)
	flush := func(frame []byte) {
		if len(frame) == 0 {
			return
		}
		cp := append([]byte(nil), frame...)
		select {
		case e.frameCh <- cp:
		default:
			// 丢弃旧帧防止阻塞读取器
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
			// 查找第二个 AUD (00 00 00 01 09) 作为帧切分边界
			for {
				idx := findNextAUDBoundary(acc)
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

// findNextAUDBoundary 查找跳过开头后的下一个 AUD (00 00 00 01 09 或 00 00 01 09) 偏移。
func findNextAUDBoundary(b []byte) int {
	for i := 4; i+4 < len(b); i++ {
		if b[i] == 0 && b[i+1] == 0 {
			if b[i+2] == 0 && b[i+3] == 1 && (b[i+4]&0x1F) == 9 {
				return i
			}
			if b[i+2] == 1 && (b[i+3]&0x1F) == 9 {
				return i
			}
		}
	}
	return -1
}

func (e *ffmpegH264Encoder) Name() string { return e.name }

func (e *ffmpegH264Encoder) Encode(rgba *image.RGBA, _ bool) ([]byte, bool, error) {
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
		return nil, false, errors.New("h264 encode timeout")
	}
}

func (e *ffmpegH264Encoder) Reconfigure(w, h, bitrateBps, fps int) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	w &^= 1
	h &^= 1
	if w < 16 || h < 16 {
		return fmt.Errorf("invalid h264 dimensions %dx%d", w, h)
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

func (e *ffmpegH264Encoder) Close() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.closeLocked()
}

func (e *ffmpegH264Encoder) closeLocked() {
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
