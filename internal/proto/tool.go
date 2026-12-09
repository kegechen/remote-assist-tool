package proto

import "encoding/json"

// ToolReq Claude Code 通过 help 端发起的工具调用请求
type ToolReq struct {
	ID         uint64          `json:"id"`
	Tool       string          `json:"tool"`
	ArgsJSON   json.RawMessage `json:"args"`        // 已 AEAD 解密后的工具参数 JSON
	DeadlineMs uint32          `json:"deadline_ms"` // 0 = 工具默认
}

// ToolResp share 端处理完的应答（或流的终止帧）
type ToolResp struct {
	ID         uint64          `json:"id"`
	OK         bool            `json:"ok"`
	ResultJSON json.RawMessage `json:"result,omitempty"`
	ErrorCode  string          `json:"error_code,omitempty"`
	ErrorMsg   string          `json:"error_msg,omitempty"`
}

// StreamChunk exec stream=true / tail_log follow / 大文件分块
type StreamChunk struct {
	ID  uint64 `json:"id"`
	Seq uint32 `json:"seq"`
	// Lane 这条帧走的分支通道（0=默认/单路，1=第二条并行通道）。仅当两端都通告
	// CapStreamLanes 时才会出现非 0 值；旧对端不填，一律按 0 处理，Seq 仍是单序列。
	//
	// 多 lane 时 Seq 在**各自 lane 内**独立递增：两条路并发写、到达顺序必然交错，
	// 若共用一个序列，接收侧的空洞检测会把正常交错判成丢帧。接收端按 lane 分开排序。
	Lane   uint8  `json:"lane,omitempty"`
	Fin    bool   `json:"fin"`
	Stream string `json:"stream,omitempty"` // "stdout" | "stderr" | "" (binary)
	Data   []byte `json:"data,omitempty"`
	// Lanes / LaneEnds 只在 Fin 帧上填写，用来声明「这次调用用过哪些 lane、每条
	// lane 的下一号分别是多少」，例如含 [0 1] 与 [5 4]。
	//
	// 线上形式注意：Lanes 是 []uint8，encoding/json 会把它编成 base64 字符串
	// （"AAE="），而不是 [0,1] 这样的数字数组——与 Data []byte 的处理一致。两端都用
	// 本结构体收发，互通没有问题；但用别的语言或手写 JSON 对接时，别按数字数组去写。
	// LaneEnds 是 []uint32，仍编成普通数组 [5,4]。
	//
	// 为什么需要：每条 lane 的空洞只能由「同 lane 更大的 Seq」反推，一条 lane 的
	// **后缀**丢多少帧都形不成空洞。终止帧只走 lane 0，而 lane 0 与 ToolResp 同路
	// 有序，于是 lane 1 最后在途的帧会被静默丢掉，调用照样报成功。声明各 lane 的
	// 终值之后，接收端能逐 lane 比对，后缀缺失同样判 stream_incomplete。
	//
	// 只有协商了 CapStreamLanes 的会话才填；老对端不认这两个字段，Fin 语义不变。
	Lanes    []uint8  `json:"lanes,omitempty"`
	LaneEnds []uint32 `json:"lane_ends,omitempty"`
}

// Cancel 取消指定 in-flight 请求
type Cancel struct {
	ID     uint64 `json:"id"`
	Reason string `json:"reason,omitempty"`
}

// Hello / HelloAck 工具通道版本与能力协商
//
// Version 与 Versions 的分工（见 handshake.go NewHello 的注释）：Version 是给 0.0.x 看的
// 兼容锚点——那些版本做的是严格相等比对，只认得这一个字段；Versions 才是真正的协商依据。
// 旧版本会忽略它不认识的 Versions 字段，所以加这个字段本身不破坏任何东西。
type Hello struct {
	Version      string   `json:"version"`
	Versions     []string `json:"versions,omitempty"` // 本端支持的全部版本，降序；空表示对端是 0.0.x
	Capabilities []string `json:"capabilities"`
	NonceB64     string   `json:"nonce_b64"` // base64(16 random bytes)
}

// HelloAck 的 Version 承载**协商选定**的版本，而不是应答方支持的最高版本。
// 0.0.x 的 share 在这里填的是它自己的常量 "1"，语义恰好一致，不需要特判。
type HelloAck struct {
	Version      string   `json:"version"`
	Versions     []string `json:"versions,omitempty"` // 应答方支持的全部版本，供发起方核对
	Capabilities []string `json:"capabilities"`
	NonceB64     string   `json:"nonce_b64"`
	Accept       bool     `json:"accept"`
	ErrorMsg     string   `json:"error_msg,omitempty"`
}
