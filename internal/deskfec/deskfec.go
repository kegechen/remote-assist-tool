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
	// DefaultDataShards / DefaultParityShards 初始参数（32+8=40 片/块，25% 冗余）。
	DefaultDataShards   = 32
	DefaultParityShards = 8

	maxShardsTotal = 255 // GF(256) 上限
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
	if h.BlockCount == 0 || int(h.BlockIdx) >= int(h.BlockCount) || h.BlockCount > 0x7FFF {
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
	if blockCount > 0x7FFF {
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
	// done 表示所有块已恢复并拼出 sealed；在 Commit 之前暂留（重复分片不再触发重组，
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
	expired     atomic.Uint64 // 超时被丢弃的未完成帧累计（反馈报告里算坏帧）
}

// NewDecoder 默认参数：至多 4 帧在途、1s 超时、总内存上限 16MiB。
func NewDecoder() *Decoder {
	return &Decoder{
		maxInFlight: 4,
		ttl:         time.Second,
		maxBytes:    16 << 20,
		assemblies:  make(map[uint32]*frameAsm),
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

func (d *Decoder) dropAssembly(seq uint32, a *frameAsm) {
	if a.sealed != nil {
		d.totalBytes -= len(a.sealed)
		delete(d.assemblies, seq)
		return
	}
	for _, b := range a.blocks {
		if b == nil {
			continue
		}
		if b.done != nil {
			d.totalBytes -= len(b.done)
			continue
		}
		for _, s := range b.shards {
			if s != nil {
				d.totalBytes -= len(s)
			}
		}
	}
	delete(d.assemblies, seq)
}

// Expire 清理超时的未完成帧，返回清理的数量。
func (d *Decoder) Expire(now time.Time) int {
	n := 0
	for seq, a := range d.assemblies {
		// done 的帧在等上层 AEAD 验证（Commit/Reject），不算超时未完成帧。
		if !a.done && now.Sub(a.created) >= d.ttl {
			d.dropAssembly(seq, a)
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
			d.dropAssembly(oldestSeq, oldest)
		}
		asm = &frameAsm{
			created: now,
			hdr:     h,
			blocks:  make([]*blockAsm, int(h.BlockCount)),
		}
		d.assemblies[h.FrameSeq] = asm
	} else {
		if asm.done {
			// 本帧已恢复出密文、等待上层 AEAD 验证（Commit/Reject）：重复分片忽略。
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
			if rsReconstruct(blk.shards, h.DataShards, h.ParityShards) {
				done := make([]byte, 0, h.DataShards*ShardPayloadSize)
				for i := 0; i < h.DataShards; i++ {
					done = append(done, blk.shards[i]...)
				}
				// 丢掉校验片与不再需要的引用，只保留解出的整块。
				for i := 0; i < len(blk.shards); i++ {
					if blk.shards[i] != nil {
						d.totalBytes -= len(blk.shards[i])
						blk.shards[i] = nil
					}
				}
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
		d.dropAssembly(h.FrameSeq, asm)
		return nil, ErrMalformed
	}
	// 释放分块缓冲，只保留拼好的密文，等上层 AEAD 验证后 Commit。
	for _, b := range asm.blocks {
		d.totalBytes -= len(b.done)
	}
	asm.blocks = nil
	asm.sealed = sealed
	asm.done = true
	d.totalBytes += len(sealed)
	return &Completed{FrameSeq: h.FrameSeq, Header: asm.hdr, Sealed: sealed}, nil
}

// Commit 在上层 AEAD 验证通过后调用：推进 high-water（更旧的帧按迟到/重放丢弃）并释放
// 重组状态。未验证的帧（Commit 之前）不会推进 high-water，避免伪造的完整分片帧把合法
// 的同号帧挤成"迟到"。
func (d *Decoder) Commit(seq uint32) {
	if seq > d.highWater {
		d.highWater = seq
	}
	if a, ok := d.assemblies[seq]; ok {
		d.dropAssembly(seq, a)
	}
}

// Reject 在上层 AEAD 验证失败后调用：释放这次恢复出的密文，允许同一帧的其它分片重新
// 触发重组（例如中间人塞了一帧伪造密文、随后真正的分片才到）。
func (d *Decoder) Reject(seq uint32) {
	if a, ok := d.assemblies[seq]; ok {
		d.dropAssembly(seq, a)
	}
}
