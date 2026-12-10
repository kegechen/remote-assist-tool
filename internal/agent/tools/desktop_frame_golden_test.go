package tools

import (
	"bytes"
	"strings"
	"testing"
)

// 桌面推流二进制帧头的线上金标准。
//
// 帧头是 36 字节定长大端，被三方各自解析：Go 被控端编码、Go GUI 重排（自己又抄了一份
// 长度常量 desktopFrameHeaderLen=36）、Web 前端（assets.go 里 DESK_BIN_HDR=36）。
// 任何一处改布局，另外两处都会静默丢帧——前端甚至是"魔数/版本不对就终止整条流"。
//
// 因此这里既不只做 Encode→Decode 回环（两端用同一份代码，改了也会一起改），
// 而是钉死**真实字节数组**：编码结果必须逐字节等于下面的 want，解码也必须能反喂同一串。

// goldenHeader 是一个字段取值互不相同、便于定位错位的样本。
func goldenHeader() DesktopFrameHeader {
	return DesktopFrameHeader{
		Version:  desktopFrameVersion,
		Codec:    DesktopCodecH264,
		Flags:    DesktopFlagKeyframe | DesktopFlagDelta,
		Displays: 1,
		Seq:      0x0102030405060708,
		CanvasW:  0x1111,
		CanvasH:  0x2222,
		X:        0x3333,
		Y:        0x4444,
		W:        0x5555,
		H:        0x6666,
		ScreenW:  0x7777,
		ScreenH:  0x8888,
		ProcMS:   0x9999,
		Reserved: 0xa5a5,
	}
}

// TestDesktopFrameHeaderGoldenBytes 钉死 36 字节布局：
//
//	0-3   magic "RATF"
//	4     version
//	5     codec
//	6     flags
//	7     displays
//	8-15  seq (u64)
//	16-33 九个 u16：CanvasW CanvasH X Y W H ScreenW ScreenH ProcMS
//	34-35 reserved
func TestDesktopFrameHeaderGoldenBytes(t *testing.T) {
	want := []byte{
		0x52, 0x41, 0x54, 0x46, // "RATF"
		0x01,       // version
		0x02,       // codec H264
		0x03,       // flags = delta|keyframe
		0x01,       // displays
		0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, // seq
		0x11, 0x11, // canvas w
		0x22, 0x22, // canvas h
		0x33, 0x33, // x
		0x44, 0x44, // y
		0x55, 0x55, // w
		0x66, 0x66, // h
		0x77, 0x77, // screen w
		0x88, 0x88, // screen h
		0x99, 0x99, // proc ms
		0xa5, 0xa5, // reserved
	}
	if len(want) != desktopFrameHeaderSize {
		t.Fatalf("期望数组长度 %d != 帧头长度 %d", len(want), desktopFrameHeaderSize)
	}

	got := EncodeDesktopFrame(goldenHeader(), []byte("PAY"))
	if len(got) != desktopFrameHeaderSize+3 {
		t.Fatalf("编码长度 %d，期望 %d", len(got), desktopFrameHeaderSize+3)
	}
	if !bytes.Equal(got[:desktopFrameHeaderSize], want) {
		t.Fatalf("帧头字节不符\n got  % x\n want % x", got[:desktopFrameHeaderSize], want)
	}
	if string(got[desktopFrameHeaderSize:]) != "PAY" {
		t.Fatalf("payload 不符: %q", got[desktopFrameHeaderSize:])
	}

	// 解码直接喂固定字节数组（不只回环），确认布局解读方向也一致。
	full := append(append([]byte(nil), want...), []byte("PAY")...)
	h, payload, err := DecodeDesktopFrame(full)
	if err != nil {
		t.Fatalf("解码固定字节失败: %v", err)
	}
	if h != goldenHeader() {
		t.Fatalf("解出的头不符\n got  %+v\n want %+v", h, goldenHeader())
	}
	if string(payload) != "PAY" {
		t.Fatalf("解出的 payload 不符: %q", payload)
	}
}

// TestDesktopFrameMagicAndVersionLocked 钉死魔数与版本号：前端的解析器在魔数或版本
// 不符时会直接终止整条流，而不是跳过这一帧。
func TestDesktopFrameMagicAndVersionLocked(t *testing.T) {
	if string(desktopFrameMagic[:]) != "RATF" {
		t.Fatalf("魔数变了: %q", desktopFrameMagic)
	}
	if desktopFrameVersion != 1 {
		t.Fatalf("版本号变了: %d（前端硬编码只认 1）", desktopFrameVersion)
	}
	if desktopFrameHeaderSize != 36 {
		t.Fatalf("帧头长度变了: %d（GUI desktopFrameHeaderLen 与前端 DESK_BIN_HDR 都硬编码 36）", desktopFrameHeaderSize)
	}
}

// TestDesktopFrameCodecFlagsLocked 钉死 codec 编号与 flag 位：前端按这些值选解码器
// 与是否重建解码器。
func TestDesktopFrameCodecFlagsLocked(t *testing.T) {
	cases := map[uint8]string{DesktopCodecJPEG: "1", DesktopCodecH264: "2", DesktopCodecH265: "3"}
	for got, want := range cases {
		if want == "1" && got != 1 || want == "2" && got != 2 || want == "3" && got != 3 {
			t.Errorf("codec 编号变了: %d（期望 %s）", got, want)
		}
	}
	if DesktopFlagDelta != 1 || DesktopFlagKeyframe != 2 || DesktopFlagUnchanged != 4 {
		t.Fatalf("flag 位变了: delta=%d keyframe=%d unchanged=%d", DesktopFlagDelta, DesktopFlagKeyframe, DesktopFlagUnchanged)
	}
}

// TestDesktopFrameReservedNibbles 钉死 Reserved 的高低半字节约定：低 4 位编码器类别、
// 高 4 位采集后端类别。前端按 encId=reserved&0x0f、capId=(reserved>>4)&0x0f 解读。
func TestDesktopFrameReservedNibbles(t *testing.T) {
	// 已知取值：NVENC=2、CoreGraphics=6。
	r := uint16(encClassNVENC&0x0f) | uint16(6&0x0f)<<4
	if enc := r & 0x0f; enc != 2 {
		t.Errorf("低半字节（编码器）应为 2，实际 %d", enc)
	}
	if cap := (r >> 4) & 0x0f; cap != 6 {
		t.Errorf("高半字节（采集）应为 6，实际 %d", cap)
	}
	// 编码器/采集类别编号本身也要稳定。
	wantEnc := map[string]uint8{
		"nvenc_h264": 2, "h264_qsv": 3, "h264_amf": 4, "h264_mf": 5,
		"h264_videotoolbox": 6, "h264_vaapi": 7, "h264_v4l2m2m": 8, "libx264": 1,
		"weird": 0,
	}
	for name, want := range wantEnc {
		if got := encoderClassID(name); got != want {
			t.Errorf("encoderClassID(%q)=%d，期望 %d", name, got, want)
		}
	}
}

// TestDesktopFrameDecodeRejectsBadInput 坏输入必须报错而不是静默给出零值头：
// 静默零值会让上层把随机数据当成"单屏 0×0"的合法帧。
func TestDesktopFrameDecodeRejectsBadInput(t *testing.T) {
	if _, _, err := DecodeDesktopFrame(make([]byte, desktopFrameHeaderSize-1)); err == nil {
		t.Fatal("过短的帧应报错")
	}
	bad := EncodeDesktopFrame(goldenHeader(), nil)
	bad[0] = 'X'
	if _, _, err := DecodeDesktopFrame(bad); err == nil || !strings.Contains(err.Error(), "magic") {
		t.Fatalf("坏魔数应报 magic 错误，实际 %v", err)
	}
	bad = EncodeDesktopFrame(goldenHeader(), nil)
	bad[4] = 2
	if _, _, err := DecodeDesktopFrame(bad); err == nil || !strings.Contains(err.Error(), "version") {
		t.Fatalf("坏版本应报 version 错误，实际 %v", err)
	}
}
