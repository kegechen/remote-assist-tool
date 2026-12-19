package tools

import (
	"encoding/json"
	"errors"
	"image"
	"math"
	"strings"
	"testing"
)

func TestCaptureRegionValidate(t *testing.T) {
	ok := []CaptureRegion{
		{X: 0, Y: 0, W: 1, H: 1},
		{X: 0.25, Y: 0.5, W: 0.5, H: 0.5},
		{X: 0.9, Y: 0.9, W: 0.1, H: 0.1},
		// 右/下边界因浮点误差略超 1：夹回而不是报错。
		{X: 0.5, Y: 0.5, W: 0.5 + 1e-9, H: 0.5 + 1e-9},
	}
	for i := range ok {
		if err := ok[i].validate(); err != nil {
			t.Errorf("ok[%d]=%+v 不应报错: %v", i, ok[i], err)
		}
	}
	bad := []CaptureRegion{
		{X: -0.1, Y: 0, W: 0.5, H: 0.5},
		{X: 0, Y: -0.1, W: 0.5, H: 0.5},
		{X: 0, Y: 0, W: 0, H: 0.5},
		{X: 0, Y: 0, W: 0.5, H: 0},
		{X: 1, Y: 0, W: 0.1, H: 0.1},
		{X: 0.8, Y: 0, W: 0.3, H: 0.1}, // x+w > 1
		{X: 0, Y: 0.8, W: 0.1, H: 0.3}, // y+h > 1
		{X: math.NaN(), Y: 0, W: 0.5, H: 0.5},
		{X: 0, Y: 0, W: math.Inf(1), H: 0.5},
	}
	for i := range bad {
		if err := bad[i].validate(); err == nil {
			t.Errorf("bad[%d]=%+v 应报错", i, bad[i])
		}
	}
	// 夹取后 w/h 不得变成 0 或负数
	r := CaptureRegion{X: 1 - 1e-9, Y: 0, W: 2e-9, H: 0.5}
	if err := r.validate(); err == nil {
		// 夹取后 w 极小但仍 >0，允许；若被夹成 0 则必须报错。
		if r.W <= 0 {
			t.Fatalf("夹取后 w 应 > 0: %+v", r)
		}
	}
}

func TestCaptureRegionPixelRectAndCrop(t *testing.T) {
	// 100x80 渐变图：每个像素的 R 通道 = x，G 通道 = y，便于核对裁剪结果。
	src := image.NewRGBA(image.Rect(0, 0, 100, 80))
	for y := 0; y < 80; y++ {
		for x := 0; x < 100; x++ {
			o := src.PixOffset(x, y)
			src.Pix[o], src.Pix[o+1], src.Pix[o+2], src.Pix[o+3] = uint8(x), uint8(y), 0, 255
		}
	}
	r := CaptureRegion{X: 0.25, Y: 0.5, W: 0.5, H: 0.5}
	if got := r.pixelRect(src); got != image.Rect(25, 40, 75, 80) {
		t.Fatalf("pixelRect=%v", got)
	}
	dst := cropCaptureRegion(src, r)
	if dst.Bounds() != image.Rect(0, 0, 50, 40) {
		t.Fatalf("裁剪尺寸=%v", dst.Bounds())
	}
	o := dst.PixOffset(0, 0)
	if dst.Pix[o] != 25 || dst.Pix[o+1] != 40 {
		t.Fatalf("左上角像素应为源图 (25,40)，实得 (%d,%d)", dst.Pix[o], dst.Pix[o+1])
	}
	o = dst.PixOffset(49, 39)
	if dst.Pix[o] != 74 || dst.Pix[o+1] != 79 {
		t.Fatalf("右下角像素应为源图 (74,79)，实得 (%d,%d)", dst.Pix[o], dst.Pix[o+1])
	}
	// 整幅区域零拷贝：返回同一指针，且不产生新像素。
	if full := cropCaptureRegion(src, CaptureRegion{X: 0, Y: 0, W: 1, H: 1}); full != src {
		t.Fatal("整幅裁剪应直接返回原图")
	}
	// 极小区域至少 1x1，不能产出空图。
	tiny := cropCaptureRegion(src, CaptureRegion{X: 0.999, Y: 0.999, W: 0.0001, H: 0.0001})
	if tiny.Bounds().Dx() < 1 || tiny.Bounds().Dy() < 1 {
		t.Fatalf("极小区域尺寸=%v", tiny.Bounds())
	}
}

func TestCaptureRegionSubRect(t *testing.T) {
	base := image.Rect(1920, 0, 2920, 800) // 副屏：虚拟桌面坐标非零
	r := CaptureRegion{X: 0.25, Y: 0.5, W: 0.5, H: 0.5}
	if got := r.subRect(base); got != image.Rect(2170, 400, 2670, 800) {
		t.Fatalf("subRect=%v", got)
	}
	// 极小区域也要保证非空，toPixel 才能落到一个真实像素上。
	small := CaptureRegion{X: 0.999, Y: 0.999, W: 0.001, H: 0.001}.subRect(image.Rect(0, 0, 2, 2))
	if small.Empty() {
		t.Fatalf("极小区域映射出了空矩形: %v", small)
	}
	if small.Min.X < 0 || small.Max.X > 2 || small.Min.Y < 0 || small.Max.Y > 2 {
		t.Fatalf("映射越界: %v", small)
	}
}

func TestScreenCaptureRegionAndWindow(t *testing.T) {
	f := &fakeOps{rect: image.Rect(0, 0, 1000, 800)}
	ops := f.ops()
	ops.ListWindows = func() ([]WindowInfo, error) {
		return []WindowInfo{
			{ID: "11", Title: "App", X: 500, Y: 400, W: 500, H: 400},
			{ID: "12", Title: "Min", X: 0, Y: 0, W: 200, H: 100, Minimized: true},
			{ID: "13", Title: "Off", X: 5000, Y: 5000, W: 100, H: 100},
		}, nil
	}
	sc := &ScreenCaptureTool{enabled: true, ops: ops}

	// region 裁剪：0.25/0.5/0.5/0.5 of 1000x800 → 500x400
	out, err := sc.Run(t.Context(), json.RawMessage(`{"region":{"x":0.25,"y":0.5,"w":0.5,"h":0.5}}`), nil)
	if err != nil {
		t.Fatalf("region 裁剪失败: %v", err)
	}
	var r ScreenCaptureResult
	if err := json.Unmarshal(out, &r); err != nil {
		t.Fatal(err)
	}
	// 默认 max_width=1280 > 裁剪宽度，不放大。
	if r.Width != 500 || r.Height != 400 || r.ScreenWidth != 1000 || r.ScreenHeight != 800 {
		t.Fatalf("裁剪尺寸不符: %+v", r)
	}
	if r.Region == nil || r.Region.X != 0.25 || r.Region.H != 0.5 {
		t.Fatalf("未回显 region: %+v", r.Region)
	}
	if len(r.Data) == 0 {
		t.Fatal("裁剪应返回 JPEG 数据")
	}

	// 同一张画面、不同 region：带 since 也不能判成 unchanged（frameKey 里含 region）。
	out2, err := sc.Run(t.Context(), json.RawMessage(`{"region":{"x":0,"y":0,"w":0.5,"h":0.5},"since":`+jsonU64(r.Seq)+`}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	var r2 ScreenCaptureResult
	json.Unmarshal(out2, &r2)
	if r2.Unchanged {
		t.Fatal("换了裁剪区域不应判为未变化")
	}
	if r2.Width != 500 || r2.Height != 400 {
		t.Fatalf("第二个区域尺寸=%dx%d", r2.Width, r2.Height)
	}

	// window：换算成同一归一化区域并回显 window。
	out3, err := sc.Run(t.Context(), json.RawMessage(`{"window":"11"}`), nil)
	if err != nil {
		t.Fatalf("window 裁剪失败: %v", err)
	}
	var r3 ScreenCaptureResult
	json.Unmarshal(out3, &r3)
	if r3.Width != 500 || r3.Height != 400 || r3.Window != "11" {
		t.Fatalf("window 裁剪结果不符: %+v", r3)
	}
	if r3.Region == nil || r3.Region.X != 0.5 || r3.Region.Y != 0.5 {
		t.Fatalf("window 未回显换算出的 region: %+v", r3.Region)
	}

	// 非法组合与非法区域必须报错，且不能抓到图。
	for _, bad := range []string{
		`{"region":{"x":0,"y":0,"w":0.5,"h":0.5},"window":"11"}`,
		`{"region":{"x":0.8,"y":0,"w":0.5,"h":0.5}}`,
		`{"region":{"x":0,"y":0,"w":0,"h":0.5}}`,
		`{"window":"missing"}`,
		`{"window":"12"}`, // 最小化
		`{"window":"13"}`, // 不在该显示器
	} {
		if _, err := sc.Run(t.Context(), json.RawMessage(bad), nil); err == nil {
			t.Errorf("%s 应报错", bad)
		}
	}
}

func TestResolveWindowRegionUnsupported(t *testing.T) {
	ops := &DesktopOps{Bounds: func(int) (image.Rectangle, error) { return image.Rect(0, 0, 100, 100), nil }}
	if _, err := resolveWindowRegion(ops, 0, "1"); !errors.Is(err, ErrWindowUnsupported) {
		t.Fatalf("无 ListWindows 应返回 ErrWindowUnsupported，得到 %v", err)
	}
}

func TestInputRegionCoordinates(t *testing.T) {
	f := &fakeOps{rect: image.Rect(0, 0, 1000, 800)}
	sc := &ScreenCaptureTool{enabled: true, ops: f.ops()}
	// 与 screen_capture 成对：把回显的 region 原样传给 input，坐标相对截图。
	_, err := sc.Run(t.Context(), json.RawMessage(`{"region":{"x":0.25,"y":0.5,"w":0.5,"h":0.5}}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	in := newInputTool(f, true)
	r, err := runInput(t, in, `{"region":{"x":0.25,"y":0.5,"w":0.5,"h":0.5},"events":[{"type":"click","x":0.5,"y":0.5}]}`)
	if err != nil || r.Applied != 1 {
		t.Fatalf("applied=%d err=%v", r.Applied, err)
	}
	// 子矩形 (250,400)-(750,800) → 中心 (500,600)
	got := strings.Join(f.calls, "|")
	if !strings.Contains(got, "mouse:move:500,600::0") || !strings.Contains(got, "mouse:down:500,600:left:0") {
		t.Fatalf("region 坐标映射不符: %s", got)
	}
	// 非法 region 必须整体拒绝，不能有任何注入。
	f2 := &fakeOps{rect: image.Rect(0, 0, 1000, 800)}
	if _, err := runInput(t, newInputTool(f2, true), `{"region":{"x":0.9,"y":0,"w":0.5,"h":0.5},"events":[{"type":"move","x":0,"y":0}]}`); err == nil {
		t.Fatal("非法 region 应报错")
	}
	if len(f2.calls) != 0 {
		t.Fatalf("非法 region 不应有注入: %v", f2.calls)
	}
}

func TestShouldPasteText(t *testing.T) {
	cases := []struct {
		s    string
		want bool
	}{
		{"hello", false},
		{"a b c 123 !@#", false},
		{"123456789012345678901234", false}, // 24 字节以内
		{"1234567890123456789012345", true}, // 25 字节
		{"你好", true},                        // 非 ASCII
		{"line1\nline2", true},              // 多行（即使总长很短）
		{"a\tb", true},                      // 制表
		{"x\r", true},
	}
	for _, c := range cases {
		if got := shouldPasteText(c.s); got != c.want {
			t.Errorf("shouldPasteText(%q)=%v want %v", c.s, got, c.want)
		}
	}
}

// jsonU64 把 uint64 序列化成 JSON 数字（避免浮点丢精度）。
func jsonU64(v uint64) string {
	b, _ := json.Marshal(v)
	return string(b)
}
