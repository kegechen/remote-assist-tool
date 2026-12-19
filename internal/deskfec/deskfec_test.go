package deskfec

import (
	"bytes"
	"math/rand/v2"
	"testing"
	"time"
)

func TestEncodeDecodeNoLossAllParams(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	for _, sealedLen := range []int{1, 100, 1000, 1001, 32000, 32*1000 + 1, 4*32*1000 + 17} {
		for _, ps := range [][2]int{{1, 0}, {4, 2}, {32, 8}, {32, 0}, {64, 16}} {
			sealed := make([]byte, sealedLen)
			for i := range sealed {
				sealed[i] = byte(rng.Uint32())
			}
			dg, err := Encode(42, 7, sealed, ps[0], ps[1])
			if err != nil {
				t.Fatalf("len=%d k=%d m=%d: %v", sealedLen, ps[0], ps[1], err)
			}
			wantBlocks := BlocksFor(sealedLen, ps[0])
			wantCount := wantBlocks * (ps[0] + ps[1])
			if len(dg) != wantCount {
				t.Fatalf("分片数=%d want %d", len(dg), wantCount)
			}
			d := NewDecoder()
			var got *Completed
			for i, b := range dg {
				if len(b) != HeaderSize+ShardPayloadSize {
					t.Fatalf("分片 %d 长度=%d", i, len(b))
				}
				c, err := d.Feed(b, time.Unix(100, 0))
				if err != nil {
					t.Fatalf("Feed %d: %v", i, err)
				}
				if c != nil {
					if got != nil {
						t.Fatal("同一帧交付了两次")
					}
					got = c
				}
			}
			if got == nil {
				t.Fatalf("len=%d k=%d m=%d 未交付", sealedLen, ps[0], ps[1])
			}
			if got.FrameSeq != 7 || !bytes.Equal(got.Sealed, sealed) {
				t.Fatalf("恢复内容不符: seq=%d len=%d", got.FrameSeq, len(got.Sealed))
			}
		}
	}
}

// 每块丢任意 m 片（含数据片/校验片混合）都应恢复；丢 m+1 片不应交付。
func TestDecodeRecoversUpToParityLosses(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	const k, m = 8, 4
	sealed := make([]byte, 30000) // 2 块
	for i := range sealed {
		sealed[i] = byte(rng.Uint32())
	}
	all, err := Encode(9, 1, sealed, k, m)
	if err != nil {
		t.Fatal(err)
	}
	perBlock := k + m
	for trial := 0; trial < 50; trial++ {
		d := NewDecoder()
		var got *Completed
		for blk := 0; blk*perBlock < len(all); blk++ {
			lo := blk * perBlock
			hi := lo + perBlock
			if hi > len(all) {
				hi = len(all)
			}
			drop := map[int]bool{}
			for _, i := range rng.Perm(perBlock)[:m] {
				drop[lo+i] = true
			}
			for i := lo; i < hi; i++ {
				if drop[i] {
					continue
				}
				c, err := d.Feed(all[i], time.Unix(100, 0))
				if err != nil {
					t.Fatalf("trial=%d Feed: %v", trial, err)
				}
				if c != nil {
					got = c
				}
			}
		}
		if got == nil || !bytes.Equal(got.Sealed, sealed) {
			t.Fatalf("trial=%d: 丢 %d 片应可恢复", trial, m)
		}
	}
	// 每块丢 m+1 片：无法恢复，不交付任何帧。
	d := NewDecoder()
	var got *Completed
	for blk := 0; blk*perBlock < len(all); blk++ {
		lo := blk * perBlock
		hi := lo + perBlock
		if hi > len(all) {
			hi = len(all)
		}
		for i := lo; i < hi; i++ {
			if i-lo < m+1 {
				continue
			}
			if c, _ := d.Feed(all[i], time.Unix(100, 0)); c != nil {
				got = c
			}
		}
	}
	if got != nil {
		t.Fatal("丢超过 m 片不应能恢复")
	}
}

func TestDecoderDropsReplayAndStaleFrames(t *testing.T) {
	sealed := []byte("0123456789")
	mk := func(seq uint32) [][]byte {
		dg, err := Encode(1, seq, sealed, 2, 1)
		if err != nil {
			t.Fatal(err)
		}
		return dg
	}
	d := NewDecoder()
	now := time.Unix(100, 0)
	for _, b := range mk(2) {
		if c, err := d.Feed(b, now); err != nil {
			t.Fatal(err)
		} else if c != nil {
			if c.FrameSeq != 2 {
				t.Fatalf("seq=%d", c.FrameSeq)
			}
			if d.HighWater() != 0 {
				t.Fatal("AEAD 验证（Commit）前 highWater 不应推进")
			}
			d.Commit(c.FrameSeq)
		}
	}
	if d.HighWater() != 2 {
		t.Fatalf("highWater=%d", d.HighWater())
	}
	for _, b := range mk(1) {
		if c, err := d.Feed(b, now); err != nil || c != nil {
			t.Fatalf("迟到帧应静默丢弃: c=%v err=%v", c, err)
		}
	}
	for _, b := range mk(2) {
		if c, err := d.Feed(b, now); err != nil || c != nil {
			t.Fatalf("重放帧应静默丢弃: c=%v err=%v", c, err)
		}
	}
}

func TestEncodeParamAndLengthLimits(t *testing.T) {
	if _, err := Encode(1, 1, []byte("x"), 0, 1); err != ErrBadParams {
		t.Fatalf("k=0 应 ErrBadParams，得到 %v", err)
	}
	if _, err := Encode(1, 1, []byte("x"), 65, 0); err != ErrBadParams {
		t.Fatalf("k=65 应 ErrBadParams，得到 %v", err)
	}
	if _, err := Encode(1, 1, []byte("x"), 8, 65); err != ErrBadParams {
		t.Fatalf("m=65 应 ErrBadParams，得到 %v", err)
	}
	if _, err := Encode(1, 1, nil, 8, 2); err != ErrBadLength {
		t.Fatalf("空帧应 ErrBadLength，得到 %v", err)
	}
	if _, err := Encode(1, 1, make([]byte, MaxCipherLen+1), 8, 2); err != ErrBadLength {
		t.Fatalf("超长帧应 ErrBadLength，得到 %v", err)
	}
	if _, err := Encode(1, 0, []byte("x"), 8, 2); err != ErrMalformed {
		t.Fatalf("frameSeq=0 应 ErrMalformed，得到 %v", err)
	}
}

func TestParseHeaderRejectsMalformed(t *testing.T) {
	good, err := Encode(5, 1, bytes.Repeat([]byte{1}, 3000), 8, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ParseHeader(good[0]); !ok {
		t.Fatal("合法数据报应通过")
	}
	mut := func(f func(b []byte)) []byte {
		b := append([]byte(nil), good[0]...)
		f(b)
		return b
	}
	bad := [][]byte{
		nil,
		good[0][:HeaderSize], // 无载荷
		mut(func(b []byte) { b[0] ^= 0xFF }),
		mut(func(b []byte) { b[1] = 9 }),
		mut(func(b []byte) { b[2] = 1 }), // flags != 0
		func() []byte { // shardIdx 越界
			b := append([]byte(nil), good[0]...)
			b[22] = 200
			return b
		}(),
		func() []byte { // cipherLen=0
			b := append([]byte(nil), good[0]...)
			for i := 24; i < 28; i++ {
				b[i] = 0
			}
			return b
		}(),
		func() []byte { // blockCount 与 cipherLen/k 不符
			b := append([]byte(nil), good[0]...)
			b[18] = 3
			b[19] = 0
			return b
		}(),
	}
	for i, b := range bad {
		if _, ok := ParseHeader(b); ok {
			t.Errorf("bad[%d] 应被拒", i)
		}
	}
	// 载荷不能超过定长。
	over := append(append([]byte(nil), good[0]...), make([]byte, ShardPayloadSize)...)
	if _, ok := ParseHeader(over); ok {
		t.Error("载荷超长应被拒")
	}
	// 同帧分片头参数不一致 → Feed 报损坏（混帧/篡改）。
	other, _ := Encode(5, 1, bytes.Repeat([]byte{2}, 4000), 8, 2)
	d := NewDecoder()
	if _, err := d.Feed(good[0], time.Unix(1, 0)); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Feed(other[0], time.Unix(1, 0)); err == nil {
		t.Fatal("同 frameSeq 但参数不同的分片应判损坏")
	}
}

func TestDecoderLimitsEvictExpireAndReset(t *testing.T) {
	sealed := bytes.Repeat([]byte{7}, 2000)
	mk := func(seq uint32) [][]byte {
		dg, _ := Encode(1, seq, sealed, 8, 2)
		return dg
	}
	// 在途上限：同时只喂每帧的第一片，超过 maxInFlight 驱逐最老的。
	d := NewDecoder()
	d.SetLimits(2, time.Hour, 0)
	now := time.Unix(100, 0)
	f1, f2, f3 := mk(1), mk(2), mk(3)
	if _, err := d.Feed(f1[0], now); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Feed(f2[0], now); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Feed(f3[0], now); err != nil {
		t.Fatal(err)
	}
	if d.InFlight() != 2 {
		t.Fatalf("在途应被限为 2，实际 %d", d.InFlight())
	}
	// 帧2/帧3 仍在途（帧1 被驱逐）；补齐帧3 的其余分片应能完成并交付。
	for _, b := range f3[1:] {
		c, err := d.Feed(b, now)
		if err != nil {
			t.Fatal(err)
		}
		if c != nil {
			if c.FrameSeq != 3 {
				t.Fatalf("交付了意外帧 seq=%d", c.FrameSeq)
			}
			d.Commit(c.FrameSeq)
		}
	}
	if d.HighWater() != 3 {
		t.Fatalf("帧3 应已交付，highWater=%d", d.HighWater())
	}
	if d.InFlight() > 2 {
		t.Fatalf("在途帧数超限: %d", d.InFlight())
	}
	// 超时清理。
	d2 := NewDecoder()
	d2.SetLimits(4, 500*time.Millisecond, 0)
	if _, err := d2.Feed(f1[0], now); err != nil {
		t.Fatal(err)
	}
	if n := d2.Expire(now.Add(499 * time.Millisecond)); n != 0 {
		t.Fatalf("未超时不应清理: %d", n)
	}
	if n := d2.Expire(now.Add(600 * time.Millisecond)); n != 1 {
		t.Fatalf("超时应清理 1 帧，实际 %d", n)
	}
	// 内存上限：低于一块所需字节时拒绝继续存片并报错。
	d3 := NewDecoder()
	d3.SetLimits(4, time.Hour, 5*ShardPayloadSize)
	dg := mk(1)
	for i := 0; i < 5; i++ {
		if _, err := d3.Feed(dg[i], now); err != nil {
			t.Fatalf("第 %d 片: %v", i, err)
		}
	}
	if _, err := d3.Feed(dg[5], now); err == nil {
		t.Fatal("超过内存上限应报错")
	}
}

// GF(256) 底层：随机数据 + 随机擦除重建。
func TestRSReconstructRandomErasures(t *testing.T) {
	rng := rand.New(rand.NewPCG(11, 12))
	for _, km := range [][2]int{{1, 1}, {4, 4}, {16, 8}, {32, 16}} {
		k, m := km[0], km[1]
		data := make([][]byte, k)
		for i := range data {
			data[i] = make([]byte, ShardPayloadSize)
			for j := range data[i] {
				data[i][j] = byte(rng.Uint32())
			}
		}
		parity := rsEncode(data, m)
		all := append(append([][]byte{}, data...), parity...)
		for trial := 0; trial < 10; trial++ {
			sh := make([][]byte, k+m)
			for i := range all {
				sh[i] = append([]byte(nil), all[i]...)
			}
			// 擦除 m 个任意位置（确保留在 k 个可用片）。
			for _, idx := range rng.Perm(k + m)[:m] {
				sh[idx] = nil
			}
			if !rsReconstruct(sh, k, m) {
				t.Fatalf("k=%d m=%d trial=%d 重建失败", k, m, trial)
			}
			for i := 0; i < k; i++ {
				if !bytes.Equal(sh[i], data[i]) {
					t.Fatalf("k=%d m=%d 数据片 %d 重建不符", k, m, i)
				}
			}
		}
	}
}

// 未通过上层 AEAD 验证的完整分片帧（伪造密文）不推进 high-water；Reject 后合法同号分片
// 仍能重新重组并交付。
func TestDecoderCommitAndReject(t *testing.T) {
	sealed := []byte("legit-ciphertext-bytes")
	mk := func(seq uint32) [][]byte {
		dg, err := Encode(1, seq, sealed, 4, 2)
		if err != nil {
			t.Fatal(err)
		}
		return dg
	}
	d := NewDecoder()
	now := time.Unix(100, 0)
	// 伪造帧 seq=1：整帧可重组，但上层验真失败 → Reject。
	var comp *Completed
	for _, b := range mk(1) {
		c, err := d.Feed(b, now)
		if err != nil {
			t.Fatal(err)
		}
		if c != nil {
			comp = c
		}
	}
	if comp == nil {
		t.Fatal("应能重组出伪造帧（内容尚未认证）")
	}
	d.Reject(1)
	if d.HighWater() != 0 {
		t.Fatalf("未 Commit 不应推进 highWater: %d", d.HighWater())
	}
	// 合法同号帧随后到达（即使只到 k 片）：重新触发重组。
	got := 0
	for _, b := range mk(1)[:4] {
		c, err := d.Feed(b, now)
		if err != nil {
			t.Fatal(err)
		}
		if c != nil {
			got++
			d.Commit(1)
		}
	}
	if got != 1 {
		t.Fatalf("Reject 后合法同号帧应能重新交付，got=%d", got)
	}
	if d.HighWater() != 1 {
		t.Fatalf("Commit 后 highWater=%d", d.HighWater())
	}
	// 已 Commit 的帧重放（完整分片）不再触发交付。
	for _, b := range mk(1) {
		if c, err := d.Feed(b, now); err != nil || c != nil {
			t.Fatalf("重放帧应被丢弃: c=%v err=%v", c, err)
		}
	}
}
