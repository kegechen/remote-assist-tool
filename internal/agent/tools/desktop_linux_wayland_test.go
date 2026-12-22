package tools

import (
	"context"
	"encoding/json"
	"image"
	"image/color"
	"os"
	"strings"
	"testing"
	"time"
)

func TestWaylandWireEncodeDecode(t *testing.T) {
	var payload []byte
	payload = wlAppendUint32(payload, 7)
	payload = wlAppendString(payload, "wl_shm")
	payload = wlAppendUint32(payload, 1)

	msg := wlEncodeMsg(2, 0, payload)
	if len(msg)%4 != 0 {
		t.Fatalf("Wayland 消息长度必须 4 字节对齐，实际 %d", len(msg))
	}
	objID, opcode, size, err := wlDecodeHeader(msg)
	if err != nil {
		t.Fatalf("wlDecodeHeader failed: %v", err)
	}
	if objID != 2 || opcode != 0 || int(size) != len(msg) {
		t.Fatalf("header mismatch: obj=%d op=%d size=%d len=%d", objID, opcode, size, len(msg))
	}
	body := msg[8:size]
	nameID, rest, ok := wlReadUint32(body)
	if !ok || nameID != 7 {
		t.Fatalf("nameID mismatch: %d ok=%v", nameID, ok)
	}
	iface, rest, ok := wlReadString(rest)
	if !ok || iface != "wl_shm" {
		t.Fatalf("iface mismatch: %q ok=%v", iface, ok)
	}
	ver, _, ok := wlReadUint32(rest)
	if !ok || ver != 1 {
		t.Fatalf("version mismatch: %d ok=%v", ver, ok)
	}
}

func TestWaylandShmConvertToRGBA(t *testing.T) {
	// 2x2 XRGB8888 (小端字节序 B, G, R, X)
	src := []byte{
		// row 0: (10,20,30), (40,50,60)
		30, 20, 10, 0, 60, 50, 40, 0,
		// row 1: (70,80,90), (100,110,120)
		90, 80, 70, 0, 120, 110, 100, 0,
	}
	dst := image.NewRGBA(image.Rect(0, 0, 2, 2))
	if err := wlShmConvertToRGBA(dst, src, 8, wlShmFormatXRGB8888, false); err != nil {
		t.Fatalf("normal convert failed: %v", err)
	}
	if c := dst.RGBAAt(0, 0); c != (color.RGBA{R: 10, G: 20, B: 30, A: 255}) {
		t.Fatalf("row0 col0 mismatch: %+v", c)
	}
	if c := dst.RGBAAt(1, 1); c != (color.RGBA{R: 100, G: 110, B: 120, A: 255}) {
		t.Fatalf("row1 col1 mismatch: %+v", c)
	}
	// Y-invert 翻转测试
	if err := wlShmConvertToRGBA(dst, src, 8, wlShmFormatXRGB8888, true); err != nil {
		t.Fatalf("y-invert convert failed: %v", err)
	}
	if c := dst.RGBAAt(0, 0); c != (color.RGBA{R: 70, G: 80, B: 90, A: 255}) {
		t.Fatalf("y-invert row0 col0 mismatch: %+v", c)
	}
	if c := dst.RGBAAt(1, 1); c != (color.RGBA{R: 40, G: 50, B: 60, A: 255}) {
		t.Fatalf("y-invert row1 col1 mismatch: %+v", c)
	}
}

func TestEvdevKeycodeAndUinputAbs(t *testing.T) {
	cases := []struct {
		key  string
		want uint16
	}{
		{"Enter", 28},
		{"enter", 28},
		{"Escape", 1},
		{"escape", 1},
		{"Space", 57},
		{"space", 57},
		{"Tab", 15},
		{"Meta", 125},
		{"Super", 125},
		{"os", 125},
		{"WinRight", 126},
		{"a", 30},
		{"A", 30},
		{"ArrowLeft", 105},
		{"arrowleft", 105},
		{"F5", 63},
		{"f5", 63},
	}
	for _, tc := range cases {
		got, ok := evdevKeycodeForKey(tc.key)
		if !ok || got != tc.want {
			t.Fatalf("evdevKeycodeForKey(%q) = (%d,%v), want (%d,true)", tc.key, got, ok, tc.want)
		}
	}
	if got := uinputAbsCoord(0, 0, 1920); got != 0 {
		t.Fatalf("min abs = %d, want 0", got)
	}
	if got := uinputAbsCoord(1919, 0, 1920); got != uinputAbsMax {
		t.Fatalf("max abs = %d, want %d", got, uinputAbsMax)
	}
}

func TestChooseLinuxBackendKind(t *testing.T) {
	if got := chooseLinuxBackendKind("wayland", "x11", ":0", true); got != "wayland" {
		t.Fatalf("显式覆盖 wayland 失败: %s", got)
	}
	if got := chooseLinuxBackendKind("x11", "wayland", "", true); got != "x11" {
		t.Fatalf("显式覆盖 x11 失败: %s", got)
	}
	if got := chooseLinuxBackendKind("", "wayland", ":0", true); got != "wayland" {
		t.Fatalf("wayland 会话有 socket 应选 wayland: %s", got)
	}
	if got := chooseLinuxBackendKind("", "wayland", ":0", false); got != "x11" {
		t.Fatalf("无 wayland socket 但有 DISPLAY 应回落 x11: %s", got)
	}
	if got := chooseLinuxBackendKind("", "x11", ":0", false); got != "x11" {
		t.Fatalf("x11 会话应选 x11: %s", got)
	}
}

func TestPickWaylandSocketName(t *testing.T) {
	if got := pickWaylandSocketName("wayland-1", []string{"wayland-0", "treeland.socket"}); got != "wayland-1" {
		t.Fatalf("显式 WAYLAND_DISPLAY 应优先: %s", got)
	}
	if got := pickWaylandSocketName("", []string{"bus", "treeland.socket", "pulse"}); got != "treeland.socket" {
		t.Fatalf("应自动发现 treeland.socket: %s", got)
	}
	if got := pickWaylandSocketName("", []string{"bus", "wayland-0", "treeland.socket"}); got != "wayland-0" {
		t.Fatalf("同时存在时应优先标准 wayland-0: %s", got)
	}
}

func TestWaylandBuildUnicodeKeymap(t *testing.T) {
	km := string(wlBuildUnicodeKeymap('中'))
	if !strings.Contains(km, "xkb_keymap") || !strings.Contains(km, "U4E2D") || km[len(km)-1] != 0 {
		t.Fatalf("生成的 XKB keymap 不符合预期: %q", km)
	}
	km2 := string(wlBuildUnicodeKeymap('！'))
	if !strings.Contains(km2, "UFF01") {
		t.Fatalf("全角符号 keymap 缺少 UFF01: %q", km2)
	}
}

func TestUinputWheelSteps(t *testing.T) {
	cases := []struct {
		delta int
		want  int32
	}{
		{0, 0},
		{1, -1},
		{120, -1},
		{240, -2},
		{-360, 3},
		{5000, -10},
		{-5000, 10},
	}
	for _, tc := range cases {
		if got := uinputWheelSteps(tc.delta); got != tc.want {
			t.Fatalf("uinputWheelSteps(%d) = %d, want %d", tc.delta, got, tc.want)
		}
	}
}

// TestWaylandLiveCapture 在真实 Linux Wayland 会话中验证抓屏与二进制推流（设置 RAT_LIVE_WAYLAND=1 运行）。
func TestWaylandLiveCapture(t *testing.T) {
	if os.Getenv("RAT_LIVE_WAYLAND") != "1" {
		t.Skip("set RAT_LIVE_WAYLAND=1 to run live Wayland capture test")
	}
	sc := NewScreenCapture(true)
	t0 := time.Now()
	raw, err := sc.Run(context.Background(), json.RawMessage(`{"max_width":1280,"quality":60}`), nil)
	if err != nil {
		t.Fatalf("live screen_capture failed: %v", err)
	}
	var res ScreenCaptureResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	t.Logf("live screen_capture OK: %dx%d (screen %dx%d, displays=%d, jpeg=%dB, proc=%dms, total=%v)",
		res.Width, res.Height, res.ScreenWidth, res.ScreenHeight, res.Displays, len(res.Data), res.ProcMS, time.Since(t0))

	// 验证二进制推流（协商 h264 -> jpeg）
	ds := NewDesktopStream(true)
	sink := newMemStreamSink()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go func() {
		_, _ = ds.Run(ctx, json.RawMessage(`{"max_width":1280,"quality":60,"max_fps":15,"codecs":["h264","jpeg"]}`), sink)
	}()
	select {
	case pkt := <-sink.ch:
		h, payload, err := DecodeDesktopFrame(pkt)
		if err != nil {
			t.Fatalf("decode stream frame failed: %v", err)
		}
		t.Logf("live desktop_stream first frame OK: codec=%d flags=%d %dx%d (screen %dx%d) payload=%dB proc=%dms",
			h.Codec, h.Flags, h.CanvasW, h.CanvasH, h.ScreenW, h.ScreenH, len(payload), h.ProcMS)
	case <-ctx.Done():
		t.Fatal("live desktop_stream timed out waiting for first frame")
	}
}
