//go:build linux

package tools

import (
	"image"

	"github.com/jezek/xgb/xfixes"
)

// x11Cursor 通过 XFixes GetCursorImage 获取远端光标并叠加到抓屏图像上。
// 扩展不可用时静默跳过，不影响抓屏。
type x11Cursor struct {
	tried bool
	ok    bool
	cache x11CursorImage

	lastBase   *image.RGBA
	lastOut    *image.RGBA
	lastX      int
	lastY      int
	lastSerial uint32
	lastRect   image.Rectangle
}

func (b *x11Backend) cursorInit() bool {
	if b.cur.tried {
		return b.cur.ok
	}
	b.cur.tried = true
	if err := xfixes.Init(b.conn); err != nil {
		return false
	}
	if _, err := xfixes.QueryVersion(b.conn, 4, 0).Reply(); err != nil {
		return false
	}
	b.cur.ok = true
	return true
}

func (b *x11Backend) fetchCursor() *x11CursorImage {
	if !b.cursorInit() {
		return nil
	}
	rep, err := xfixes.GetCursorImage(b.conn).Reply()
	if err != nil || rep.Width == 0 || rep.Height == 0 || len(rep.CursorImage) < int(rep.Width)*int(rep.Height) {
		return nil
	}
	b.cur.cache.X = int(rep.X)
	b.cur.cache.Y = int(rep.Y)
	b.cur.cache.XHot = int(rep.Xhot)
	b.cur.cache.YHot = int(rep.Yhot)
	b.cur.cache.W = int(rep.Width)
	b.cur.cache.H = int(rep.Height)
	if b.cur.cache.Serial != rep.CursorSerial || len(b.cur.cache.ARGB) != len(rep.CursorImage) {
		b.cur.cache.Serial = rep.CursorSerial
		b.cur.cache.ARGB = append(b.cur.cache.ARGB[:0], rep.CursorImage...)
	}
	return &b.cur.cache
}

// overlayCursorHinted 在保留 XDamage 增量提示的前提下叠加远端光标：
// 画面与光标均未变化时零拷贝复用 lastOut（dirty 为空）；光标移动/变形时将新旧光标区域并入 dirty。
func (b *x11Backend) overlayCursorHinted(img, prev *image.RGBA, dirty, screenRect image.Rectangle) (*image.RGBA, *image.RGBA, image.Rectangle) {
	if img == nil {
		return nil, prev, dirty
	}
	cur := b.fetchCursor()
	if cur == nil {
		return img, prev, dirty
	}
	curRect := image.Rect(
		cur.X-cur.XHot-screenRect.Min.X,
		cur.Y-cur.YHot-screenRect.Min.Y,
		cur.X-cur.XHot-screenRect.Min.X+cur.W,
		cur.Y-cur.YHot-screenRect.Min.Y+cur.H,
	).Intersect(img.Bounds())

	cursorSame := b.cur.lastOut != nil &&
		cur.X == b.cur.lastX && cur.Y == b.cur.lastY && cur.Serial == b.cur.lastSerial
	if img == prev && dirty.Empty() && img == b.cur.lastBase && cursorSame {
		return b.cur.lastOut, b.cur.lastOut, image.Rectangle{}
	}

	cp := image.NewRGBA(img.Bounds())
	copy(cp.Pix, img.Pix)
	blendPremulARGBCursor(cp, cur, screenRect)

	prevOut := b.cur.lastOut
	combinedDirty := dirty
	if prevOut != nil && prevOut.Bounds() == cp.Bounds() {
		if prev == b.cur.lastBase {
			if !cursorSame {
				combinedDirty = combinedDirty.Union(b.cur.lastRect).Union(curRect).Intersect(cp.Bounds())
			}
		} else {
			prevOut = nil
			combinedDirty = image.Rectangle{}
		}
	} else {
		prevOut = nil
		combinedDirty = image.Rectangle{}
	}

	b.cur.lastBase = img
	b.cur.lastOut = cp
	b.cur.lastX, b.cur.lastY, b.cur.lastSerial = cur.X, cur.Y, cur.Serial
	b.cur.lastRect = curRect
	return cp, prevOut, combinedDirty
}

// overlayCursor 复制或原地把光标叠加到 img；inPlace=false 时先拷贝副本（保护常驻帧缓冲不被污染）。
func (b *x11Backend) overlayCursor(img *image.RGBA, screenRect image.Rectangle, inPlace bool) *image.RGBA {
	if img == nil {
		return nil
	}
	cur := b.fetchCursor()
	if cur == nil {
		return img
	}
	dst := img
	if !inPlace {
		cp := image.NewRGBA(img.Bounds())
		copy(cp.Pix, img.Pix)
		dst = cp
	}
	blendPremulARGBCursor(dst, cur, screenRect)
	return dst
}
