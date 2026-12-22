package tools

import (
	"testing"
)

// 本文件锁住两类「AVCC 被误当成 Annex-B 原样透传」的回归，以及一条不可判情形的边界。
//
// 背景：mdatToAnnexB 的旧兜底是「mdat 任意位置含 00 00 01 就原样按 Annex-B 返回」。
// 合法 AVCC 很容易满足它（长度前缀内部就常出现该序列），于是整段 AVCC 被透传，下游
// 把长度头当起始码切开，参数集与 IDR 丢失，表现为花屏/黑屏——恰是 6f2723e 想修问题
// 的镜像。判据必须是「形状像 Annex-B」而不是「含起始码字节」。

// TestMdatToAnnexBEchoesOnlyShapedAnnexB 一条合法的 4 字节起始码 AVCC 帧，被严格
// 解析完整消费后必须**展开**，绝不能原样返回。原样返回就是旧 bug。
func TestMdatToAnnexBEchoesOnlyShapedAnnexB(t *testing.T) {
	body := []byte{0x02, 0x01, 0xD0, 0x09, 0x00, 0x00, 0x03, 0x00}
	mdat := []byte{0x00, 0x00, 0x00, 0x08} // 长度 8，整段
	mdat = append(mdat, body...)

	got := mdatToAnnexB(mdat)
	want := append([]byte{0, 0, 0, 1}, body...)
	if string(got) != string(want) {
		t.Fatalf("合法 AVCC 应展开为 Annex-B：got %x want %x", got, want)
	}
}

// TestAvccStrictAcceptsOneByteNAL H.264 合法最小 NAL 长度为 1。严格解析若把门槛定在
// ≥2，会让这类输入白白落到形状判据；放宽到 ≥1 后应能直接展开成功。
func TestAvccStrictAcceptsOneByteNAL(t *testing.T) {
	mdat := []byte{0x00, 0x00, 0x00, 0x01, 0x0A}
	out, ok := avccToAnnexBStrict(mdat)
	if !ok {
		t.Fatalf("1 字节 NAL 是合法 AVCC，严格解析不应失败")
	}
	if want := []byte{0, 0, 0, 1, 0x0A}; string(out) != string(want) {
		t.Fatalf("展开结果=%x，期望 %x", out, want)
	}
}

// TestMdatToAnnexBThreeByteStartCodeNotEaten 3 字节起始码开头的真 Annex-B，中段与
// 尾段恰好能被读成「长度 0x141 + 长度 1」的 AVCC。长度门槛放宽到 ≥1 后，若 AVCC
// 解析排在形状判据之前，整段会被展开、首个 NAL 头被当成长度吃掉。
//
// 这个构造能同时解释成两种格式，属于不可判；这里锁住的是「选了 Annex-B 一侧」——
// 因为首字节就是起始码，Annex-B 是它的自然读法，而真机 VAAPI 样本正是这种形态。
func TestMdatToAnnexBThreeByteStartCodeNotEaten(t *testing.T) {
	m := []byte{0x00, 0x00, 0x01, 0x41}
	m = append(m, make([]byte, 321)...)
	m = append(m, 0x00, 0x00, 0x00, 0x01, 0x0A)

	if got := mdatToAnnexB(m); string(got) != string(m) {
		t.Fatalf("3 字节起始码开头的 Annex-B 被展开改写（首 NAL 头会丢）：got 首 8 字节 %x", got[:8])
	}
}

// TestMdatToAnnexBDocumentsSingleByteNALAmbiguity 记录一条不可判的残余情形，防止
// 后来者以为判据漏了：AVCC 的首 NAL 长度恰好为 1 时，字节序列 00 00 00 01 与
// 「4 字节起始码 + 1 字节 NAL」完全同形。此时按 Annex-B 处理（长度不变），对真正的
// 1 字节 NAL（EOS/filler）而言恰好是正确的，不会破坏画面；风险仅在首 NAL 为 1 字节
// 切片这种现实中几乎不出现的帧。
func TestMdatToAnnexBDocumentsSingleByteNALAmbiguity(t *testing.T) {
	mdat := []byte{0x00, 0x00, 0x00, 0x01, 0x0A}
	if got := mdatToAnnexB(mdat); string(got) != string(mdat) {
		t.Fatalf("同形输入应原样保留（%x），实际 %x", mdat, got)
	}
}

// TestMdatToAnnexB256To511ByteAVCCNotMisclassified 回归：长度为 256..511 字节的合法 AVCC/HVCC
// 单 NAL 帧，其 4 字节大端长度前缀形如 00 00 01 xx，绝不能被误当 3 字节 Annex-B 起始码原样透传；
// 尤其长度 261 (0x0105) 时 0x05 不得被误判为 H.264 IDR。
func TestMdatToAnnexB256To511ByteAVCCNotMisclassified(t *testing.T) {
	// H.264 P 帧，长度 261 (0x00 0x00 0x01 0x05)
	h264NAL := make([]byte, 261)
	h264NAL[0] = 0x41 // non-IDR slice
	for i := 1; i < len(h264NAL); i++ {
		h264NAL[i] = byte(i*13 + 7)
	}
	mdat264 := append([]byte{0x00, 0x00, 0x01, 0x05}, h264NAL...)
	got264 := mdatToAnnexB(mdat264)
	want264 := append([]byte{0, 0, 0, 1}, h264NAL...)
	if string(got264) != string(want264) {
		t.Fatalf("261B H.264 AVCC 帧应展开为 Annex-B，got 前 8 字节 %x want %x", got264[:min(8, len(got264))], want264[:8])
	}
	if annexBHasIDR(got264) {
		t.Fatal("261B H.264 P 帧不应因长度低字节 0x05 被误判为 IDR")
	}

	// H.265 P 帧，长度 300 (0x00 0x00 0x01 0x2C)
	hevcNAL := make([]byte, 300)
	hevcNAL[0] = 0x02 // TRAIL_R (nalType=1)
	hevcNAL[1] = 0x01 // temporal_id_plus1=1
	for i := 2; i < len(hevcNAL); i++ {
		hevcNAL[i] = byte(i*17 + 3)
	}
	mdat265 := append([]byte{0x00, 0x00, 0x01, 0x2C}, hevcNAL...)
	got265 := mdatToAnnexB(mdat265)
	want265 := append([]byte{0, 0, 0, 1}, hevcNAL...)
	if string(got265) != string(want265) {
		t.Fatalf("300B H.265 HVCC 帧应展开为 Annex-B，got 前 8 字节 %x want %x", got265[:min(8, len(got265))], want265[:8])
	}

	// 验证 ffmpegVideoEncoder 锁存格式后即使首字节为特殊类型也能稳定展开 AVCC。
	enc := &ffmpegVideoEncoder{family: "h264"}
	if out := enc.decodeMDAT(mdat264); string(out) != string(want264) {
		t.Fatalf("首次 decodeMDAT 失败")
	}
	if enc.mdatFmt != mdatFormatAVCC {
		t.Fatalf("应锁存为 mdatFormatAVCC，实际 %v", enc.mdatFmt)
	}
	if _, ok := avccToAnnexBStrict(nil); ok {
		t.Fatal("空 mdat 不应通过 avccToAnnexBStrict")
	}
}
