package tools

import (
	"image"
	"image/color"
	"testing"
	"time"
)

func TestXRenderTargetSize(t *testing.T) {
	// 4K -> 1280
	w, h, ok := xrenderTargetSize(3840, 2160, 1280)
	if !ok || w != 1280 || h != 720 {
		t.Fatalf("4K->1280 异常: got=(%d,%d,%v) want=(1280,720,true)", w, h, ok)
	}
	// 不放大
	w, h, ok = xrenderTargetSize(1280, 720, 1920)
	if ok || w != 1280 || h != 720 {
		t.Fatalf("不应放大: got=(%d,%d,%v)", w, h, ok)
	}
	// maxWidth <= 0 不缩放
	w, h, ok = xrenderTargetSize(1920, 1080, 0)
	if ok {
		t.Fatalf("maxWidth=0 不应缩放: got=(%d,%d,%v)", w, h, ok)
	}
}

func TestBlendPremulARGBCursor(t *testing.T) {
	dst := image.NewRGBA(image.Rect(0, 0, 10, 10))
	for y := 0; y < 10; y++ {
		for x := 0; x < 10; x++ {
			dst.SetRGBA(x, y, color.RGBA{R: 100, G: 100, B: 100, A: 255})
		}
	}
	// 2x2 预乘 ARGB 光标：
	// (0,0) 全不透明红: A=255, R=255, G=0, B=0
	// (1,0) 50% 半透明蓝(预乘): A=128, R=0, G=0, B=128
	// (0,1) 全透明: 0
	// (1,1) 越界测试用（放到角落时应被裁剪）
	cur := &x11CursorImage{
		X: 5, Y: 5, XHot: 1, YHot: 1, W: 2, H: 2,
		ARGB: []uint32{
			0xFFFF0000, 0x80000080,
			0x00000000, 0xFF00FF00,
		},
	}
	blendPremulARGBCursor(dst, cur, image.Rect(0, 0, 10, 10))

	// 左上角落在 (5-1, 5-1) = (4, 4)
	if c := dst.RGBAAt(4, 4); c != (color.RGBA{R: 255, G: 0, B: 0, A: 255}) {
		t.Fatalf("(4,4) 全不透明红混合错误: %+v", c)
	}
	// (5,4): out = src + dst*(255-128)/255 ≈ (50, 50, 178)
	c := dst.RGBAAt(5, 4)
	if c.R < 48 || c.R > 52 || c.G < 48 || c.G > 52 || c.B < 176 || c.B > 180 || c.A != 255 {
		t.Fatalf("(5,4) 半透明预乘混合错误: %+v", c)
	}
	// (4,5): 全透明应保持背景色
	if c := dst.RGBAAt(4, 5); c != (color.RGBA{R: 100, G: 100, B: 100, A: 255}) {
		t.Fatalf("(4,5) 全透明不应改变背景: %+v", c)
	}
	// 边缘越界裁剪不能 panic
	curEdge := &x11CursorImage{X: 9, Y: 9, XHot: 0, YHot: 0, W: 2, H: 2, ARGB: cur.ARGB}
	blendPremulARGBCursor(dst, curEdge, image.Rect(0, 0, 10, 10))
}

func TestCompositorThrottleStateMachine(t *testing.T) {
	var th compositorThrottle
	now := time.Now()
	// 正常小脏区不触发降频
	th.observe(false, true, now)
	if th.throttled(now) {
		t.Fatal("初始不应降频")
	}
	// 连续 3 次整屏 damage 且内容未变 → 标记为合成器退化模式
	for i := 0; i < 3; i++ {
		th.observe(true, false, now.Add(time.Duration(i)*20*time.Millisecond))
	}
	// 刚发生过真实变化，1.5s 活跃窗口内仍保持全速
	if th.throttled(now.Add(100 * time.Millisecond)) {
		t.Fatal("真实变化后的活跃窗口内不应降频")
	}
	// 活跃窗口过期后进入降频
	t1 := now.Add(2 * time.Second)
	if !th.throttled(t1) {
		t.Fatal("连续整屏无效 damage 且活跃窗口过期后应进入降频模式")
	}
	// 输入事件唤醒 → 立即退出降频并保持活跃窗口
	th.wake(t1)
	if th.throttled(t1.Add(500 * time.Millisecond)) {
		t.Fatal("输入唤醒后活跃窗口内不应降频")
	}
	// 超过活跃窗口（1.5s）后回到降频
	if !th.throttled(t1.Add(2 * time.Second)) {
		t.Fatal("活跃窗口过期后应重新降频")
	}
}
