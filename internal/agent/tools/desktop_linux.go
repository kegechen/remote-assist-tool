//go:build linux

package tools

import (
	"errors"
	"fmt"
	"image"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/randr"
	"github.com/jezek/xgb/xproto"
	"github.com/jezek/xgb/xtest"
)

// Linux（X11）后端：纯 Go 的 X11 协议（xgb），不依赖 cgo 与 libX11 头文件。
// 抓屏用核心协议 GetImage，注入用 XTest 扩展，显示器布局用 RandR。
// Wayland 会话下没有 X 显示（或只有 XWayland，抓不到别的窗口），给出明确错误。

type x11Backend struct {
	mu      sync.Mutex
	conn    *xgb.Conn
	root    xproto.Window
	width   int // 根窗口尺寸
	height  int
	minKC   xproto.Keycode
	maxKC   xproto.Keycode
	hasTest bool
	hasRR   bool
	// 临时借用来输入任意 Unicode 的键码（可有多个）；非空表示映射还没还原。
	spareKCs []xproto.Keycode
	// 显示器布局缓存：RandR 查询要 4 次以上往返（每帧 capture+displays 各查一遍约 20~30ms），布局极少变化，缓存 1s
	monCache   []image.Rectangle
	monCacheAt time.Time
	shm        x11Shm
	shmTried   bool
	dmg        x11Damage
	xr         x11Render
	cur        x11Cursor
	throttle   compositorThrottle
	// atoms 缓存 InternAtom 的结果，避免每次窗口枚举都重复 6 次往返。连接重建时清空。
	atoms map[string]xproto.Atom
	// kmKeys/kmPer 缓存 GetKeyboardMapping 结果（TTL 2s），避免每次按键都触发同步 X11 RPC 往返。
	kmKeys []xproto.Keysym
	kmPer  int
	kmAt   time.Time
}

var x11 = &x11Backend{}

// x11DisplayName 返回要连接的 X 显示名：沿用 DISPLAY，为空（如 ssh 等非图形会话）时兜底常见的本机主显示器 :0。
func x11DisplayName() string {
	if d := os.Getenv("DISPLAY"); d != "" {
		return d
	}
	return ":0"
}

// ensureConn 建立或复用 X 连接；调用方持有 mu。
func (b *x11Backend) ensureConn() error {
	if b.conn != nil {
		return nil
	}
	// 不修改进程环境：之后启动的子进程（pty 里的 shell、exec 的命令）会继承 DISPLAY，
	// 兜底值只用于本次连接。
	display := x11DisplayName()
	c, err := xgb.NewConnDisplay(display)
	if err != nil {
		hint := ""
		if strings.EqualFold(os.Getenv("XDG_SESSION_TYPE"), "wayland") {
			hint = "（当前是 Wayland 会话，暂不支持，请切换到 X11 会话）"
		}
		return fmt.Errorf("连接 X 显示 %s 失败: %w%s；请在被控用户的图形会话里启动 share，必要时设置 DISPLAY/XAUTHORITY", display, err, hint)
	}
	setup := xproto.Setup(c)
	scr := setup.DefaultScreen(c)
	b.conn, b.root = c, scr.Root
	b.width, b.height = int(scr.WidthInPixels), int(scr.HeightInPixels)
	b.minKC, b.maxKC = setup.MinKeycode, setup.MaxKeycode
	b.hasTest = xtest.Init(c) == nil
	b.hasRR = randr.Init(c) == nil
	if b.hasRR {
		if _, err := randr.QueryVersion(c, 1, 3).Reply(); err != nil {
			b.hasRR = false
		}
	}
	if !b.hasTest {
		c.Close()
		b.conn = nil
		return errors.New("X 服务器不支持 XTest 扩展，无法注入输入")
	}
	if err := b.checkImageFormat(setup, scr); err != nil {
		c.Close()
		b.conn = nil
		return err
	}
	return nil
}

// checkImageFormat 只支持常见的 32bpp 小端 BGRX，其余格式明确报错而不是出花屏。
func (b *x11Backend) checkImageFormat(setup *xproto.SetupInfo, scr *xproto.ScreenInfo) error {
	if setup.ImageByteOrder != xproto.ImageOrderLSBFirst {
		return errors.New("不支持大端字节序的 X 服务器")
	}
	for _, f := range setup.PixmapFormats {
		if f.Depth == scr.RootDepth {
			if f.BitsPerPixel != 32 {
				return fmt.Errorf("不支持的像素格式: depth=%d bpp=%d（仅支持 32bpp）", f.Depth, f.BitsPerPixel)
			}
			return nil
		}
	}
	return fmt.Errorf("找不到 depth=%d 的像素格式", scr.RootDepth)
}

// drop 丢弃出错的连接，下次调用重连（X 服务器重启/注销后自动恢复）。
func (b *x11Backend) drop() {
	b.xrenderRelease()
	b.cur = x11Cursor{}
	b.throttle = compositorThrottle{}
	b.dmg = x11Damage{}
	b.monCache = nil
	b.atoms = nil
	b.invalidateKeymap()
	b.shmRelease()
	b.shm, b.shmTried = x11Shm{}, false
	if b.conn != nil {
		b.conn.Close()
		b.conn = nil
	}
}

// monitors 返回显示器矩形，主显示器第 0；无 RandR 时退化为整个根窗口。调用方持有 mu。
func (b *x11Backend) monitors() []image.Rectangle {
	if b.monCache != nil && time.Since(b.monCacheAt) < monitorCacheTTL {
		return b.monCache
	}
	ms := b.queryMonitors()
	b.monCache, b.monCacheAt = ms, time.Now()
	return ms
}

const monitorCacheTTL = time.Second

func (b *x11Backend) queryMonitors() []image.Rectangle {
	whole := []image.Rectangle{image.Rect(0, 0, b.width, b.height)}
	if !b.hasRR {
		return whole
	}
	res, err := randr.GetScreenResourcesCurrent(b.conn, b.root).Reply()
	if err != nil {
		return whole
	}
	var primaryCrtc randr.Crtc
	if po, err := randr.GetOutputPrimary(b.conn, b.root).Reply(); err == nil && po.Output != 0 {
		if oi, err := randr.GetOutputInfo(b.conn, po.Output, res.ConfigTimestamp).Reply(); err == nil {
			primaryCrtc = oi.Crtc
		}
	}
	type mon struct {
		r       image.Rectangle
		primary bool
	}
	var ms []mon
	for _, crtc := range res.Crtcs {
		ci, err := randr.GetCrtcInfo(b.conn, crtc, res.ConfigTimestamp).Reply()
		if err != nil || ci.Width == 0 || ci.Height == 0 || ci.Mode == 0 {
			continue
		}
		ms = append(ms, mon{image.Rect(int(ci.X), int(ci.Y), int(ci.X)+int(ci.Width), int(ci.Y)+int(ci.Height)), crtc == primaryCrtc})
	}
	if len(ms) == 0 {
		return whole
	}
	sort.SliceStable(ms, func(i, j int) bool {
		if ms[i].primary != ms[j].primary {
			return ms[i].primary
		}
		if ms[i].r.Min.X != ms[j].r.Min.X {
			return ms[i].r.Min.X < ms[j].r.Min.X
		}
		return ms[i].r.Min.Y < ms[j].r.Min.Y
	})
	out := make([]image.Rectangle, len(ms))
	for i, m := range ms {
		out[i] = m.r
	}
	return out
}

func (b *x11Backend) displays() (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.ensureConn(); err != nil {
		return 0, err
	}
	return len(b.monitors()), nil
}

func (b *x11Backend) bounds(display int) (image.Rectangle, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.ensureConn(); err != nil {
		return image.Rectangle{}, err
	}
	ms := b.monitors()
	if display < 0 || display >= len(ms) {
		return image.Rectangle{}, fmt.Errorf("display %d out of range (have %d)", display, len(ms))
	}
	return ms[display], nil
}

var errShortImage = errors.New("GetImage 返回数据不足")

// captureScaledHint 优先尝试 XRender 服务端 GPU 缩放（大分辨率屏直降读屏拷贝与缩放开销）；
// 无需缩放或 XRender 不可用时回落原 XDamage+MIT-SHM 路径，并按需叠加 XFixes 远端光标。
func (b *x11Backend) captureScaledHint(display, maxWidth int) (*image.RGBA, image.Rectangle, *image.RGBA, image.Rectangle, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.ensureConn(); err != nil {
		return nil, image.Rectangle{}, nil, image.Rectangle{}, err
	}
	ms := b.monitors()
	if display < 0 || display >= len(ms) {
		return nil, image.Rectangle{}, nil, image.Rectangle{}, fmt.Errorf("display %d out of range (have %d)", display, len(ms))
	}
	r := ms[display]
	if _, _, need := xrenderTargetSize(r.Dx(), r.Dy(), maxWidth); need {
		if img, ok := b.xrenderCaptureScaled(r, maxWidth); ok {
			b.overlayCursor(img, r, true)
			return img, r, nil, image.Rectangle{}, nil
		}
	}
	if display == 0 && len(ms) == 1 && ms[0] == image.Rect(0, 0, b.width, b.height) {
		if img, prev, dirty, ok := b.captureHinted(ms[0]); ok {
			out, prevOut, combinedDirty := b.overlayCursorHinted(img, prev, dirty, ms[0])
			return out, ms[0], prevOut, combinedDirty, nil
		}
	}
	img, rect, err := b.captureLocked(display, ms)
	if err == nil {
		b.overlayCursor(img, rect, true)
	}
	return img, rect, nil, image.Rectangle{}, err
}

// captureHint 与 capture 相同，另外在单显示器 + XDamage 可用时给出「相对上一幅的变化区域」提示。
func (b *x11Backend) captureHint(display int) (*image.RGBA, image.Rectangle, *image.RGBA, image.Rectangle, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.ensureConn(); err != nil {
		return nil, image.Rectangle{}, nil, image.Rectangle{}, err
	}
	ms := b.monitors()
	if display == 0 && len(ms) == 1 && ms[0] == image.Rect(0, 0, b.width, b.height) {
		if img, prev, dirty, ok := b.captureHinted(ms[0]); ok {
			return img, ms[0], prev, dirty, nil
		}
	}
	img, r, err := b.captureLocked(display, ms)
	return img, r, nil, image.Rectangle{}, err
}

func (b *x11Backend) capture(display int) (*image.RGBA, image.Rectangle, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.ensureConn(); err != nil {
		return nil, image.Rectangle{}, err
	}
	return b.captureLocked(display, b.monitors())
}

func (b *x11Backend) captureLocked(display int, ms []image.Rectangle) (*image.RGBA, image.Rectangle, error) {
	if display < 0 || display >= len(ms) {
		return nil, image.Rectangle{}, fmt.Errorf("display %d out of range (have %d)", display, len(ms))
	}
	r := ms[display]
	// grabInto 出错时会 drop() 掉连接；回退到这里时 conn 可能已为 nil。直接报错，
	// 让调用方下次经 ensureConn 重连，避免在 nil 连接上继续发 X 请求（shm.Init(nil) 会 panic）。
	if b.conn == nil {
		return nil, r, errors.New("X 连接已断开")
	}
	w, h := r.Dx(), r.Dy()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	// 优先 MIT-SHM（共享内存零拷贝）；不可用时回退核心协议 GetImage
	if data, err := b.shmGetImage(int16(r.Min.X), int16(r.Min.Y), uint16(w), uint16(h)); err == nil {
		swizzleToRGBA(img, data, w*4, 2, 1, 0)
		return img, r, nil
	}
	reply, err := xproto.GetImage(b.conn, xproto.ImageFormatZPixmap, xproto.Drawable(b.root),
		int16(r.Min.X), int16(r.Min.Y), uint16(w), uint16(h), 0xffffffff).Reply()
	if err != nil {
		b.drop()
		return nil, r, fmt.Errorf("GetImage: %w", err)
	}
	if len(reply.Data) < w*h*4 {
		return nil, r, fmt.Errorf("GetImage 返回数据不足: %d < %d", len(reply.Data), w*h*4)
	}
	swizzleToRGBA(img, reply.Data, w*4, 2, 1, 0) // BGRX → RGBA，强制不透明，行块并行
	return img, r, nil
}

// XTest FakeInput 事件类型
const (
	xKeyPress      = 2
	xKeyRelease    = 3
	xButtonPress   = 4
	xButtonRelease = 5
	xMotionNotify  = 6
)

// fake 发一个 XTest 事件并同步等待服务器处理完。调用方持有 mu。
func (b *x11Backend) fake(typ, detail byte, x, y int16) error {
	if b.conn == nil {
		return errors.New("X 连接已断开")
	}
	if err := xtest.FakeInputChecked(b.conn, typ, detail, 0, b.root, x, y, 0).Check(); err != nil {
		b.drop()
		return fmt.Errorf("XTest FakeInput: %w", err)
	}
	return nil
}

func (b *x11Backend) mouse(kind string, x, y int, button string, delta int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.ensureConn(); err != nil {
		return err
	}
	b.throttle.wake(time.Now())
	switch kind {
	case "move":
		return b.fake(xMotionNotify, 0, clampInt16(x), clampInt16(y))
	case "down", "up":
		btn := buttonCode(button)
		t := byte(xButtonPress)
		if kind == "up" {
			t = xButtonRelease
		}
		return b.fake(t, btn, 0, 0)
	case "wheel":
		// 浏览器 dy>0 向下；X11 里按钮 4=上滚、5=下滚，每次按下抬起算一格（约 120 单位）
		btn := byte(5)
		if delta < 0 {
			btn, delta = 4, -delta
		}
		clicks := (delta + 60) / 120
		if clicks < 1 {
			clicks = 1
		}
		if clicks > 10 {
			clicks = 10
		}
		for i := 0; i < clicks; i++ {
			if err := b.fake(xButtonPress, btn, 0, 0); err != nil {
				return err
			}
			if err := b.fake(xButtonRelease, btn, 0, 0); err != nil {
				return err
			}
		}
		return nil
	}
	return fmt.Errorf("unknown mouse kind %q", kind)
}

func clampInt16(v int) int16 {
	if v > 32767 {
		return 32767
	}
	if v < -32768 {
		return -32768
	}
	return int16(v)
}

func buttonCode(b string) byte {
	switch b {
	case "middle":
		return 2
	case "right":
		return 3
	}
	return 1
}

const keymapCacheTTL = 2 * time.Second

func (b *x11Backend) invalidateKeymap() {
	b.kmKeys = nil
	b.kmPer = 0
	b.kmAt = time.Time{}
}

// keymapFresh 绕过缓存直接向 X 服务器查询最新键盘映射。调用方持有 mu。
func (b *x11Backend) keymapFresh() ([]xproto.Keysym, int, error) {
	n := int(b.maxKC) - int(b.minKC) + 1
	r, err := xproto.GetKeyboardMapping(b.conn, b.minKC, byte(n)).Reply()
	if err != nil {
		b.drop()
		return nil, 0, fmt.Errorf("GetKeyboardMapping: %w", err)
	}
	b.kmKeys = r.Keysyms
	b.kmPer = int(r.KeysymsPerKeycode)
	b.kmAt = time.Now()
	return b.kmKeys, b.kmPer, nil
}

// keymap 取当前键盘映射：keysyms[(kc-min)*per + col]；优先复用 2s 内缓存。调用方持有 mu。
func (b *x11Backend) keymap() ([]xproto.Keysym, int, error) {
	if b.kmKeys != nil && b.kmPer > 0 && time.Since(b.kmAt) < keymapCacheTTL {
		return b.kmKeys, b.kmPer, nil
	}
	return b.keymapFresh()
}

// findKeycode 在映射里找 keysym 对应键码及其列（0=无修饰，1=Shift）。跳过借用的 spare 键码。
func findKeycode(ks []xproto.Keysym, per int, min xproto.Keycode, want xproto.Keysym, skip xproto.Keycode) (kc xproto.Keycode, col int, ok bool) {
	if per <= 0 {
		return 0, 0, false
	}
	best, bestCol := xproto.Keycode(0), 99
	for i := 0; i+per <= len(ks); i += per {
		code := xproto.Keycode(i/per) + min
		if code == skip {
			continue
		}
		for c := 0; c < per && c < 2; c++ { // 只认前两列：无修饰与 Shift
			if ks[i+c] == want && c < bestCol {
				best, bestCol = code, c
			}
		}
	}
	if bestCol == 99 {
		return 0, 0, false
	}
	return best, bestCol, true
}

func (b *x11Backend) key(name string, up bool) error {
	sym, ok := keysymForKey(name)
	if !ok {
		return fmt.Errorf("unknown key %q", name)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.ensureConn(); err != nil {
		return err
	}
	b.throttle.wake(time.Now())
	lookup := func(ks []xproto.Keysym, per int) (xproto.Keycode, bool) {
		kc, _, found := findKeycode(ks, per, b.minKC, sym, 0)
		if !found && sym >= 'A' && sym <= 'Z' { // 大写字母按键码（Shift 由调用方单独发）
			kc, _, found = findKeycode(ks, per, b.minKC, sym+('a'-'A'), 0)
		}
		if !found && strings.EqualFold(name, "altright") {
			// 不少发行版把右 Alt 映射成 AltGr（ISO_Level3_Shift）而不是 Alt_R。
			kc, _, found = findKeycode(ks, per, b.minKC, 0xfe03, 0)
		}
		return kc, found
	}
	usedCache := b.kmKeys != nil && b.kmPer > 0 && time.Since(b.kmAt) < keymapCacheTTL
	ks, per, err := b.keymap()
	if err != nil {
		return err
	}
	kc, found := lookup(ks, per)
	if !found && usedCache {
		// 缓存未命中时立即穿透刷新一次，兼容用户刚切换系统键盘布局的场景。
		ks, per, err = b.keymapFresh()
		if err != nil {
			return err
		}
		kc, found = lookup(ks, per)
	}
	if !found {
		return fmt.Errorf("当前键盘布局没有键 %q", name)
	}
	t := byte(xKeyPress)
	if up {
		t = xKeyRelease
	}
	return b.fake(t, byte(kc), 0, 0)
}

func (b *x11Backend) text(s string) (err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err = b.ensureConn(); err != nil {
		return err
	}
	b.throttle.wake(time.Now())
	// 无论中途是否出错都要还原借用的键码映射，否则它会一直绑在某个中文字符上
	defer func() {
		if e := b.restoreSpare(); err == nil {
			err = e
		}
	}()
	runes := []rune(s)
	ks, per, e := b.keymap()
	if e != nil {
		return e
	}
	// 先规划：映射里没有的字符各分配一个不同的空闲键码，一次性绑定、只等一次，
	// 比“每个字符改绑同一个键码再等”稳得多（后者在负载高时应用来不及刷新映射会丢字）。
	plan, e := planSpare(ks, per, b.minKC, runes, 0)
	if e != nil {
		return e
	}
	spareOf := map[rune]xproto.Keycode{}
	if len(plan) > 0 {
		if err = b.bindSpare(plan); err != nil {
			return err
		}
		for _, a := range plan {
			spareOf[a.r] = a.kc
		}
		time.Sleep(x11MappingSettle) // 等应用处理完 MappingNotify 后再开始按键
	}
	for _, r := range runes {
		if kc, ok := spareOf[r]; ok {
			if err = b.fake(xKeyPress, byte(kc), 0, 0); err != nil {
				return err
			}
			if err = b.fake(xKeyRelease, byte(kc), 0, 0); err != nil {
				return err
			}
			continue
		}
		if err = b.typeRune(r, ks, per); err != nil {
			return err
		}
	}
	if len(plan) > 0 {
		time.Sleep(x11MappingSettle) // 让应用先处理完按键，再换回映射
	}
	return nil
}

// typeRune 输入映射内的单个字符（需要时带 Shift）。映射外的字符由 text 批量借键码处理。
func (b *x11Backend) typeRune(r rune, ks []xproto.Keysym, per int) error {
	sym := keysymForRune(r)
	if kc, col, ok := findKeycode(ks, per, b.minKC, sym, 0); ok {
		return b.tap(kc, col == 1, ks, per)
	}
	return fmt.Errorf("无法输入字符 %q：键盘映射里没有它且未分配借用键码", r)
}

// tap 按下并抬起一个键，shift 为真时包一层 Shift。
func (b *x11Backend) tap(kc xproto.Keycode, shift bool, ks []xproto.Keysym, per int) error {
	var shiftKC xproto.Keycode
	if shift {
		var ok bool
		if shiftKC, _, ok = findKeycode(ks, per, b.minKC, 0xffe1, 0); !ok { // Shift_L
			return errors.New("找不到 Shift 键")
		}
		if err := b.fake(xKeyPress, byte(shiftKC), 0, 0); err != nil {
			return err
		}
	}
	err := b.fake(xKeyPress, byte(kc), 0, 0)
	if err == nil {
		err = b.fake(xKeyRelease, byte(kc), 0, 0)
	}
	if shift && b.conn != nil { // 连接已断开时服务器会自行释放，不必也无法再发
		if e := b.fake(xKeyRelease, byte(shiftKC), 0, 0); err == nil {
			err = e
		}
	}
	return err
}

// x11MappingSettle 改键盘映射/按键后等应用刷新映射的时间。太短时负载高的机器上（如虚拟机）
// Qt/GTK 应用还没处理完 MappingNotify，下一个字就按下，会丢字。
const x11MappingSettle = 80 * time.Millisecond

// spareAssign 一个需要借用键码输入的字符及分配给它的键码。
type spareAssign struct {
	r  rune
	kc xproto.Keycode
}

// planSpare 为 runes 里键盘映射没有的字符各分配一个不同的空闲键码（重复字符复用同一个）。
// 映射里已有的字符不借；找不到足够的空闲键码就报错（不能借用真实按键，还原时会把它清空）。
// skip 是要跳过的键码（0 表示不跳过）。纯函数，便于单测。
func planSpare(ks []xproto.Keysym, per int, min xproto.Keycode, runes []rune, skip xproto.Keycode) ([]spareAssign, error) {
	var free []xproto.Keycode
	if per > 0 {
		for i := len(ks) - per; i >= 0; i -= per { // 从高键码往低找，避开常用键
			empty := true
			for c := 0; c < per; c++ {
				if ks[i+c] != 0 {
					empty = false
					break
				}
			}
			if kc := xproto.Keycode(i/per) + min; empty && kc != skip {
				free = append(free, kc)
			}
		}
	}
	var plan []spareAssign
	have := map[rune]bool{}
	for _, r := range runes {
		if have[r] {
			continue
		}
		if _, _, ok := findKeycode(ks, per, min, keysymForRune(r), 0); ok {
			continue // 映射里已有，直接按
		}
		if len(free) == 0 {
			return nil, errors.New("键盘映射里没有足够的空闲键码，无法输入映射外的字符（如中文）")
		}
		plan = append(plan, spareAssign{r: r, kc: free[0]})
		free = free[1:]
		have[r] = true
	}
	return plan, nil
}

// bindSpare 把计划里的字符一次性绑定到各自的空闲键码上，并等服务器确认。
// 写两列（无修饰/Shift 同一 keysym）：单列时 Xlib 会按大小写对解释，Á 之类会被输成小写。
func (b *x11Backend) bindSpare(plan []spareAssign) error {
	for _, a := range plan {
		syms := []xproto.Keysym{keysymForRune(a.r), keysymForRune(a.r)}
		if err := xproto.ChangeKeyboardMappingChecked(b.conn, 1, a.kc, 2, syms).Check(); err != nil {
			b.drop()
			return fmt.Errorf("ChangeKeyboardMapping: %w", err)
		}
		b.spareKCs = append(b.spareKCs, a.kc)
	}
	// 同步一次，确保服务器已处理完全部改绑并把 MappingNotify 发出
	b.invalidateKeymap()
	if _, err := xproto.GetInputFocus(b.conn).Reply(); err != nil {
		return err
	}
	return nil
}

// restoreSpare 把所有借用过的键码还原为空。连接已断开时保留记录由重连后处理（空闲回收会再调一次）。
func (b *x11Backend) restoreSpare() error {
	if len(b.spareKCs) == 0 || b.conn == nil {
		return nil
	}
	kcs := b.spareKCs
	b.spareKCs = nil
	b.invalidateKeymap()
	var first error
	for _, kc := range kcs {
		if err := xproto.ChangeKeyboardMappingChecked(b.conn, 1, kc, 2, []xproto.Keysym{0, 0}).Check(); err != nil {
			b.drop()
			return fmt.Errorf("还原键盘映射失败: %w", err)
		}
	}
	return first
}

// keysymForRune 字符 → X keysym：Latin-1 范围与码点相同，其余用 0x01000000+码点。
func keysymForRune(r rune) xproto.Keysym {
	switch {
	case r == '\n' || r == '\r':
		return 0xff0d
	case r == '\t':
		return 0xff09
	case (r >= 0x20 && r <= 0x7e) || (r >= 0xa0 && r <= 0xff):
		return xproto.Keysym(r)
	}
	return xproto.Keysym(0x01000000 + int(r))
}

var x11NamedKeys = map[string]xproto.Keysym{
	"backspace": 0xff08, "tab": 0xff09, "enter": 0xff0d, "escape": 0xff1b, "esc": 0xff1b,
	"delete": 0xffff, "insert": 0xff63, "home": 0xff50, "end": 0xff57, "pageup": 0xff55, "pagedown": 0xff56,
	"arrowleft": 0xff51, "arrowup": 0xff52, "arrowright": 0xff53, "arrowdown": 0xff54,
	"shift": 0xffe1, "control": 0xffe3, "alt": 0xffe9, "meta": 0xffeb, "os": 0xffeb, "capslock": 0xffe5,
	"contextmenu": 0xff67, "pause": 0xff13, "printscreen": 0xff61, "space": 0x20, " ": 0x20,
	"scrolllock": 0xff14,
	"shiftleft":  0xffe1, "shiftright": 0xffe2, "controlleft": 0xffe3, "controlright": 0xffe4,
	"altleft": 0xffe9, "altright": 0xffea, "metaleft": 0xffeb, "superleft": 0xffeb,
	"metaright": 0xffec, "superright": 0xffec,
}

// keysymForKey 浏览器 KeyboardEvent.key → X keysym。
func keysymForKey(key string) (xproto.Keysym, bool) {
	lk := strings.ToLower(key)
	if s, ok := x11NamedKeys[lk]; ok {
		return s, true
	}
	if len(lk) >= 2 && lk[0] == 'f' {
		n := 0
		for _, c := range lk[1:] {
			if c < '0' || c > '9' {
				n = -1
				break
			}
			n = n*10 + int(c-'0')
		}
		if n >= 1 && n <= 24 {
			return xproto.Keysym(0xffbe + n - 1), true
		}
	}
	if rs := []rune(key); len(rs) == 1 {
		return keysymForRune(rs[0]), true
	}
	return 0, false
}

func platformDesktopOps() *DesktopOps {
	return &DesktopOps{
		Displays:          linuxSession.displays,
		Capture:           linuxSession.capture,
		CaptureHint:       linuxSession.captureHint,
		CaptureScaledHint: linuxSession.captureScaledHint,
		Bounds:            linuxSession.bounds,
		Mouse:             linuxSession.mouse,
		Key:               linuxSession.key,
		Text:              linuxSession.text,
		// Wayland 会话下这两个方法返回 window_unsupported（listWindows/focusWindow 内部判断）。
		ListWindows: linuxSession.listWindows,
		FocusWindow: linuxSession.focusWindow,
	}
}

// desktopCaptureClass 返回抓屏后端类别，供帧头 Reserved 上报：
// 3=X11（SHM/XDamage），4=Wayland（wlr-screencopy）。
func desktopCaptureClass() uint8 {
	if strings.EqualFold(os.Getenv("XDG_SESSION_TYPE"), "wayland") || os.Getenv("WAYLAND_DISPLAY") != "" {
		return 4
	}
	return 3
}

// platformClearInputState Linux 侧没有进程级的键位镜像：X11 走 XTest 直投、
// Wayland 走 uinput，按下项已由 ReleaseAllInputs 显式抬起。
func platformClearInputState() {}

// platformReleaseIdle 空闲时关闭 X11 与 Wayland/uinput 连接，下次调用自动重新探测并重连。
func platformReleaseIdle() {
	x11.mu.Lock()
	if x11.conn != nil {
		_ = x11.restoreSpare()
		x11.drop()
	}
	x11.mu.Unlock()

	wayland.mu.Lock()
	wayland.drop()
	wayland.mu.Unlock()
}
