package proto

import "encoding/binary"

// 工具通道的 AEAD 附加认证数据（AAD）
//
// 为什么需要：ToolReq 里只有 args 是密文，Tool / ID / DeadlineMs 都是外层明文 JSON，
// 既不加密也不参与认证。于是拿到一条密文的攻击者可以把它改挂到别的工具上——捕获
// 一条 read_file{path:X} 的 args 密文，把 tool 改成 "write_file" 重发，
// WriteFileArgs 解出 Content=nil / At=nil / Create=false，tools/file.go 走
// O_WRONLY|O_TRUNC 把 X 截断成 0 字节。攻击者读不到响应（响应仍用它不知道的 key 加密），
// 但完整性已经被破坏。
//
// 把这些明文字段作为 AAD 传进 Seal/Open，密文就和「哪个工具、哪次调用、哪一帧」
// 绑死了，任何改挂都会让 Open 失败。
//
// 三个方向各有自己的标签，因此请求的密文也没法当成响应或流帧重放。

const (
	aadTagToolReq     = "req"
	aadTagToolResp    = "resp"
	aadTagStreamChunk = "chunk"
	// aadTagStreamChunkLane 多 lane 会话专用的流帧标签。独立标签保证新旧两种 AAD
	// 在任何字段取值下都不会拼出同一串（长度前缀也做不到跨格式相等）。
	aadTagStreamChunkLane = "chunkl"
	// aadTagDeskFrame 是工具协议 v3 桌面流数据报的整帧密文标签（DeskFrameAAD）。
	aadTagDeskFrame = "dframe"
	// aadTagDeskReport 是数据报反馈报告（help→share）的标签（DeskReportAAD）。
	aadTagDeskReport = "dreport"
)

// aadBuilder 按「标签 + 长度前缀字段」拼 AAD。
//
// 用长度前缀而不是直接拼接，避免字段边界歧义：否则 tool="ab" + 后续字段 "c" 与
// tool="abc" 可能拼出同一串，绑定就形同虚设。
type aadBuilder struct {
	buf []byte
}

func newAADBuilder(tag string) *aadBuilder {
	b := &aadBuilder{buf: make([]byte, 0, 64)}
	return b.addString(tag)
}

func (b *aadBuilder) addString(s string) *aadBuilder {
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(s)))
	b.buf = append(b.buf, n[:]...)
	b.buf = append(b.buf, s...)
	return b
}

func (b *aadBuilder) addUint64(v uint64) *aadBuilder {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], v)
	b.buf = append(b.buf, n[:]...)
	return b
}

func (b *aadBuilder) addUint32(v uint32) *aadBuilder {
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], v)
	b.buf = append(b.buf, n[:]...)
	return b
}

func (b *aadBuilder) addByte(v byte) *aadBuilder {
	b.buf = append(b.buf, v)
	return b
}

func (b *aadBuilder) addBool(v bool) *aadBuilder {
	var n byte
	if v {
		n = 1
	}
	b.buf = append(b.buf, n)
	return b
}

// ToolReqAAD 绑定 ToolReq 的全部明文字段。
func ToolReqAAD(id uint64, tool string, deadlineMs uint32) []byte {
	return newAADBuilder(aadTagToolReq).addUint64(id).addString(tool).addUint32(deadlineMs).buf
}

// ToolRespAAD 绑定 ToolResp 的全部明文字段。
//
// 只绑 id 是不够的：ok / error_code / error_msg 同样是外层明文，中间人把一次成功
// 翻成失败（或反过来）不需要任何密钥。绑进 AAD 之后，改动其中任何一个都会让结果
// 解密失败，接收侧据此把整条响应判为不可信。
func ToolRespAAD(id uint64, ok bool, errorCode, errorMsg string) []byte {
	return newAADBuilder(aadTagToolResp).addUint64(id).addBool(ok).addString(errorCode).addString(errorMsg).buf
}

// StreamChunkAAD 绑定流帧的全部明文字段。Seq 进 AAD 意味着重排或重放某一帧都会
// 解密失败，接收侧据此判定这次调用的输出不完整；Fin 也必须认证，避免伪造结束帧。
func StreamChunkAAD(id uint64, seq uint32, stream string, fin bool) []byte {
	return newAADBuilder(aadTagStreamChunk).addUint64(id).addUint32(seq).addString(stream).addBool(fin).buf
}

// StreamChunkAADLane 是 StreamChunkAAD 的多 lane 扩展：额外绑定 Lane，避免中间人
// 把一帧从 lane 1 改挂到 lane 0（那会让接收侧的按 lane 排序把它当成另一路的序号，
// 从而绕过空洞检测）。标签换成 "chunkl"，与旧格式不共享任何字节串。
//
// lanes/laneEnds 是 Fin 帧上的「各 lane 终值」声明，同样必须认证：否则中间人可以
// 把终值改成刚好等于已收到的序号，让后缀缺帧的调用重新变成「完整」。两者总是成对
// 出现，按长度前缀逐项拼进 AAD，空切片与 nil 拼出同一串。
func StreamChunkAADLane(id uint64, seq uint32, stream string, fin bool, lane uint8, lanes []uint8, laneEnds []uint32) []byte {
	b := newAADBuilder(aadTagStreamChunkLane).addUint64(id).addUint32(seq).
		addString(stream).addBool(fin).addByte(lane)
	b.addUint32(uint32(len(lanes)))
	for _, l := range lanes {
		b.addByte(l)
	}
	b.addUint32(uint32(len(laneEnds)))
	for _, e := range laneEnds {
		b.addUint32(e)
	}
	return b.buf
}

// DeskFrameAAD 绑定数据报整帧密文的身份与分片结构：callID / frameSeq / cipherLen /
// blockCount / dataShards / parityShards。分片头里的 blockIdx/shardIdx 不进 AAD——它们
// 决定怎么拼密文，拼错、乱序或混帧拼出的结果过不了整帧 AEAD 的验证。
//
// 与 v2 的请求/响应/流帧 AAD 各有独立标签，跨语义重放必然验签失败。
func DeskFrameAAD(callID uint64, frameSeq uint32, cipherLen, blockCount, dataShards, parityShards int) []byte {
	return newAADBuilder(aadTagDeskFrame).addUint64(callID).addUint32(frameSeq).
		addUint32(uint32(cipherLen)).addUint32(uint32(blockCount)).
		addUint32(uint32(dataShards)).addUint32(uint32(parityShards)).buf
}

// DeskReportAAD 绑定数据报反馈报告的调用 ID（明细字段在密封明文里自证）。
func DeskReportAAD(callID uint64) []byte {
	return newAADBuilder(aadTagDeskReport).addUint64(callID).buf
}
