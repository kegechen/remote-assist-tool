package tools

import (
	"image"
	"math"
	"time"
)

// xrenderTargetSize 计算 XRender 服务端缩放的目标尺寸（与 scaleToWidth 语义一致：不放大，等比缩放）。
func xrenderTargetSize(srcW, srcH, maxWidth int) (dstW, dstH int, needScale bool) {
	if srcW <= 0 || srcH <= 0 || maxWidth <= 0 || srcW <= maxWidth {
		return srcW, srcH, false
	}
	dstW = maxWidth
	dstH = int(math.Round(float64(srcH) * float64(dstW) / float64(srcW)))
	if dstH < 1 {
		dstH = 1
	}
	return dstW, dstH, true
}

// x11CursorImage 保存从 XFixes GetCursorImage 获取的预乘 ARGB 光标快照。
type x11CursorImage struct {
	X, Y       int
	XHot, YHot int
	W, H       int
	Serial     uint32
	ARGB       []uint32
}

// blendPremulARGBCursor 将预乘 ARGB 光标叠加到 dst 上。
// screenRect 为该显示器在虚拟桌面中的真实物理矩形；当 dst 尺寸小于 screenRect（如 XRender 缩放后）
// 时自动按比例映射光标位置与尺寸，越界像素安全裁剪。
func blendPremulARGBCursor(dst *image.RGBA, cur *x11CursorImage, screenRect image.Rectangle) {
	if dst == nil || cur == nil || cur.W <= 0 || cur.H <= 0 || len(cur.ARGB) < cur.W*cur.H {
		return
	}
	sw, sh := screenRect.Dx(), screenRect.Dy()
	db := dst.Bounds()
	dw, dh := db.Dx(), db.Dy()
	if sw <= 0 || sh <= 0 || dw <= 0 || dh <= 0 {
		return
	}
	scaleX := float64(dw) / float64(sw)
	scaleY := float64(dh) / float64(sh)

	// 光标左上角在显示器局部坐标中的位置
	lx := float64(cur.X-cur.XHot-screenRect.Min.X) * scaleX
	ly := float64(cur.Y-cur.YHot-screenRect.Min.Y) * scaleY
	cw := int(math.Round(float64(cur.W) * scaleX))
	ch := int(math.Round(float64(cur.H) * scaleY))
	if cw < 1 {
		cw = 1
	}
	if ch < 1 {
		ch = 1
	}
	ox := int(math.Round(lx)) + db.Min.X
	oy := int(math.Round(ly)) + db.Min.Y

	for dy := 0; dy < ch; dy++ {
		py := oy + dy
		if py < db.Min.Y || py >= db.Max.Y {
			continue
		}
		sy := dy * cur.H / ch
		if sy >= cur.H {
			sy = cur.H - 1
		}
		for dx := 0; dx < cw; dx++ {
			px := ox + dx
			if px < db.Min.X || px >= db.Max.X {
				continue
			}
			sx := dx * cur.W / cw
			if sx >= cur.W {
				sx = cur.W - 1
			}
			p := cur.ARGB[sy*cur.W+sx]
			a := uint32(p >> 24)
			if a == 0 {
				continue
			}
			sr := uint32((p >> 16) & 0xFF)
			sg := uint32((p >> 8) & 0xFF)
			sb := uint32(p & 0xFF)
			off := dst.PixOffset(px, py)
			if a == 255 {
				dst.Pix[off+0] = uint8(sr)
				dst.Pix[off+1] = uint8(sg)
				dst.Pix[off+2] = uint8(sb)
				dst.Pix[off+3] = 255
				continue
			}
			inv := 255 - a
			dr := sr + (uint32(dst.Pix[off+0])*inv+127)/255
			dg := sg + (uint32(dst.Pix[off+1])*inv+127)/255
			dbv := sb + (uint32(dst.Pix[off+2])*inv+127)/255
			if dr > 255 {
				dr = 255
			}
			if dg > 255 {
				dg = 255
			}
			if dbv > 255 {
				dbv = 255
			}
			dst.Pix[off+0] = uint8(dr)
			dst.Pix[off+1] = uint8(dg)
			dst.Pix[off+2] = uint8(dbv)
			dst.Pix[off+3] = 255
		}
	}
}

const (
	compositorFullDmgStreak = 3
	compositorActiveWindow  = 1500 * time.Millisecond
	compositorIdleInterval  = 200 * time.Millisecond
)

// compositorThrottle 检测合成器（如 ukui-kwin）每帧上报整屏 damage 却无实际像素变化的退化场景，
// 自动进入低频采样；收到输入事件或真实像素变化时立刻恢复全速并维持活跃窗口。
type compositorThrottle struct {
	fullUnchangedStreak int
	degraded            bool
	activeUntil         time.Time
	lastGrabAt          time.Time
}

// observe 在一次抓屏后汇报本帧是否为整屏 damage 以及内容是否发生真实变化。
func (c *compositorThrottle) observe(fullDamage, changed bool, now time.Time) {
	c.lastGrabAt = now
	if changed {
		c.fullUnchangedStreak = 0
		c.activeUntil = now.Add(compositorActiveWindow)
		return
	}
	if fullDamage {
		c.fullUnchangedStreak++
		if c.fullUnchangedStreak >= compositorFullDmgStreak {
			c.degraded = true
		}
	} else {
		c.fullUnchangedStreak = 0
		c.degraded = false
	}
}

// wake 在收到键鼠输入时调用，立即退出低频状态并保持一段活跃期。
func (c *compositorThrottle) wake(now time.Time) {
	c.activeUntil = now.Add(compositorActiveWindow)
}

// throttled 返回当前是否处于低频节流态。
func (c *compositorThrottle) throttled(now time.Time) bool {
	if !c.degraded {
		return false
	}
	return !now.Before(c.activeUntil)
}

// shouldSkipGrab 返回在低频节流态下距上次抓取是否尚未到 compositorIdleInterval。
func (c *compositorThrottle) shouldSkipGrab(now time.Time) bool {
	if !c.throttled(now) {
		return false
	}
	return !c.lastGrabAt.IsZero() && now.Sub(c.lastGrabAt) < compositorIdleInterval
}
