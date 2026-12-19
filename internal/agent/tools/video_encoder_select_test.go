package tools

import (
	"strings"
	"testing"
)

func alwaysUsable(string) bool { return true }

func TestAutoEncoderOrderByPlatform(t *testing.T) {
	cases := []struct {
		family, goos string
		want         []string
	}{
		{"h265", "windows", []string{"hevc_nvenc", "hevc_qsv", "hevc_amf", "hevc_mf"}},
		{"h265", "linux", []string{"hevc_nvenc", "hevc_qsv", "hevc_vaapi", "hevc_v4l2m2m"}},
		{"h265", "darwin", []string{"hevc_videotoolbox"}},
		// 硬件优先、软编兜底；MF 放最后（部分机器上探针能过但 1080p 编码超时）
		{"h264", "windows", []string{"h264_nvenc", "h264_qsv", "h264_amf", "libx264", "h264_mf"}},
		{"h264", "linux", []string{"h264_nvenc", "h264_qsv", "h264_vaapi", "libx264"}},
		{"h264", "darwin", []string{"h264_videotoolbox", "libx264"}},
	}
	for _, c := range cases {
		got := autoEncoderOrder(c.family, c.goos)
		if strings.Join(got, ",") != strings.Join(c.want, ",") {
			t.Errorf("%s/%s 顺序=%v，期望 %v", c.family, c.goos, got, c.want)
		}
	}
}

func TestSelectVideoCodecHonorsRuntimeProbe(t *testing.T) {
	avail := map[string]bool{"hevc_nvenc": true, "hevc_qsv": true, "hevc_mf": true, "libx264": true, "libx265": true}

	// 探针失败的后端必须跳过：nvenc 不可用时应落到 qsv，而不是停在列表里的第一个
	skipNVENC := func(n string) bool { return n != "hevc_nvenc" }
	if got := selectVideoCodecNameFor("h265", "", avail, skipNVENC, "windows"); got != "hevc_qsv" {
		t.Fatalf("nvenc 探针失败应选 qsv，实际 %q", got)
	}
	// 全部探针失败 → 空，由上层回落 H.264/JPEG
	if got := selectVideoCodecNameFor("h265", "", avail, func(string) bool { return false }, "windows"); got != "" {
		t.Fatalf("全部不可用应返回空，实际 %q", got)
	}
	// 显式指定但探针失败 → 空，不硬上
	if got := selectVideoCodecNameFor("h265", "mf", avail, func(n string) bool { return n != "hevc_mf" }, "windows"); got != "" {
		t.Fatalf("显式指定不可用编码器应返回空，实际 %q", got)
	}
	// 显式指定且可用 → 命中
	if got := selectVideoCodecNameFor("h265", "mf", avail, alwaysUsable, "windows"); got != "hevc_mf" {
		t.Fatalf("显式 hevc_mf 应命中，实际 %q", got)
	}
	// Linux 顺序：qsv 优先于 vaapi
	linuxAvail := map[string]bool{"hevc_qsv": true, "hevc_vaapi": true}
	if got := selectVideoCodecNameFor("h265", "", linuxAvail, alwaysUsable, "linux"); got != "hevc_qsv" {
		t.Fatalf("linux 应优先 qsv，实际 %q", got)
	}
	if got := selectVideoCodecNameFor("h265", "", map[string]bool{"hevc_vaapi": true}, alwaysUsable, "linux"); got != "hevc_vaapi" {
		t.Fatalf("linux 无 qsv 时应选 vaapi，实际 %q", got)
	}
}

func TestVideoBitrateForFamily(t *testing.T) {
	// HEVC 0.65 系数；H.264 不变
	cases := []struct{ in, hevc int }{
		{16_000_000, 10_400_000},
		{10_000_000, 6_500_000},
		{6_000_000, 3_900_000},
		{3_500_000, 2_275_000},
	}
	for _, c := range cases {
		if got := videoBitrateForFamily(c.in, "h265"); got != c.hevc {
			t.Errorf("h265 %d → %d，期望 %d", c.in, got, c.hevc)
		}
		if got := videoBitrateForFamily(c.in, "h264"); got != c.in {
			t.Errorf("h264 %d → %d，期望不变", c.in, got)
		}
	}
}

func TestEncoderArgsCarryHardwareTuning(t *testing.T) {
	vaapi := strings.Join(encoderSmokeArgs("hevc_vaapi"), " ")
	if !strings.Contains(vaapi, "-vaapi_device") || !strings.Contains(vaapi, "format=nv12,hwupload") {
		t.Fatalf("VAAPI 试编参数缺少设备或 hwupload: %s", vaapi)
	}
	qsv := strings.Join(encoderSmokeArgs("hevc_qsv"), " ")
	if !strings.Contains(qsv, "-look_ahead 0") {
		t.Fatalf("QSV 试编缺少低延迟参数: %s", qsv)
	}
	nv := strings.Join(encoderSmokeArgs("hevc_nvenc"), " ")
	if !strings.Contains(nv, "-tune ull") || !strings.Contains(nv, "-zerolatency 1") || !strings.Contains(nv, "-delay 0") {
		t.Fatalf("NVENC 试编缺少低延迟参数: %s", nv)
	}
}
