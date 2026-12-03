package tools

import (
	"image"
	"testing"
)
type testNamedEnc struct{ name string }

func (e testNamedEnc) Name() string { return e.name }
func (e testNamedEnc) Encode(*image.RGBA, bool) ([]byte, bool, error) { return nil, false, nil }
func (e testNamedEnc) Reconfigure(int, int, int, int) error          { return nil }
func (e testNamedEnc) Close()                                        {}

func TestDesktopReservedPacksEncoderAndCapture(t *testing.T) {
	cases := map[string]uint8{
		"hevc_nvenc": encClassNVENC, "h264_nvenc": encClassNVENC,
		"hevc_qsv": encClassQSV,
		"hevc_amf": encClassAMF,
		"hevc_mf": encClassMediaFoundation,
		"hevc_videotoolbox": encClassVideoToolbox,
		"hevc_vaapi": encClassVAAPI,
		"hevc_v4l2m2m": encClassV4L2,
		"libx264": encClassSoftware, "libx265": encClassSoftware,
		"": encClassUnknown,
	}
	for name, want := range cases {
		if got := encoderClassID(name); got != want {
			t.Errorf("encoderClassID(%q)=%d，期望 %d", name, got, want)
		}
	}
	// 没有编码器时只有采集位；编码器位与采集位不能互相覆盖
	r := desktopReserved(nil)
	if got := uint8(r & 0x0f); got != encClassUnknown {
		t.Errorf("无编码器时编码位应为 0，实际 %d", got)
	}
	if got := uint8((r >> 4) & 0x0f); got != desktopCaptureClass() {
		t.Errorf("采集位=%d，期望 %d", got, desktopCaptureClass())
	}
	r = desktopReserved(testNamedEnc{name: "hevc_qsv"})
	if got := uint8(r & 0x0f); got != encClassQSV {
		t.Errorf("QSV 编码位=%d，期望 %d", got, encClassQSV)
	}
	if got := uint8((r >> 4) & 0x0f); got != desktopCaptureClass() {
		t.Errorf("编码器不应影响采集位：%d != %d", got, desktopCaptureClass())
	}
}

