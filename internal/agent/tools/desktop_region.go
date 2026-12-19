package tools

import (
	"errors"
	"fmt"
	"image"
	"math"
)

// CaptureRegion 归一化裁剪区域：x/y/w/h 都是相对所选显示器画面的比例（0..1），
// 与 input 事件坐标同一语义，便于「截哪里就点哪里」。
type CaptureRegion struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	W float64 `json:"w"`
	H float64 `json:"h"`
}

// validate 校验裁剪区域，并把因浮点误差略超 1 的右/下边界夹回（不算非法）。
func (r *CaptureRegion) validate() error {
	for _, v := range []float64{r.X, r.Y, r.W, r.H} {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return errors.New("values must be finite numbers")
		}
	}
	if r.X < 0 || r.Y < 0 {
		return errors.New("x/y must be >= 0")
	}
	if r.X >= 1 || r.Y >= 1 {
		return errors.New("x/y must be < 1")
	}
	if r.W <= 0 || r.H <= 0 {
		return errors.New("w/h must be > 0")
	}
	const eps = 1e-6
	if r.X+r.W > 1 {
		if r.X+r.W > 1+eps {
			return errors.New("x+w must be <= 1")
		}
		r.W = 1 - r.X
	}
	if r.Y+r.H > 1 {
		if r.Y+r.H > 1+eps {
			return errors.New("y+h must be <= 1")
		}
		r.H = 1 - r.Y
	}
	if r.W <= 0 || r.H <= 0 {
		return errors.New("region is empty")
	}
	return nil
}

// key 用于 frameCache 的 frameKey：不同区域各自一份变化检测状态，不能互相冒充。
func (r CaptureRegion) key() string {
	return fmt.Sprintf("%.6f,%.6f,%.6f,%.6f", r.X, r.Y, r.W, r.H)
}

// pixelRect 把归一化区域换算成 src 像素矩形：起点向下取整、终点向上取整（宁可多含一个像素
// 也不要把目标像素切掉），至少 1x1，并夹在图像边界内。
func (r CaptureRegion) pixelRect(src *image.RGBA) image.Rectangle {
	sb := src.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	x0 := sb.Min.X + int(math.Floor(r.X*float64(sw)))
	y0 := sb.Min.Y + int(math.Floor(r.Y*float64(sh)))
	x1 := sb.Min.X + int(math.Ceil((r.X+r.W)*float64(sw)))
	y1 := sb.Min.Y + int(math.Ceil((r.Y+r.H)*float64(sh)))
	if x0 < sb.Min.X {
		x0 = sb.Min.X
	}
	if y0 < sb.Min.Y {
		y0 = sb.Min.Y
	}
	if x1 > sb.Max.X {
		x1 = sb.Max.X
	}
	if y1 > sb.Max.Y {
		y1 = sb.Max.Y
	}
	if x1 <= x0 {
		if x0+1 <= sb.Max.X {
			x1 = x0 + 1
		} else {
			x0 = x1 - 1
		}
	}
	if y1 <= y0 {
		if y0+1 <= sb.Max.Y {
			y1 = y0 + 1
		} else {
			y0 = y1 - 1
		}
	}
	return image.Rect(x0, y0, x1, y1)
}

// subRect 把归一化区域映射到物理矩形 r0 内的子矩形（input 的 region 语义：事件坐标
// 相对该子矩形）。至少 1x1，四舍五入到像素边界。
func (r CaptureRegion) subRect(r0 image.Rectangle) image.Rectangle {
	x0 := r0.Min.X + int(math.Round(r.X*float64(r0.Dx())))
	y0 := r0.Min.Y + int(math.Round(r.Y*float64(r0.Dy())))
	x1 := r0.Min.X + int(math.Round((r.X+r.W)*float64(r0.Dx())))
	y1 := r0.Min.Y + int(math.Round((r.Y+r.H)*float64(r0.Dy())))
	if x1 <= x0 {
		x1 = x0 + 1
	}
	if y1 <= y0 {
		y1 = y0 + 1
	}
	if x1 > r0.Max.X {
		x1 = r0.Max.X
	}
	if y1 > r0.Max.Y {
		y1 = r0.Max.Y
	}
	if x0 >= x1 {
		x0 = x1 - 1
	}
	if y0 >= y1 {
		y0 = y1 - 1
	}
	return image.Rect(x0, y0, x1, y1)
}

// cropCaptureRegion 拷出裁剪后的新图（不与 src 共享底层像素，Bounds().Min 恒为 (0,0)，与其余
// 图像处理函数「从 Pix[0] 起按行」的假设一致）。没有真正裁掉像素时直接返回 src，零拷贝。
func cropCaptureRegion(src *image.RGBA, r CaptureRegion) *image.RGBA {
	sb := src.Bounds()
	rect := r.pixelRect(src)
	if rect == sb {
		return src
	}
	w, h := rect.Dx(), rect.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		so := src.PixOffset(rect.Min.X, rect.Min.Y+y)
		copy(dst.Pix[y*dst.Stride:y*dst.Stride+w*4], src.Pix[so:so+w*4])
	}
	return dst
}

// resolveWindowRegion 把顶层窗口（id 取自 list_windows）换算成相对所选显示器的归一化区域。
// 窗口部分在屏外/跨屏时只取与显示器相交的部分；最小化或完全不在该显示器内直接报错。
func resolveWindowRegion(ops *DesktopOps, display int, id string) (CaptureRegion, error) {
	if ops.ListWindows == nil || ops.Bounds == nil {
		return CaptureRegion{}, ErrWindowUnsupported
	}
	dr, err := ops.Bounds(display)
	if err != nil {
		return CaptureRegion{}, fmt.Errorf("display bounds: %w", err)
	}
	if dr.Dx() <= 0 || dr.Dy() <= 0 {
		return CaptureRegion{}, errors.New("invalid display bounds")
	}
	wins, err := ops.ListWindows()
	if err != nil {
		return CaptureRegion{}, err
	}
	for _, w := range wins {
		if w.ID != id {
			continue
		}
		if w.Minimized {
			return CaptureRegion{}, fmt.Errorf("window %s is minimized (focus it first)", id)
		}
		ir := image.Rect(w.X, w.Y, w.X+w.W, w.Y+w.H).Intersect(dr)
		if ir.Empty() {
			return CaptureRegion{}, fmt.Errorf("window %s is not on display %d", id, display)
		}
		r := CaptureRegion{
			X: float64(ir.Min.X-dr.Min.X) / float64(dr.Dx()),
			Y: float64(ir.Min.Y-dr.Min.Y) / float64(dr.Dy()),
			W: float64(ir.Dx()) / float64(dr.Dx()),
			H: float64(ir.Dy()) / float64(dr.Dy()),
		}
		if err := r.validate(); err != nil {
			return CaptureRegion{}, fmt.Errorf("window %s region: %w", id, err)
		}
		return r, nil
	}
	return CaptureRegion{}, fmt.Errorf("window not found: %s (call list_windows first; ids are only valid within the same session)", id)
}
