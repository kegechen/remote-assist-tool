// Package deskfec 实现桌面流数据报的分片与 Reed-Solomon 前向纠错（工具协议 v3）。
//
// 一个视频帧（整帧已 AEAD 密封，见 proto.DeskFrameAAD）按 32 个数据片一块切开，每块追加
// parityShards 个校验片；每个片（28B 固定头 + 定长 1000B 载荷）装进一条 QUIC DATAGRAM。
// 接收端每块收到任意 dataShards 片即可恢复整块，凑齐所有块后拼回整帧密文交给上层做一次
// AEAD 校验。头字段（callID/frameSeq/cipherLen/blockCount/dataShards/parityShards）会进入
// 整帧 AAD：relay 篡改分片结构或混帧 => RS 拼出垃圾 => AEAD 失败被丢弃。
package deskfec

import (
	"encoding/binary"
	"errors"
	"sync/atomic"
	"time"
)

const (
	// Magic / Version 是数据报头的识别前缀。
	Magic   = 0xD1
	Version = 1
	// HeaderSize 是固定头长度（小端）。
	//  [0]magic [1]ver [2..3]flags [4..11]callID [12..15]frameSeq
	//  [16..17]blockIdx [18..19]blockCount [20]dataShards [21]parityShards
	//  [22]shardIdx [23]reserved [24..27]cipherLen
	HeaderSize = 28
	// ShardPayloadSize 每片定长载荷；末片零填充。28+1000=1028B，在 QUIC 1280 MTU 内。
	ShardPayloadSize = 1000
	// MaxDatagramSize 单条数据报最大字节数（relay 侧上限 1200 留有余量）。
	MaxDatagramSize = HeaderSize + ShardPayloadSize
	// 参数上限。
	MaxDataShards   = 64
	MaxParityShards = 64
	// MaxCipherLen 单帧密文上限。
	MaxCipherLen = 4 << 20
	// MaxBlocks 单帧最大块数上限：256 块在 DataShards>=16 时即可覆盖完整的 4MiB 帧，
	// 防止恶意构造 DataShards=1 + CipherLen=4MiB 导致单帧分配 4195 个 blockAsm 指针数组。
	MaxBlocks = 256
	// DefaultDataShards / DefaultParityShards 初始参数（32+8=40 片/块，25% 冗余）。
	DefaultDataShards   = 32
	DefaultParityShards = 8

	maxShardsTotal = 255 // GF(256) 上限
	// maxRetiredSeqs 已释放（Release）但尚未推进 highWater 的去重表上限。
	maxRetiredSeqs = 64
)

var (
	ErrMalformed = errors.New("deskfec: malformed datagram")
	ErrBadParams = errors.New("deskfec: invalid shard parameters")
	ErrBadLength = errors.New("deskfec: invalid payload length")
)

// Header 是一条数据报的分片头（明文，属于 AAD 保护的字段集合的一部分——由整帧 AAD 绑定）。
type Header struct {
	Flags        uint16
	CallID       uint64
	FrameSeq     uint32
	BlockIdx     uint16
	BlockCount   uint16
	DataShards   int
	ParityShards int
	ShardIdx     int
	CipherLen    int
}

func validParams(k, m int) error {
	if k < 1 || k > MaxDataShards || m < 0 || m > MaxParityShards || k+m > maxShardsTotal {
		return ErrBadParams
	}
	return nil
}

// BlocksFor 返回给定密文长度与 dataShards 时需要的块数。
func BlocksFor(cipherLen, dataShards int) int {
	per := dataShards * ShardPayloadSize
	return (cipherLen + per - 1) / per
}

// MarshalTo 把头的 28 字节写进 dst（长度至少 HeaderSize）。
func (h Header) MarshalTo(dst []byte) {
	dst[0] = Magic
	dst[1] = Version
	binary.LittleEndian.PutUint16(dst[2:4], h.Flags)
	binary.LittleEndian.PutUint64(dst[4:12], h.CallID)
	binary.LittleEndian.PutUint32(dst[12:16], h.FrameSeq)
	binary.LittleEndian.PutUint16(dst[16:18], h.BlockIdx)
	binary.LittleEndian.PutUint16(dst[18:20], h.BlockCount)
	dst[20] = byte(h.DataShards)
	dst[21] = byte(h.ParityShards)
	dst[22] = byte(h.ShardIdx)
	dst[23] = 0
	binary.LittleEndian.PutUint32(dst[24:28], uint32(h.CipherLen))
}

// ParseHeader 解析并做全部范围校验；畸形一律 false（调用方按损坏数据报丢弃，不报错）。
func ParseHeader(b []byte) (Header, bool) {
	var h Header
	if len(b) <= HeaderSize || b[0] != Magic || b[1] != Version {
		return h, false
	}
	h.Flags = binary.LittleEndian.Uint16(b[2:4])
	h.CallID = binary.LittleEndian.Uint64(b[4:12])
	h.FrameSeq = binary.LittleEndian.Uint32(b[12:16])
	h.BlockIdx = binary.LittleEndian.Uint16(b[16:18])
	h.BlockCount = binary.LittleEndian.Uint16(b[18:20])
	h.DataShards = int(b[20])
	h.ParityShards = int(b[21])
	h.ShardIdx = int(b[22])
	if b[23] != 0 {
		return h, false
	}
	h.CipherLen = int(binary.LittleEndian.Uint32(b[24:28]))
	if h.Flags != 0 || h.FrameSeq == 0 {
		return Header{}, false
	}
	if validParams(h.DataShards, h.ParityShards) != nil {
		return Header{}, false
	}
	if h.CipherLen <= 0 || h.CipherLen > MaxCipherLen {
		return Header{}, false
	}
	if h.BlockCount == 0 || int(h.BlockIdx) >= int(h.BlockCount) || int(h.BlockCount) > MaxBlocks {
		return Header{}, false
	}
	if want := BlocksFor(h.CipherLen, h.DataShards); int(h.BlockCount) != want {
		return Header{}, false
	}
	if h.ShardIdx < 0 || h.ShardIdx >= h.DataShards+h.ParityShards {
		return Header{}, false
	}
	payload := len(b) - HeaderSize
	if payload <= 0 || payload > ShardPayloadSize {
		return Header{}, false
	}
	return h, true
}

// Encode 把整帧密文切成数据报（每条一个分片，含 28B 头）。parityShards=0 表示不做 FEC。
func Encode(callID uint64, frameSeq uint32, sealed []byte, dataShards, parityShards int) ([][]byte, error) {
	if frameSeq == 0 {
		return nil, ErrMalformed
	}
	if len(sealed) == 0 || len(sealed) > MaxCipherLen {
		return nil, ErrBadLength
	}
	if err := validParams(dataShards, parityShards); err != nil {
		return nil, err
	}
	perBlock := dataShards * ShardPayloadSize
	blockCount := BlocksFor(len(sealed), dataShards)
	if blockCount > MaxBlocks {
		return nil, ErrBadLength
	}
	// 分片直接落在最终数据报缓冲（[HeaderSize 头][ShardPayloadSize 载荷]）里：RS 的输入/输出
	// 都指向缓冲的载荷区，省掉「中间数据片 + 校验片 + 再拷进数据报」的两次整块分配。
	// 编码是发送热路径（30-60fps），4K 关键帧每帧几百 KB，这部分垃圾很可观。
	totalShards := dataShards + parityShards
	out := make([][]byte, 0, blockCount*totalShards)
	blockBufs := make([][]byte, totalShards)
	for blk := 0; blk < blockCount; blk++ {
		lo := blk * perBlock
		hi := lo + perBlock
		if hi > len(sealed) {
			hi = len(sealed)
		}
		chunk := sealed[lo:hi]
		for i := 0; i < totalShards; i++ {
			buf := make([]byte, HeaderSize+ShardPayloadSize)
			blockBufs[i] = buf
			if i < dataShards {
				// 末块/末片不足部分保持零填充（RS 需要等长数据片）。
				copy(buf[HeaderSize:], chunk)
				if len(chunk) > ShardPayloadSize {
					chunk = chunk[ShardPayloadSize:]
				} else {
					chunk = nil
				}
			}
		}
		if parityShards > 0 {
			// 数据片与校验片的载荷视图（同底层缓冲，无拷贝）。
			views := make([][]byte, totalShards)
			for i := range blockBufs {
				views[i] = blockBufs[i][HeaderSize:]
			}
			rsEncodeInto(views, dataShards, parityShards)
		}
		for idx, buf := range blockBufs {
			hdr := Header{
				CallID:       callID,
				FrameSeq:     frameSeq,
				BlockIdx:     uint16(blk),
				BlockCount:   uint16(blockCount),
				DataShards:   dataShards,
				ParityShards: parityShards,
				ShardIdx:     idx,
				CipherLen:    len(sealed),
			}
			hdr.MarshalTo(buf[:HeaderSize])
			out = append(out, buf)
		}
	}
	return out, nil
}

// Completed 是一帧重组成功的产物（密文原样，尚未做整帧 AEAD 校验）。
type Completed struct {
	FrameSeq uint32
	Header   Header
	Sealed   []byte
	// Assembly 从收到本帧首片到整帧全部块恢复完成的耗时（供上层估算链路排队延迟）。
	Assembly time.Duration
}

type blockAsm struct {
	shards [][]byte // len k+m；nil=缺失
	count  int
	done   []byte // 解码完成后的整块数据（k*ShardPayloadSize），nil=未完成
}

type frameAsm struct {
	created time.Time
	hdr     Header
	blocks  []*blockAsm
	// done 表示所有块已恢复并拼出 sealed；在 Commit/Release 之前暂留（重复分片不再触发重组，
	// Reject 后删除以允许重建）。
	done   bool
	sealed []byte
}

// Decoder 是一次工具调用的数据报重组器：按 frameSeq 分别重组，帧内按块做 RS 纠错。
// 非并发安全：调用方串行喂 Feed。
type Decoder struct {
	highWater   uint32 // 已交付的最大 frameSeq；更旧的帧按迟到/重放丢弃
	maxInFlight int
	ttl         time.Duration
	maxBytes    int
	totalBytes  int
	assemblies  map[uint32]*frameAsm
	// retired 记录已通过上层 AEAD 验真并释放重组缓冲（Release）、但因乱序尚不能推进
	// highWater 的帧号，避免迟到校验片重复建槽重组。
	retired map[uint32]struct{}
	expired atomic.Uint64 // 超时或槽位驱逐丢弃的未完成帧累计（反馈报告里算坏帧）
	// maxRunLost 自上次 TakeMaxRunLost 以来，单块内观测到的最大连续缺片游程长度。
	maxRunLost atomic.Int32
}

// NewDecoder 默认参数：至多 16 帧在途（覆盖 60fps 100ms 重排窗+余量）、1s 超时、总内存上限 16MiB。
func NewDecoder() *Decoder {
	return &Decoder{
		maxInFlight: 16,
		ttl:         time.Second,
		maxBytes:    16 << 20,
		assemblies:  make(map[uint32]*frameAsm),
		retired:     make(map[uint32]struct{}),
	}
}

// SetLimits 调整在途帧数/超时/内存上限（测试用；非正值忽略）。
func (d *Decoder) SetLimits(maxInFlight int, ttl time.Duration, maxBytes int) {
	if maxInFlight > 0 {
		d.maxInFlight = maxInFlight
	}
	if ttl > 0 {
		d.ttl = ttl
	}
	if maxBytes > 0 {
		d.maxBytes = maxBytes
	}
}

// HighWater 返回已交付的最大 frameSeq。
func (d *Decoder) HighWater() uint32 { return d.highWater }

// blockMaxMissingRun 统计 shards[0:limit] 中连续为 nil 的最长游程长度。
func blockMaxMissingRun(shards [][]byte, limit int) int {
	if limit > len(shards) {
		limit = len(shards)
	}
	best, cur := 0, 0
	for i := 0; i < limit; i++ {
		if shards[i] == nil {
			cur++
			if cur > best {
				best = cur
			}
		} else {
			cur = 0
		}
	}
	return best
}

func (d *Decoder) recordMaxRunLost(run int) {
	if run <= 0 {
		return
	}
	if run > maxShardsTotal {
		run = maxShardsTotal
	}
	r32 := int32(run)
	for {
		old := d.maxRunLost.Load()
		if r32 <= old {
			return
		}
		if d.maxRunLost.CompareAndSwap(old, r32) {
			return
		}
	}
}

// TakeMaxRunLost 读取并清零本窗口观测到的最大连续丢片数（并发安全）。
func (d *Decoder) TakeMaxRunLost() int {
	return int(d.maxRunLost.Swap(0))
}

func (d *Decoder) dropAssembly(seq uint32, a *frameAsm, recordLoss bool) {
	if a.sealed != nil {
		d.totalBytes -= len(a.sealed)
		a.sealed = nil
	} else {
		for _, b := range a.blocks {
			if b == nil {
				if recordLoss && !a.done {
					d.recordMaxRunLost(a.hdr.DataShards)
				}
				continue
			}
			if b.done != nil {
				d.totalBytes -= len(b.done)
				b.done = nil
				continue
			}
			if recordLoss && !a.done {
				run := blockMaxMissingRun(b.shards, len(b.shards))
				if run > a.hdr.DataShards {
					run = a.hdr.DataShards
				}
				d.recordMaxRunLost(run)
			}
			for _, s := range b.shards {
				if s != nil {
					d.totalBytes -= len(s)
				}
			}
		}
	}
	if d.totalBytes < 0 {
		d.totalBytes = 0
	}
	delete(d.assemblies, seq)
}

// Expire 清理超时的未完成帧，返回清理的数量。
func (d *Decoder) Expire(now time.Time) int {
	n := 0
	for seq, a := range d.assemblies {
		// done 的帧在等上层 AEAD 验证（Commit/Reject），不算超时未完成帧。
		if !a.done && now.Sub(a.created) >= d.ttl {
			d.dropAssembly(seq, a, true)
			n++
		}
	}
	if n > 0 {
		d.expired.Add(uint64(n))
	}
	return n
}

// ExpiredFrames 返回累计被超时清理的未完成帧数（供上层反馈报告计入坏帧）。
func (d *Decoder) ExpiredFrames() uint64 { return d.expired.Load() }

// InFlight 返回当前在途未完成帧数（测试/诊断用）。
func (d *Decoder) InFlight() int { return len(d.assemblies) }

// Feed 喂一条数据报。若因此凑齐一帧（全部块恢复完成），返回 Completed；否则返回 nil, nil。
// 畸形/超限等异常返回非 nil error（调用方计入损坏计数后丢弃）。
func (d *Decoder) Feed(dgram []byte, now time.Time) (*Completed, error) {
	h, ok := ParseHeader(dgram)
	if !ok {
		return nil, ErrMalformed
	}
	return d.FeedHeader(h, dgram, now)
}

// FeedHeader 同 Feed，但分片头已由调用方解析（例如上层先解析做调用路由）。h 必须来自同一
// dgram 的 ParseHeader。
func (d *Decoder) FeedHeader(h Header, dgram []byte, now time.Time) (*Completed, error) {
	if h.FrameSeq <= d.highWater {
		return nil, nil // 迟到/重放帧：静默丢弃
	}
	if _, ok := d.retired[h.FrameSeq]; ok {
		return nil, nil // 已验真释放的乱序帧：迟到校验片直接忽略
	}
	d.Expire(now)
	asm := d.assemblies[h.FrameSeq]
	if asm == nil {
		// 腾位置：先按超时清理（上面已做），再驱逐最老的未完成帧。
		for len(d.assemblies) >= d.maxInFlight {
			var oldestSeq uint32
			var oldest *frameAsm
			for seq, a := range d.assemblies {
				if oldest == nil || a.created.Before(oldest.created) {
					oldestSeq, oldest = seq, a
				}
			}
			if oldest == nil {
				break
			}
			wasIncomplete := !oldest.done
			d.dropAssembly(oldestSeq, oldest, wasIncomplete)
			if wasIncomplete {
				d.expired.Add(1)
			}
		}
		asm = &frameAsm{
			created: now,
			hdr:     h,
			blocks:  make([]*blockAsm, int(h.BlockCount)),
		}
		d.assemblies[h.FrameSeq] = asm
	} else {
		if asm.done {
			// 本帧已恢复出密文、等待上层 AEAD 验证（Commit/Release/Reject）：重复分片忽略。
			return nil, nil
		}
		// 同一帧的分片头必须一致，否则说明混入了别帧/被篡改的分片。
		if asm.hdr.CallID != h.CallID || asm.hdr.CipherLen != h.CipherLen ||
			asm.hdr.DataShards != h.DataShards || asm.hdr.ParityShards != h.ParityShards ||
			asm.hdr.BlockCount != h.BlockCount {
			return nil, ErrMalformed
		}
	}
	blk := asm.blocks[h.BlockIdx]
	if blk == nil {
		blk = &blockAsm{shards: make([][]byte, h.DataShards+h.ParityShards)}
		asm.blocks[h.BlockIdx] = blk
	}
	if blk.done == nil {
		if blk.shards[h.ShardIdx] == nil {
			if d.totalBytes+ShardPayloadSize > d.maxBytes {
				return nil, errors.New("deskfec: assembly memory limit")
			}
			payload := make([]byte, ShardPayloadSize)
			copy(payload, dgram[HeaderSize:])
			blk.shards[h.ShardIdx] = payload
			blk.count++
			d.totalBytes += ShardPayloadSize
		}
		if blk.count >= h.DataShards {
			// 在原地 rsReconstruct 补齐数据片前，统计 0..maxReceivedIdx 之间的最长连续缺片游程：
			// 不扫 maxReceivedIdx 之后的校验片，避免把正常收齐数据片后尚未到达的尾部校验片误报为丢包。
			maxIdx := -1
			for i := len(blk.shards) - 1; i >= 0; i-- {
				if blk.shards[i] != nil {
					maxIdx = i
					break
				}
			}
			if maxIdx >= 0 {
				d.recordMaxRunLost(blockMaxMissingRun(blk.shards, maxIdx+1))
			}
			// rsReconstruct 会在原地补齐 shards[0..k-1] 且保留原校验片 shards[k..k+m-1]，
			// 因此必须在调用前按当前实际已收片数扣账，避免把恢复出的新片也计成已扣项造成 totalBytes 下溢。
			prevShardBytes := blk.count * ShardPayloadSize
			if rsReconstruct(blk.shards, h.DataShards, h.ParityShards) {
				done := make([]byte, 0, h.DataShards*ShardPayloadSize)
				for i := 0; i < h.DataShards; i++ {
					done = append(done, blk.shards[i]...)
				}
				d.totalBytes -= prevShardBytes
				blk.shards = nil
				blk.done = done
				d.totalBytes += len(done)
				blk.count = 0
			}
		}
	}
	// 全部块都解出来了才拼帧。
	allDone := true
	for _, b := range asm.blocks {
		if b == nil || b.done == nil {
			allDone = false
			break
		}
	}
	if !allDone {
		return nil, nil
	}
	sealed := make([]byte, 0, h.CipherLen)
	remain := h.CipherLen
	for _, b := range asm.blocks {
		take := len(b.done)
		if take > remain {
			take = remain
		}
		sealed = append(sealed, b.done[:take]...)
		remain -= take
	}
	if remain != 0 {
		d.dropAssembly(h.FrameSeq, asm, false)
		return nil, ErrMalformed
	}
	// 释放分块缓冲，只保留拼好的密文，等上层 AEAD 验证后 Commit/Release。
	for _, b := range asm.blocks {
		d.totalBytes -= len(b.done)
	}
	asm.blocks = nil
	asm.sealed = sealed
	asm.done = true
	d.totalBytes += len(sealed)
	assembly := now.Sub(asm.created)
	if assembly < 0 {
		assembly = 0
	}
	return &Completed{FrameSeq: h.FrameSeq, Header: asm.hdr, Sealed: sealed, Assembly: assembly}, nil
}

// Release 在上层 AEAD 验证通过但因乱序暂缓交付时调用：立即释放重组缓冲与在途名额，
// 不推进 high-water（保留更早缺口帧的接收能力），并把 seq 记入 retired 集合防止迟到校验片重复重组。
func (d *Decoder) Release(seq uint32) {
	if a, ok := d.assemblies[seq]; ok {
		d.dropAssembly(seq, a, false)
	}
	if seq <= d.highWater {
		return
	}
	if d.retired == nil {
		d.retired = make(map[uint32]struct{})
	}
	if _, exists := d.retired[seq]; exists {
		return
	}
	// 有界清理：极端乱序时淘汰最小帧号避免集合无限增长。
	if len(d.retired) >= maxRetiredSeqs {
		var oldest uint32
		first := true
		for s := range d.retired {
			if first || s < oldest {
				oldest, first = s, false
			}
		}
		if !first {
			delete(d.retired, oldest)
		}
	}
	d.retired[seq] = struct{}{}
}

// Commit 在上层 AEAD 验证通过后调用：推进 high-water（更旧的帧按迟到/重放丢弃）并释放
// 本帧及所有已过时（<= high-water）的未完成重组状态，避免旧残帧占槽并在 1s 后触发重复 expired 计数。
func (d *Decoder) Commit(seq uint32) {
	if seq > d.highWater {
		d.highWater = seq
		for s := range d.retired {
			if s <= d.highWater {
				delete(d.retired, s)
			}
		}
		for s, a := range d.assemblies {
			if s <= d.highWater {
				d.dropAssembly(s, a, !a.done)
			}
		}
		return
	}
	if a, ok := d.assemblies[seq]; ok {
		d.dropAssembly(seq, a, !a.done)
	}
}

// Reject 在上层 AEAD 验证失败后调用：释放这次恢复出的密文，允许同一帧的其它分片重新
// 触发重组（例如中间人塞了一帧伪造密文、随后真正的分片才到）。
func (d *Decoder) Reject(seq uint32) {
	if a, ok := d.assemblies[seq]; ok {
		d.dropAssembly(seq, a, false)
	}
}
