//go:build linux

package tools

import (
	"image"

	"github.com/jezek/xgb/render"
	"github.com/jezek/xgb/xproto"
)

// x11Render 利用 XRender 扩展在 X Server / GPU 侧将大分辨率屏幕缩放到目标宽度，
// 再通过 MIT-SHM 读回缩小后的离屏 Pixmap，显著降低 4K 抓屏的内存拷贝与 CPU 缩放耗时。
// 任一步不可用时静默回落整屏 SHM + CPU 缩放。
type x11Render struct {
	tried   bool
	ok      bool
	rootFmt render.Pictformat
	rootPic render.Picture
	rootDep byte

	dstW, dstH int
	dstPixmap  xproto.Pixmap
	dstPic     render.Picture
}

func (b *x11Backend) xrenderInit() bool {
	if b.xr.tried {
		return b.xr.ok
	}
	b.xr.tried = true
	if err := render.Init(b.conn); err != nil {
		return false
	}
	ver, err := render.QueryVersion(b.conn, 0, 11).Reply()
	if err != nil || ver.MajorVersion == 0 && ver.MinorVersion < 6 {
		return false
	}
	setup := xproto.Setup(b.conn)
	scr := setup.DefaultScreen(b.conn)
	pf, err := render.QueryPictFormats(b.conn).Reply()
	if err != nil {
		return false
	}
	var fmtID render.Pictformat
	for _, s := range pf.Screens {
		for _, d := range s.Depths {
			if d.Depth != scr.RootDepth {
				continue
			}
			for _, v := range d.Visuals {
				if v.Visual == scr.RootVisual {
					fmtID = v.Format
					break
				}
			}
			if fmtID != 0 {
				break
			}
		}
		if fmtID != 0 {
			break
		}
	}
	if fmtID == 0 {
		return false
	}
	rootPic, err := render.NewPictureId(b.conn)
	if err != nil {
		return false
	}
	if err := render.CreatePictureChecked(b.conn, rootPic, xproto.Drawable(b.root), fmtID,
		render.CpSubwindowMode, []uint32{xproto.SubwindowModeIncludeInferiors}).Check(); err != nil {
		return false
	}
	b.xr.rootFmt = fmtID
	b.xr.rootPic = rootPic
	b.xr.rootDep = scr.RootDepth
	b.xr.ok = true
	return true
}

func (b *x11Backend) xrenderEnsureDst(w, h int) bool {
	if b.xr.dstPixmap != 0 && b.xr.dstW == w && b.xr.dstH == h {
		return true
	}
	b.xrenderFreeDst()
	pm, err := xproto.NewPixmapId(b.conn)
	if err != nil {
		return false
	}
	if err := xproto.CreatePixmapChecked(b.conn, b.xr.rootDep, pm, xproto.Drawable(b.root), uint16(w), uint16(h)).Check(); err != nil {
		return false
	}
	pic, err := render.NewPictureId(b.conn)
	if err != nil {
		xproto.FreePixmap(b.conn, pm)
		return false
	}
	if err := render.CreatePictureChecked(b.conn, pic, xproto.Drawable(pm), b.xr.rootFmt, 0, nil).Check(); err != nil {
		xproto.FreePixmap(b.conn, pm)
		return false
	}
	b.xr.dstPixmap = pm
	b.xr.dstPic = pic
	b.xr.dstW, b.xr.dstH = w, h
	return true
}

func (b *x11Backend) xrenderFreeDst() {
	if b.conn != nil {
		if b.xr.dstPic != 0 {
			render.FreePicture(b.conn, b.xr.dstPic)
		}
		if b.xr.dstPixmap != 0 {
			xproto.FreePixmap(b.conn, b.xr.dstPixmap)
		}
	}
	b.xr.dstPic = 0
	b.xr.dstPixmap = 0
	b.xr.dstW, b.xr.dstH = 0, 0
}

func (b *x11Backend) xrenderRelease() {
	b.xrenderFreeDst()
	if b.conn != nil && b.xr.rootPic != 0 {
		render.FreePicture(b.conn, b.xr.rootPic)
	}
	b.xr = x11Render{}
}

func toXRenderFixed(v float64) render.Fixed {
	return render.Fixed(int32(v * 65536.0))
}

// xrenderCaptureScaled 在 X Server 侧将 r 缩放到 maxWidth 后读回 RGBA 图像。
func (b *x11Backend) xrenderCaptureScaled(r image.Rectangle, maxWidth int) (*image.RGBA, bool) {
	dstW, dstH, need := xrenderTargetSize(r.Dx(), r.Dy(), maxWidth)
	if !need || !b.xrenderInit() || !b.xrenderEnsureDst(dstW, dstH) {
		return nil, false
	}
	sx := float64(r.Dx()) / float64(dstW)
	sy := float64(r.Dy()) / float64(dstH)
	// XRender Transform 映射目标坐标 (x,y) → 源坐标 (sx*x + r.Min.X, sy*y + r.Min.Y)
	tr := render.Transform{
		Matrix11: toXRenderFixed(sx),
		Matrix13: toXRenderFixed(float64(r.Min.X)),
		Matrix22: toXRenderFixed(sy),
		Matrix23: toXRenderFixed(float64(r.Min.Y)),
		Matrix33: toXRenderFixed(1.0),
	}
	render.SetPictureTransform(b.conn, b.xr.rootPic, tr)
	render.SetPictureFilter(b.conn, b.xr.rootPic, uint16(len("bilinear")), "bilinear", nil)
	render.Composite(b.conn, render.PictOpSrc, b.xr.rootPic, 0, b.xr.dstPic,
		0, 0, 0, 0, 0, 0, uint16(dstW), uint16(dstH))

	img := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	if data, err := b.shmGetImageFrom(xproto.Drawable(b.xr.dstPixmap), 0, 0, uint16(dstW), uint16(dstH)); err == nil {
		swizzleToRGBA(img, data, dstW*4, 2, 1, 0)
		return img, true
	}
	reply, err := xproto.GetImage(b.conn, xproto.ImageFormatZPixmap, xproto.Drawable(b.xr.dstPixmap),
		0, 0, uint16(dstW), uint16(dstH), 0xffffffff).Reply()
	if err != nil || len(reply.Data) < dstW*dstH*4 {
		return nil, false
	}
	swizzleToRGBA(img, reply.Data, dstW*4, 2, 1, 0)
	return img, true
}
