package tools

import (
	"encoding/binary"
	"image"
	"sync"
	"time"
)

// 帧无变化检测：对整幅捕获图做快速哈希（按行并行，64 位字一次处理），成本约 1~3ms，
// 远小于缩放 + JPEG 编码（几十 ms）。同一显示器的哈希与编码参数缓存在 frameCache 里，
// 请求带 since（上一帧的 seq）且画面和参数都没变时，直接返回很小的 {unchanged:true,seq}。
//
// seq 的语义：标识「某显示器 + 某组编码参数下的某个画面内容」。画面哈希或编码参数一变就递增，
// 所以 since==当前 seq 就意味着对端手里的那一帧与现在要发的完全一致；
// 任何不匹配（重启后 seq 不同、参数变了、画面变了）都回完整帧，不会出现错误的“未变化”。

// frameHash 对整幅 RGBA 图按行并行哈希。每行独立哈希后再顺序合并，结果与并行度无关（稳定）。
func frameHash(img *image.RGBA) uint64 {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return 0
	}
	rows := make([]uint64, h)
	rowBytes := w * 4
	parallelRows(h, 32, func(lo, hi int) {
		for y := lo; y < hi; y++ {
			off := y * img.Stride
			rows[y] = hashRow(img.Pix[off : off+rowBytes])
		}
	})
	const prime = 1099511628211
	sum := uint64(14695981039346656037) ^ uint64(w)<<32 ^ uint64(h)
	for _, r := range rows {
		sum = (sum ^ r) * prime
		sum ^= sum >> 29
	}
	return sum
}

// hashRow 以 8 字节为单位做乘法混合；两条独立的累加链减少乘法延迟的串行依赖。
func hashRow(p []byte) uint64 {
	const (
		m1 = 0x9E3779B97F4A7C15
		m2 = 0xC2B2AE3D27D4EB4F
	)
	var a, c uint64 = 0x243F6A8885A308D3, 0x13198A2E03707344
	i := 0
	for ; i+16 <= len(p); i += 16 {
		a = (a ^ binary.LittleEndian.Uint64(p[i:])) * m1
		a ^= a >> 32
		c = (c ^ binary.LittleEndian.Uint64(p[i+8:])) * m2
		c ^= c >> 32
	}
	for ; i < len(p); i++ {
		a = (a ^ uint64(p[i])) * m1
	}
	return a ^ (c << 1) ^ (c >> 63)
}

// frameKey 某显示器的编码参数；参数变了对端手里的旧帧就不能代替新帧。
// region 是归一化裁剪区域的 key（整屏为空）：不同裁剪区域各自一份状态，不能互相冒充。
type frameKey struct {
	display, maxWidth, quality int
	region                     string
}

type frameState struct {
	hash    uint64
	key     frameKey
	seq     uint64
	tracker *tileTracker // 块级变化记录，供增量帧使用
	src     *image.RGBA  // tracker.grid 对应的图像（用来核对 CaptureHint 的 prev）
}

// frameCache 每个显示器缓存最近一次的哈希、参数与 seq。
type frameCache struct {
	mu   sync.Mutex
	last map[int]*frameState
	next uint64
}

// frameCaches 记录所有活跃的抓屏缓存，供空闲回收时统一释放整帧图像（4K 单屏约 33MB）。
var frameCaches sync.Map // *frameCache → struct{}

func newFrameCache() *frameCache {
	// seq 起点取启动时刻的毫秒数：被控端重启后不会与旧 seq 撞上（撞上则可能误判“未变化”）。
	c := &frameCache{last: map[int]*frameState{}, next: uint64(time.Now().UnixMilli())}
	frameCaches.Store(c, struct{}{})
	return c
}

// release 丢弃缓存里所有显示器状态（含整帧 src 与块记录）。下次请求按整帧重新建立。
func (c *frameCache) release() {
	c.mu.Lock()
	c.last = map[int]*frameState{}
	c.mu.Unlock()
}

// close 释放缓存并从全局 frameCaches 注销，供短生命周期桌面流退出时调用，防止指针永久泄漏。
func (c *frameCache) close() {
	c.release()
	frameCaches.Delete(c)
}

// releaseAllFrameCaches 清空所有活跃缓存的整帧引用，让空闲时被控端内存回落。
func releaseAllFrameCaches() {
	frameCaches.Range(func(k, _ any) bool {
		if c, ok := k.(*frameCache); ok && c != nil {
			c.release()
		}
		return true
	})
}

// checkDelta 与 check 同义，另外维护块级变化记录：
// 返回 region/delta=true 表示对端（持有 since 对应的画面）只需要源图里 region 这块区域的新内容。
func (c *frameCache) checkDelta(k frameKey, g *tileGrid, src *image.RGBA, since uint64) (seq uint64, unchanged bool, region image.Rectangle, delta bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.last[k.display]
	if st != nil && st.hash == g.total && st.key == k {
		if since != 0 && since == st.seq {
			return st.seq, true, image.Rectangle{}, false
		}
		region, delta = st.tracker.regionSince(since)
		return st.seq, false, region, delta
	}
	c.next++
	if st == nil || st.key != k {
		st = &frameState{key: k, tracker: &tileTracker{}}
		c.last[k.display] = st
	}
	st.hash, st.seq, st.src = g.total, c.next, src
	st.tracker.push(c.next, g)
	region, delta = st.tracker.regionSince(since)
	return c.next, false, region, delta
}

// gridFor 计算 img 的块哈希。prev 非空且正是当前缓存哈希所对应的那幅图像时，只重算 dirty 覆盖的块，
// dirty 为空则直接复用；否则整幅重算。（并发下缓存可能已被别的请求更新，此时 src 对不上，自然退回整幅。）
func (c *frameCache) gridFor(k frameKey, img, prev *image.RGBA, dirty image.Rectangle) *tileGrid {
	if prev != nil {
		c.mu.Lock()
		var old *tileGrid
		if st := c.last[k.display]; st != nil && st.key == k && st.src == prev && st.tracker != nil {
			old = st.tracker.grid
		}
		c.mu.Unlock()
		if old != nil {
			return computeTilesHinted(img, old, dirty)
		}
	}
	return computeTiles(img)
}
