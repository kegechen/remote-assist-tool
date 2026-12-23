package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"strings"
	"time"

	"github.com/remote-assist/tool/internal/agent"
)

// 远程桌面：screen_capture（取屏幕 JPEG）与 input（注入鼠标键盘）。
// 平台相关的捕获/注入由 DesktopOps 抽象，Windows 见 desktop_windows.go，其他平台暂不支持。

const (
	desktopDefaultMaxWidth = 1280
	desktopMinMaxWidth     = 160
	desktopDefaultQuality  = 60
	// desktopCaptureDefaultQuality screen_capture 的默认 JPEG 质量。比推流默认的 60 高：
	// Agent 读图以文字为主，q60 的字边已明显发糊；截图是一次性调用，多几十 KB 值得。
	desktopCaptureDefaultQuality = 80
	// desktopMaxJPEGBytes 单帧 JPEG 上限。relay 单条消息上限 4 MiB，base64 后膨胀约 1/3，
	// 这里留足余量；超限时自动降质量重编。
	desktopMaxJPEGBytes = 1 << 20
	desktopMaxEvents    = 200
	// desktopMaxTextLen 单次 text 事件的 UTF-8 字节上限。长文本走剪贴板粘贴，不再
	// 逐字 SendInput，上限从 4 KiB 提上来才能真的粘贴长段代码/日志。
	desktopMaxTextLen = 64 * 1024
)

// ErrDesktopDisabled 对端未用 --enable-desktop 启动时返回。
var ErrDesktopDisabled = errors.New("desktop_disabled: share 端未启用远程桌面，需被控端带 --enable-desktop 重新启动 share")

// ErrDesktopUnsupported 当前平台没有捕获/注入实现。
var ErrDesktopUnsupported = errors.New("desktop_unsupported: 当前平台暂不支持远程桌面")

// ErrSASUnsupported 对端平台无法发送 Ctrl+Alt+Del（只有 Windows 支持）。
var ErrSASUnsupported = errors.New("sas_unsupported: 对端不是 Windows，无法发送 Ctrl+Alt+Del")

// ErrLockUnsupported 对端平台没有投递锁屏的实现（Linux 需在远端用 loginctl 等方式）。
var ErrLockUnsupported = errors.New("lock_unsupported: 对端系统无法通过远程会话投递锁屏")

// DesktopOps 平台后端。所有坐标均为物理像素（虚拟桌面坐标系）。
type DesktopOps struct {
	// Displays 返回显示器个数（主显示器为 0）。
	Displays func() (int, error)
	// Capture 抓取指定显示器整屏，返回图像及其在虚拟桌面中的矩形。
	Capture func(display int) (*image.RGBA, image.Rectangle, error)
	// CaptureHint 可选：同 Capture，另返回本幅所基于的上一幅图像 prev 及相对 prev 的变化区域 dirty（图像坐标），
	// 让调用方只重算变化部分的哈希；prev 为 nil 表示没有提示。返回的图像不得被调用方或后端再修改。
	CaptureHint func(display int) (img *image.RGBA, r image.Rectangle, prev *image.RGBA, dirty image.Rectangle, err error)
	// CaptureScaledHint 可选：在 CaptureHint 基础上接收目标 maxWidth，允许后端（如 Linux XRender）
	// 在服务端直接缩放后再读回像素；r 仍为显示器真实物理矩形。
	CaptureScaledHint func(display, maxWidth int) (img *image.RGBA, r image.Rectangle, prev *image.RGBA, dirty image.Rectangle, err error)
	// Bounds 返回指定显示器在虚拟桌面中的矩形。
	Bounds func(display int) (image.Rectangle, error)
	// Mouse kind: move | down | up | wheel；button: left|right|middle；wheel 用 delta（>0 向下滚）。
	Mouse func(kind string, x, y int, button string, delta int) error
	// Key 按浏览器 KeyboardEvent.key 命名（Enter、ArrowLeft、F5、a ...）。
	Key func(key string, up bool) error
	// Text 直接输入一段 Unicode 文本。
	Text func(s string) error
	// SAS 发送 Ctrl+Alt+Del（安全注意序列）。普通按键注入伪造不出来，
	// 各平台按自己的系统接口实现；不支持的平台在构造时留空。
	SAS func() error
	// Lock 锁屏。用系统调用投递（Windows LockWorkStation / macOS Ctrl+Cmd+Q），
	// 不像 SAS 那样受策略与 LocalSystem 令牌限制；不支持的平台留空。
	Lock func() error
	// Cursor 可选：返回指定显示器最近一次光标采样（显示器本地物理像素 + 是否可见）。
	// 只有能独立拿到光标、且不会把它烧进像素的平台才实现（目前仅 Windows DXGI）。
	// 平台留空或返回 ok=false 时，推流不发独立光标帧，前端保持现状（不画指针）。
	// Cursor 采样该显示器上指针的位置（显示器本地物理像素）与可见性，连同该显示器的
	// 物理尺寸（cursorW/H），供前端把物理坐标换算到缩放画布。ok=false 表示尚无采样。
	Cursor func(display int) (x, y int32, visible bool, cursorW, cursorH int, ok bool)
	// CursorShape 可选：返回指定显示器当前光标形状（RGBA 位图 + 热点），供推流发 v2 光标帧。
	// 留空或 ok=false 时退化为 v1 帧（只有坐标，前端画默认箭头）；目前仅 Windows DXGI 实现。
	CursorShape func(display int) (CursorShapeInfo, bool)
	// CursorShapeHash 可选：零拷贝返回当前光标形状哈希（与 shapeHashOf 一致）与热点坐标，
	// 供 60Hz 光标采样在形状未变时跳过 RGBA 位图深拷贝与重复 FNV 哈希计算。
	CursorShapeHash func(display int) (hash uint64, hotX, hotY int16, hasShape bool)
	// ListWindows 枚举当前桌面上的可见顶层窗口（有标题、非工具窗口）。坐标一律为
	// 虚拟桌面物理像素。平台未实现时留空，对应工具返回 desktop_unsupported。
	ListWindows func() ([]WindowInfo, error)
	// FocusWindow 把指定窗口（ID 取自 ListWindows）切到前台。平台未实现时留空。
	// 只保证「同一会话内由 ListWindows 返回的 ID 可被 FocusWindow 使用」，不承诺跨重启稳定。
	FocusWindow func(id string) error
	// Env 可选：当前图形会话环境，返回 "interactive" / "locked" / "headless"；判断不出时
	// 返回空串（结果里省略该字段）。用于把锁屏/无头从「抓屏失败」里区分出来。
	Env func() string
}

// envState 返回后端报告的环境状态（"interactive"/"locked"/"headless"），未知时为空。
func (o *DesktopOps) envState() string {
	if o == nil || o.Env == nil {
		return ""
	}
	return o.Env()
}

// 长轮询参数：单次最长等待、等待期间的最小重查间隔。
const (
	desktopMaxWaitMS = 2000
	desktopWaitPoll  = 6 * time.Millisecond
	// desktopWaitPollNoHint 给没有 CaptureHint 的平台（Windows/macOS）用：这类平台每轮
	// 都是整幅抓屏 + 整幅块哈希，间隔太小会在画面静止时把被控端 CPU 拉高；静止后还会
	// 继续按轮次退避到 desktopWaitPollIdleMax。
	desktopWaitPollNoHint  = 50 * time.Millisecond
	desktopWaitPollIdleMax = 200 * time.Millisecond
)

// ---------- screen_capture ----------

type ScreenCaptureArgs struct {
	Display  int `json:"display,omitempty"`
	MaxWidth int `json:"max_width,omitempty"`
	Quality  int `json:"quality,omitempty"`
	// Region 只截取所选显示器的这一块（归一化 0..1，与 input 事件坐标同一语义）。
	// 与 Window 互斥。
	Region *CaptureRegion `json:"region,omitempty"`
	// Window 只截取该顶层窗口（id 取自 list_windows；仅保证同会话内有效）。
	// 返回的 Width/Height 是窗口（与显示器相交部分）的尺寸；与 Region 互斥。
	Window string `json:"window,omitempty"`
	// Since 上一帧返回的 seq（可选）。画面与编码参数都没变时只回 {unchanged:true,seq}，不编码不传 JPEG。
	// 旧版调用方不传，行为不变。
	Since uint64 `json:"since,omitempty"`
	// Delta 允许只返回相对 since 变化的区域（增量帧）。旧版调用方不传，永远收到整帧。
	Delta bool `json:"delta,omitempty"`
	// Wait 长轮询：带 since 且画面没变时，服务端最多等 Wait 毫秒（上限 2000），一有变化立即返回，
	// 省掉“反复空轮询”的往返与间隔，降低延迟。旧版服务端忽略此字段（立即返回 unchanged）。
	Wait int `json:"wait,omitempty"`
}

type ScreenCaptureResult struct {
	Format       string `json:"format"`
	Width        int    `json:"width"`         // 返回图像宽
	Height       int    `json:"height"`        // 返回图像高
	ScreenWidth  int    `json:"screen_width"`  // 真实屏幕宽（物理像素）
	ScreenHeight int    `json:"screen_height"` // 真实屏幕高
	Displays     int    `json:"displays"`
	Data         []byte `json:"data,omitempty"` // JPEG，JSON 中为 base64；unchanged 时省略
	// 以下为可选新增字段，旧前端忽略即可：
	Seq       uint64 `json:"seq,omitempty"`       // 画面内容版本号，下次请求可作为 since 带回
	Unchanged bool   `json:"unchanged,omitempty"` // true 表示与 since 对应的帧完全一致，无 data
	// 增量帧：Delta=true 时 Data 只是整幅画面里 (X,Y) 起、Width x Height 的一块，整幅尺寸为 CanvasW x CanvasH。
	Waited  bool `json:"waited,omitempty"`  // 服务端支持长轮询（请求带了 wait 时回传）
	WaitMS  int  `json:"wait_ms,omitempty"` // 本次实际等待毫秒数，前端据此把等待时间从网络时延里剔除
	Delta   bool `json:"delta,omitempty"`
	X       int  `json:"x,omitempty"`
	Y       int  `json:"y,omitempty"`
	CanvasW int  `json:"canvas_w,omitempty"`
	CanvasH int  `json:"canvas_h,omitempty"`
	// Region 是本次实际生效的裁剪区域（归一化，相对所选显示器）。未裁剪时省略。
	// 调 input 时把这个 region 原样带上，事件坐标就是相对这张截图的。
	Region *CaptureRegion `json:"region,omitempty"`
	// Window 是请求里带的窗口 id（仅回显）。
	Window string `json:"window,omitempty"`
	ProcMS int    `json:"proc_ms"` // 被控端处理耗时（抓屏+缩放+编码），前端据此把它从网络时延里剔除
}

type ScreenCaptureTool struct {
	enabled bool
	ops     *DesktopOps
	frames  *frameCache
}

func NewScreenCapture(enabled bool) *ScreenCaptureTool {
	// 不在构造时创建后端：未启用时零开销，启用后也等到首次调用再初始化。
	return &ScreenCaptureTool{enabled: enabled, frames: newFrameCache()}
}

func (t *ScreenCaptureTool) Name() string { return "screen_capture" }

func (t *ScreenCaptureTool) Run(ctx context.Context, raw json.RawMessage, _ agent.StreamSink) (json.RawMessage, error) {
	if !t.enabled {
		return nil, ErrDesktopDisabled
	}
	ops := t.ops
	if ops == nil {
		ops = lazyDesktopOps()
	}
	if ops == nil {
		return nil, ErrDesktopUnsupported
	}
	defer touchDesktopIdle()
	var a ScreenCaptureArgs
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, fmt.Errorf("invalid args: %w", err)
		}
	}
	if a.Display < 0 {
		return nil, errors.New("invalid args: display must be >= 0")
	}
	if a.MaxWidth == 0 {
		a.MaxWidth = desktopDefaultMaxWidth
	}
	if a.MaxWidth < desktopMinMaxWidth {
		a.MaxWidth = desktopMinMaxWidth
	}
	if a.Quality == 0 {
		a.Quality = desktopCaptureDefaultQuality
	}
	if a.Quality < 1 || a.Quality > 100 {
		return nil, errors.New("invalid args: quality must be 1..100")
	}
	if a.Region != nil && a.Window != "" {
		return nil, errors.New("invalid args: region and window are mutually exclusive")
	}
	var region *CaptureRegion
	if a.Region != nil {
		r := *a.Region
		if err := r.validate(); err != nil {
			return nil, fmt.Errorf("invalid args: region: %w", err)
		}
		region = &r
	}
	if a.Window != "" {
		r, err := resolveWindowRegion(ops, a.Display, a.Window)
		if err != nil {
			return nil, err
		}
		region = &r
	}
	regionKey := ""
	if region != nil {
		regionKey = region.key()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if t.frames == nil { // 兼容直接构造 ScreenCaptureTool{} 的用法（测试）
		t.frames = newFrameCache()
	}
	fk := frameKey{a.Display, a.MaxWidth, a.Quality, regionKey}
	// 负数表示「不等待」，按 0 处理；不能钳到上限，否则传 wait:-1 的调用方会被挂起 2 秒。
	if a.Wait < 0 {
		a.Wait = 0
	} else if a.Wait > desktopMaxWaitMS {
		a.Wait = desktopMaxWaitMS
	}
	var (
		img, prevImg   *image.RGBA
		rect, dirty    image.Rectangle
		tm             *desktopTrace
		began          time.Time
		n              int
		seq            uint64
		same, canDelta bool
		reg            image.Rectangle
		waited         bool // 是否真的进入过长轮询等待（since==0 时从不等待）
		idleRounds     int  // 无 CaptureHint 平台上连续未变化的轮数，用于退避
	)
	t0 := time.Now()
	deadline := t0.Add(time.Duration(a.Wait) * time.Millisecond)
	for {
		wakeCh := desktopInputSignal()
		tm = newDesktopTrace()
		began = time.Now()
		var err error
		if region == nil && ops.CaptureScaledHint != nil {
			img, rect, prevImg, dirty, err = ops.CaptureScaledHint(a.Display, a.MaxWidth)
		} else if ops.CaptureHint != nil {
			img, rect, prevImg, dirty, err = ops.CaptureHint(a.Display)
		} else {
			img, rect, err = ops.Capture(a.Display)
		}
		if err != nil {
			if env := ops.envState(); env != "" && env != "interactive" {
				return nil, fmt.Errorf("capture failed (env=%s): %w", env, err)
			}
			return nil, fmt.Errorf("capture failed: %w", err)
		}
		if region != nil {
			// 裁剪之后与整屏 prevImg/dirty 不再同一坐标系：退回整幅哈希（frameKey 已带
			// region，换区域会重置变化检测状态，不会用旧区域的状态冒充新区域）。
			img = cropCaptureRegion(img, *region)
			prevImg = nil
			dirty = image.Rectangle{}
		}
		tm.mark("capture")
		n = 1
		if ops.Displays != nil {
			if c, e := ops.Displays(); e == nil && c > 0 {
				n = c
			}
		}
		tm.mark("displays")
		// 画面无变化检测：哈希捕获图（含鼠标指针，指针移动会改变画面），未变化时跳过缩放与编码。
		grid := t.frames.gridFor(fk, img, prevImg, dirty)
		seq, same, reg, canDelta = t.frames.checkDelta(fk, grid, img, a.Since)
		tm.mark("hash")
		// 长轮询：画面没变且还没到期就等一会儿再看，轮询间隔随单次耗时自适应，避免在抓屏昂贵的平台上空转。
		if !same || a.Wait <= 0 || a.Since == 0 || !time.Now().Before(deadline) {
			break
		}
		poll := 2 * time.Since(began)
		pollMin := desktopWaitPoll
		if ops.CaptureHint == nil && ops.CaptureScaledHint == nil {
			// 无 CaptureHint：每轮整幅抓屏 + 整幅哈希，静止时按轮次退避，降低空转 CPU。
			pollMin = desktopWaitPollNoHint
			if idleRounds > 0 {
				backoff := pollMin * time.Duration(idleRounds+1)
				if backoff > desktopWaitPollIdleMax {
					backoff = desktopWaitPollIdleMax
				}
				if backoff > poll {
					poll = backoff
				}
			}
		}
		if poll < pollMin {
			poll = pollMin
		}
		idleRounds++
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-wakeCh:
			timer.Stop()
			idleRounds = 0
			waited = true
		case <-timer.C:
			waited = true
		}
	}
	waitMS := int(began.Sub(t0).Milliseconds())
	if same {
		res, err := json.Marshal(ScreenCaptureResult{
			Format: "jpeg", ScreenWidth: rect.Dx(), ScreenHeight: rect.Dy(), Displays: n,
			Seq: seq, Unchanged: true, ProcMS: int(time.Since(began).Milliseconds()),
			Waited: waited, WaitMS: waitMS, Region: region, Window: a.Window,
		})
		tm.flush(len(res))
		return res, err
	}
	if a.Delta && canDelta {
		sw, sh := img.Bounds().Dx(), img.Bounds().Dy()
		dw, dh := scaledSize(sw, sh, a.MaxWidth)
		if dr := srcRectToDst(reg, sw, sh, dw, dh); !dr.Empty() && deltaWorth(dr, dw, dh) {
			part := scaleRect(img, dw, dh, dr)
			tm.mark("scale")
			data, err := encodeJPEGCapped(part, a.Quality, desktopMaxJPEGBytes)
			if err != nil {
				return nil, err
			}
			tm.mark("jpeg")
			res, err := json.Marshal(ScreenCaptureResult{
				Format: "jpeg", Width: dr.Dx(), Height: dr.Dy(), ScreenWidth: rect.Dx(), ScreenHeight: rect.Dy(),
				Displays: n, Data: data, Seq: seq, ProcMS: int(time.Since(began).Milliseconds()),
				Waited: waited, WaitMS: waitMS, Delta: true, X: dr.Min.X, Y: dr.Min.Y, CanvasW: dw, CanvasH: dh,
				Region: region, Window: a.Window,
			})
			tm.mark("json")
			tm.flush(len(res))
			return res, err
		}
	}
	out := scaleToWidth(img, a.MaxWidth)
	tm.mark("scale")
	data, err := encodeJPEGCapped(out, a.Quality, desktopMaxJPEGBytes)
	if err != nil {
		return nil, err
	}
	tm.mark("jpeg")
	res, err := json.Marshal(ScreenCaptureResult{
		Format: "jpeg", Width: out.Bounds().Dx(), Height: out.Bounds().Dy(),
		ScreenWidth: rect.Dx(), ScreenHeight: rect.Dy(), Displays: n, Data: data,
		Seq: seq, ProcMS: int(time.Since(began).Milliseconds()),
		Waited: waited, WaitMS: waitMS, Region: region, Window: a.Window,
	})
	tm.mark("json")
	tm.flush(len(res))
	return res, err
}

func encodeJPEGAny(img image.Image, q int) ([]byte, error) {
	if rgba, ok := img.(*image.RGBA); ok {
		return encodeJPEG(rgba, q)
	}
	return encodeJPEGSingle(img, q)
}

// encodeJPEGCapped 编码为 JPEG；超过 limit 时逐步降质量，直到不超限或到最低质量。
func encodeJPEGCapped(img image.Image, quality, limit int) ([]byte, error) {
	for q := quality; ; q -= 15 {
		if q < 10 {
			q = 10
		}
		data, err := encodeJPEGAny(img, q)
		if err != nil {
			return nil, err
		}
		if len(data) <= limit || q == 10 {
			if len(data) > limit {
				return nil, fmt.Errorf("frame too large: %d bytes even at quality %d", len(data), q)
			}
			return data, nil
		}
	}
}

// ---------- input ----------

type InputEvent struct {
	Type   string  `json:"type"`
	X      float64 `json:"x,omitempty"` // 0..1，相对该显示器左上角
	Y      float64 `json:"y,omitempty"`
	Button string  `json:"button,omitempty"`
	DY     int     `json:"dy,omitempty"` // wheel：>0 向下
	Key    string  `json:"key,omitempty"`
	Text   string  `json:"text,omitempty"`
}

type InputArgs struct {
	Display int          `json:"display,omitempty"`
	Events  []InputEvent `json:"events"`
	// Region 事件坐标相对所选显示器的这一块（归一化 0..1），与 screen_capture 的
	// region 成对使用：把截图返回的 region 原样带上，图上的位置比例直接填进 x/y。
	Region *CaptureRegion `json:"region,omitempty"`
}

type InputResult struct {
	Applied int `json:"applied"`
}

// inputSem 是进程内唯一的输入注入互斥（容量 1 的信号量，以便等待时响应 ctx 取消）。
var inputSem = make(chan struct{}, 1)

func lockInput(ctx context.Context) error {
	select {
	case inputSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func unlockInput() { <-inputSem }

type InputTool struct {
	enabled bool
	ops     *DesktopOps
}

func NewInput(enabled bool) *InputTool {
	return &InputTool{enabled: enabled}
}

func (t *InputTool) Name() string { return "input" }

func (t *InputTool) Run(ctx context.Context, raw json.RawMessage, _ agent.StreamSink) (json.RawMessage, error) {
	if !t.enabled {
		return nil, ErrDesktopDisabled
	}
	ops := t.ops
	if ops == nil {
		ops = lazyDesktopOps()
	}
	if ops == nil {
		return nil, ErrDesktopUnsupported
	}
	defer touchDesktopIdle()
	var a InputArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, fmt.Errorf("invalid args: %w", err)
	}
	if len(a.Events) == 0 {
		return nil, errors.New("invalid args: events is empty")
	}
	if len(a.Events) > desktopMaxEvents {
		return nil, fmt.Errorf("invalid args: too many events (max %d)", desktopMaxEvents)
	}
	if a.Display < 0 {
		return nil, errors.New("invalid args: display must be >= 0")
	}
	var region *CaptureRegion
	if a.Region != nil {
		r := *a.Region
		if err := r.validate(); err != nil {
			return nil, fmt.Errorf("invalid args: region: %w", err)
		}
		region = &r
	}
	// 先整体校验再执行，避免执行到一半才发现后面的事件非法。
	needBounds := false
	for i, ev := range a.Events {
		if err := validateEvent(ev); err != nil {
			return nil, fmt.Errorf("invalid args: events[%d]: %w", i, err)
		}
		switch ev.Type {
		case "move", "down", "up", "click", "dblclick", "wheel":
			needBounds = true
		}
	}
	// 整批注入互斥：多个标签/请求并发 input 时，按键、鼠标事件序列不得交错（物理上只有一套键鼠）。
	// 锁只覆盖校验之后的注入阶段，不会跨越 screen_capture；等锁期间可被 ctx 取消。
	if err := lockInput(ctx); err != nil {
		return nil, err
	}
	defer unlockInput()
	var rect image.Rectangle
	if needBounds {
		var err error
		if rect, err = ops.Bounds(a.Display); err != nil {
			return nil, fmt.Errorf("display bounds: %w", err)
		}
		if region != nil {
			// 把事件坐标改映射到 region 对应的物理子矩形：模型拿到的就是「截图坐标系」。
			rect = region.subRect(rect)
		}
	}
	applied := 0
	defer func() {
		if applied > 0 {
			notifyDesktopInput()
		}
	}()
	var held heldInputs
	for i, ev := range a.Events {
		if err := ctx.Err(); err != nil {
			// 批次中途放弃：本批按下的键由 held.release 抬起。它走 injectKey/injectMouse，
			// 抬起成功会顺手把本批从进程账本里清掉；抬起失败的项留在账上，由会话收尾的
			// ReleaseAllInputs 兜底重试。不要在这里预先抹账——那会把失败项也抹掉，
			// 等于假装已经抬起，按键就永远留在了被协助方的机器上。
			held.release(ops)
			return nil, err
		}
		if err := t.apply(ops, rect, ev); err != nil {
			held.release(ops)
			return nil, fmt.Errorf("events[%d] (%s) failed after %d applied: %w", i, ev.Type, applied, err)
		}
		held.note(rect, ev)
		applied++
	}
	return json.Marshal(InputResult{Applied: applied})
}

// heldInputs 记录本批里按下、尚未抬起的键和鼠标键。批次中途失败或被取消时逐个抬起，
// 否则像 Alt+Tab 这样的组合键发到一半就停下，被协助方机器上的 Alt / Ctrl / Win 会一直按着。
// 批次成功时不动：协助端按住某键跨多个批次（先 key_down、稍后另一批 key_up）是正常用法。
type heldInputs struct {
	keys    []string
	buttons []heldButton
}

type heldButton struct {
	button string
	x, y   int
}

func (h *heldInputs) note(rect image.Rectangle, ev InputEvent) {
	switch ev.Type {
	case "key_down":
		k := canonKey(ev.Key)
		for _, cur := range h.keys {
			if cur == k {
				return
			}
		}
		h.keys = append(h.keys, k)
	case "key_up":
		k := canonKey(ev.Key)
		for i, cur := range h.keys {
			if cur == k {
				h.keys = append(h.keys[:i], h.keys[i+1:]...)
				return
			}
		}
	case "down":
		b, _ := normButton(ev.Button)
		x, y := toPixel(rect, ev.X, ev.Y)
		for i, hb := range h.buttons {
			if hb.button == b {
				h.buttons[i] = heldButton{b, x, y}
				return
			}
		}
		h.buttons = append(h.buttons, heldButton{b, x, y})
	case "move":
		if len(h.buttons) > 0 {
			x, y := toPixel(rect, ev.X, ev.Y)
			for i := range h.buttons {
				h.buttons[i].x, h.buttons[i].y = x, y
			}
		}
	case "up":
		b, _ := normButton(ev.Button)
		for i, hb := range h.buttons {
			if hb.button == b {
				h.buttons = append(h.buttons[:i], h.buttons[i+1:]...)
				return
			}
		}
	}
}

// release 尽力抬起（忽略错误）：后按下的先抬起。
func (h *heldInputs) release(o *DesktopOps) {
	for i := len(h.buttons) - 1; i >= 0; i-- {
		b := h.buttons[i]
		injectMouse(o, "up", b.x, b.y, b.button, 0)
	}
	for i := len(h.keys) - 1; i >= 0; i-- {
		injectKey(o, h.keys[i], true)
	}
	h.keys, h.buttons = nil, nil
}

func validateEvent(ev InputEvent) error {
	switch ev.Type {
	case "move", "down", "up", "click", "dblclick", "wheel":
		if ev.X < 0 || ev.X > 1 || ev.Y < 0 || ev.Y > 1 {
			return errors.New("x/y must be within 0..1")
		}
		if ev.Type != "move" && ev.Type != "wheel" {
			if _, err := normButton(ev.Button); err != nil {
				return err
			}
		}
	case "key_down", "key_up":
		if ev.Key == "" {
			return errors.New("key is required")
		}
	case "text":
		if ev.Text == "" {
			return errors.New("text is required")
		}
		if len(ev.Text) > desktopMaxTextLen {
			return fmt.Errorf("text too long (max %d bytes)", desktopMaxTextLen)
		}
	case "sas":
		// Ctrl+Alt+Del 不能靠组合键伪造（系统安全边界），由平台后端单独实现。
	case "lock":
		// 锁屏由平台后端用系统调用投递（Windows LockWorkStation、macOS Ctrl+Cmd+Q）。
	default:
		return fmt.Errorf("unknown event type %q", ev.Type)
	}
	return nil
}

// shouldPasteText 决定一次 text 事件走剪贴板粘贴还是逐字注入：
// 短 ASCII 逐字更快且零副作用；长文本（>24 字节）、多行、制表或非 ASCII（中文等）走粘贴。
func shouldPasteText(s string) bool {
	if len(s) > 24 {
		return true
	}
	for _, r := range s {
		if r == '\n' || r == '\r' || r == '\t' || r > 0x7F {
			return true
		}
	}
	return false
}

func normButton(b string) (string, error) {
	switch strings.ToLower(b) {
	case "", "left":
		return "left", nil
	case "right", "middle":
		return strings.ToLower(b), nil
	}
	return "", fmt.Errorf("unknown button %q", b)
}

// toPixel 把 0..1 的归一化坐标映射到虚拟桌面物理像素，落在矩形内（含边界夹取）。
func toPixel(r image.Rectangle, nx, ny float64) (int, int) {
	x := r.Min.X + int(nx*float64(r.Dx()))
	y := r.Min.Y + int(ny*float64(r.Dy()))
	if x >= r.Max.X {
		x = r.Max.X - 1
	}
	if y >= r.Max.Y {
		y = r.Max.Y - 1
	}
	return x, y
}

func (t *InputTool) apply(o *DesktopOps, rect image.Rectangle, ev InputEvent) error {
	switch ev.Type {
	case "move":
		x, y := toPixel(rect, ev.X, ev.Y)
		return injectMouse(o, "move", x, y, "", 0)
	case "down", "up":
		x, y := toPixel(rect, ev.X, ev.Y)
		b, _ := normButton(ev.Button)
		if err := injectMouse(o, "move", x, y, "", 0); err != nil {
			return err
		}
		return injectMouse(o, ev.Type, x, y, b, 0)
	case "click", "dblclick":
		x, y := toPixel(rect, ev.X, ev.Y)
		b, _ := normButton(ev.Button)
		if err := injectMouse(o, "move", x, y, "", 0); err != nil {
			return err
		}
		times := 1
		if ev.Type == "dblclick" {
			times = 2
		}
		for i := 0; i < times; i++ {
			if err := injectMouse(o, "down", x, y, b, 0); err != nil {
				return err
			}
			if err := injectMouse(o, "up", x, y, b, 0); err != nil {
				// down 已经落下去了，但 up 失败：必须在返回错误前把这一下抬起来，
				// 否则按键会一直按着（批次失败的统一收尾看不到 click 内部的按下态，
				// held.note 也不认 click/dblclick）。
				_ = injectMouse(o, "up", x, y, b, 0)
				return err
			}
		}
		return nil
	case "wheel":
		x, y := toPixel(rect, ev.X, ev.Y)
		if err := injectMouse(o, "move", x, y, "", 0); err != nil {
			return err
		}
		return injectMouse(o, "wheel", x, y, "", ev.DY)
	case "key_down":
		return injectKey(o, ev.Key, false)
	case "key_up":
		return injectKey(o, ev.Key, true)
	case "text":
		if err := o.Text(ev.Text); err != nil {
			return err
		}
		markInputActivity()
		return nil
	case "sas":
		if o.SAS == nil {
			return ErrSASUnsupported
		}
		return o.SAS()
	case "lock":
		if o.Lock == nil {
			return ErrLockUnsupported
		}
		return o.Lock()
	}
	return fmt.Errorf("unknown event type %q", ev.Type)
}

// injectMouse 注入一次鼠标事件，并在成功后同步进程级的"按下"状态。
//
// 注入点一律走这里，不要再直接调 o.Mouse：click/dblclick 内部会自己 down+up，
// 仅靠批次的 heldInputs 看不到中间的按下态；外部（buttons）直接调也会漏记。
// 同步放在成功之后：注入失败时按键并没有真的落到目标机上，不该记为"按着"。
func injectMouse(o *DesktopOps, kind string, x, y int, button string, delta int) error {
	if err := o.Mouse(kind, x, y, button, delta); err != nil {
		return err
	}
	markInputActivity()
	switch kind {
	case "move":
		noteMouseMove(x, y)
	case "down":
		b, err := normButton(button)
		if err != nil {
			return nil // 已经注入出去了，只是记不下名字；按上游 validate 不会走到这里
		}
		noteButtonDown(b, x, y)
	case "up":
		if b, err := normButton(button); err == nil {
			noteButtonUp(b)
		}
	}
	return nil
}

// injectKey 注入一次键盘事件，并在成功后同步进程级的"按下"状态。
func injectKey(o *DesktopOps, key string, up bool) error {
	if err := o.Key(key, up); err != nil {
		return err
	}
	markInputActivity()
	if up {
		noteKeyUp(key)
	} else {
		noteKeyDown(key)
	}
	return nil
}
