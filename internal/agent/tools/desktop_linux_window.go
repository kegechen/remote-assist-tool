//go:build linux

package tools

import (
	"errors"
	"fmt"
	"strings"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
)

// Linux（X11）窗口枚举与聚焦。走 EWMH 标准：
//   - 枚举：读根窗口上的 `_NET_CLIENT_LIST`（EWMH 约定的窗口列表），逐个取 `_NET_WM_NAME`
//     （UTF-8）或回退 `WM_NAME`、`_NET_WM_STATE`（含 `_NET_WM_STATE_HIDDEN` 视为最小化）、
//     `GetGeometry` + `TranslateCoordinates` 求物理矩形；当前前台是 `_NET_ACTIVE_WINDOW`。
//   - 聚焦：向根窗口发 `_NET_ACTIVE_WINDOW` client message（EWMH 要求的方式），合成器据此切前台。
//
// Wayland 会话下没有 X 连接（或只有 XWayland，看不到别家窗口），返回 window_unsupported。

var errWindowX11Unavailable = errors.New("window_unsupported: 当前不是 X11 会话（Wayland 不支持窗口枚举/聚焦）")

// isX11ProtocolErr 判断错误是否为 X Server 正常返回的协议错误（如 BadWindow），
// 用于与底层 socket 断连/EOF 等 I/O 错误区分：仅 I/O 错误才应 drop 重建连接。
func isX11ProtocolErr(err error) bool {
	var xe xgb.Error
	return errors.As(err, &xe)
}

// x11ListWindows 枚举 EWMH 客户端列表里的窗口。
func (b *x11Backend) listWindows() ([]WindowInfo, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.conn == nil {
		if err := b.ensureConn(); err != nil {
			return nil, err
		}
	}
	root := b.root
	clientList, err := b.atom("_NET_CLIENT_LIST")
	if err != nil {
		if !isX11ProtocolErr(err) {
			b.drop()
		}
		return nil, err
	}
	nameAtom, _ := b.atom("_NET_WM_NAME")
	utf8Atom, _ := b.atom("UTF8_STRING")
	wmNameAtom, _ := b.atom("WM_NAME")
	stateAtom, _ := b.atom("_NET_WM_STATE")
	hiddenAtom, _ := b.atom("_NET_WM_STATE_HIDDEN")
	activeAtom, _ := b.atom("_NET_ACTIVE_WINDOW")

	active, _ := b.windowAtomValue(root, activeAtom)

	raw, err := b.windowProperty(root, clientList, xproto.AtomWindow)
	if err != nil {
		if !isX11ProtocolErr(err) {
			b.drop()
		}
		return nil, err
	}
	if len(raw)%4 != 0 {
		return nil, errors.New("_NET_CLIENT_LIST 返回长度不是 4 的倍数")
	}
	var out []WindowInfo
	for i := 0; i+4 <= len(raw); i += 4 {
		// 收集满 listWindowsMax+1 个有效窗口即提前停止：既满足外层截断与 truncated 标记，
		// 又避免窗口过多时长时间独占与抓屏/输入共用的 b.mu。
		if len(out) > listWindowsMax {
			break
		}
		w := xproto.Window(xgb.Get32(raw[i:]))
		if w == 0 {
			continue
		}
		title := strings.TrimSpace(strings.ToValidUTF8(b.windowStringProp(w, nameAtom, utf8Atom), ""))
		if title == "" {
			// WM_NAME (STRING) 编码为 ISO-8859-1（Latin-1），非 ASCII 字节直接强转 string 会产生非法 UTF-8。
			title = strings.TrimSpace(latin1ToUTF8(b.windowStringPropBytes(w, wmNameAtom, xproto.AtomString)))
		}
		if title == "" {
			continue // 无标题（或纯空白）的窗口对「按标题定位」没用，跳过
		}
		x, y, cw, ch, gitErr := b.windowGeometry(w)
		if gitErr != nil {
			continue
		}
		info := WindowInfo{
			ID:    encodeWindowID(uint64(w)),
			Title: title,
			X:     x, Y: y, W: cw, H: ch,
			Minimized: b.windowHasState(w, stateAtom, hiddenAtom),
			Focused:   w == active,
		}
		out = append(out, info)
	}
	return out, nil
}

// x11FocusWindow 向根窗口发 _NET_ACTIVE_WINDOW client message 请求切前台。
func (b *x11Backend) focusWindow(id string) error {
	h, err := decodeWindowID(id)
	if err != nil {
		return err
	}
	// X11 的 Window 是 32 位；超过 2^32-1 的 ID 是伪造/越界值，截断后会指向另一个窗口，
	// 直接拒绝而不是静默取低 32 位。
	if h == 0 || h > 0xFFFFFFFF {
		return fmt.Errorf("invalid window id %q: out of range", id)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.conn == nil {
		if err := b.ensureConn(); err != nil {
			return err
		}
	}
	activeAtom, err := b.atom("_NET_ACTIVE_WINDOW")
	if err != nil {
		if !isX11ProtocolErr(err) {
			b.drop()
		}
		return err
	}
	w := xproto.Window(uint32(h))
	// SendEventChecked 目标是根窗口，X Server 不会校验 ClientMessageEvent.Window 是否存在；
	// 先 GetWindowAttributes 校验窗口存在性，与 Windows IsWindow 报错语义对齐。
	if _, err := xproto.GetWindowAttributes(b.conn, w).Reply(); err != nil {
		if !isX11ProtocolErr(err) {
			b.drop()
			return err
		}
		return fmt.Errorf("window no longer exists: %s", id)
	}
	// EWMH: 向根窗口 SendEvent，event mask 用 SubstructureRedirect|SubstructureNotify。
	// data[0]（来源指示）取 2=pager/launcher：取 1（应用）且 timestamp=0 时，多数实现了
	// 「焦点窃取防护」的 WM（Mutter/GNOME、KWin 等）会忽略请求或只闪任务栏，远程聚焦会静默
	// 失效。pager 来源被允许主动聚焦。data[1]=timestamp（CurrentTime=0）、data[2]=请求发起方
	// 当前活跃窗口（无则 0）。
	ev := xproto.ClientMessageEvent{
		Format: 32,
		Window: w,
		Type:   activeAtom,
		Data:   xproto.ClientMessageDataUnionData32New([]uint32{2, 0, 0, 0, 0}),
	}
	if err := xproto.SendEventChecked(b.conn, false, b.root,
		xproto.EventMaskSubstructureRedirect|xproto.EventMaskSubstructureNotify,
		string(ev.Bytes())).Check(); err != nil {
		if !isX11ProtocolErr(err) {
			b.drop()
		}
		return err
	}
	return nil
}

// windowProperty 读一个 32 位格式的属性值（原始字节）。EWMH 的窗口列表 / 原子列表
// 都是 Format=32，用 xgb.Get32 按库自身约定（小端）解析。属性不存在（Format=0）返回 nil, nil，
// 不当作连接错误以免误拆健康 X11 连接。
func (b *x11Backend) windowProperty(win xproto.Window, prop xproto.Atom, typ xproto.Atom) ([]byte, error) {
	reply, err := xproto.GetProperty(b.conn, false, win, prop, typ, 0, 1<<20).Reply()
	if err != nil {
		return nil, err
	}
	if reply.Format == 0 {
		return nil, nil
	}
	if reply.Format != 32 {
		return nil, fmt.Errorf("属性 %d 的格式是 %d，期望 32", prop, reply.Format)
	}
	return reply.Value, nil
}

// windowAtomValue 读一个 WINDOW 类型（32 位）的属性，返回第一个值（无则 0）。
func (b *x11Backend) windowAtomValue(win xproto.Window, prop xproto.Atom) (xproto.Window, error) {
	raw, err := b.windowProperty(win, prop, xproto.AtomWindow)
	if err != nil || len(raw) < 4 {
		return 0, err
	}
	return xproto.Window(xgb.Get32(raw)), nil
}

// windowStringPropBytes 读一个 8 位文本属性的原始字节。
func (b *x11Backend) windowStringPropBytes(win xproto.Window, prop, typ xproto.Atom) []byte {
	if prop == 0 || typ == 0 {
		return nil
	}
	// 文本属性是 Format=8，不能走只认 32 位的 windowProperty；按 windowTitleMaxBytes 限长，
	// 避免每个窗口向 X Server 申请 256 KiB 缓冲。
	reply, err := xproto.GetProperty(b.conn, false, win, prop, typ, 0, uint32((windowTitleMaxBytes+4)/4)).Reply()
	if err != nil || reply.Format != 8 || len(reply.Value) == 0 {
		return nil
	}
	return reply.Value
}

// windowStringProp 读一个 8 位 UTF-8 文本属性（如 _NET_WM_NAME:UTF8_STRING）并转成串。
func (b *x11Backend) windowStringProp(win xproto.Window, prop, typ xproto.Atom) string {
	raw := b.windowStringPropBytes(win, prop, typ)
	if len(raw) == 0 {
		return ""
	}
	return string(raw)
}

// latin1ToUTF8 将 ISO-8859-1 字节序列无损转为合法 UTF-8（每个字节值即对应 Unicode 码点）。
func latin1ToUTF8(b []byte) string {
	if len(b) == 0 {
		return ""
	}
	var sb strings.Builder
	sb.Grow(len(b))
	for _, c := range b {
		sb.WriteRune(rune(c))
	}
	return sb.String()
}

// windowHasState 判断窗口的 `_NET_WM_STATE` 是否包含指定状态（如 hidden）。
func (b *x11Backend) windowHasState(win xproto.Window, stateAtom, want xproto.Atom) bool {
	if stateAtom == 0 || want == 0 {
		return false
	}
	raw, err := b.windowProperty(win, stateAtom, xproto.AtomAtom)
	if err != nil {
		return false
	}
	for i := 0; i+4 <= len(raw); i += 4 {
		if xproto.Atom(xgb.Get32(raw[i:])) == want {
			return true
		}
	}
	return false
}

// windowGeometry 用 GetGeometry + TranslateCoordinates 求窗口左上角（物理像素）与尺寸。
// 窗口可能已被销毁（GetGeometry 失败），调用方跳过即可。
func (b *x11Backend) windowGeometry(win xproto.Window) (x, y, w, h int, err error) {
	g, err := xproto.GetGeometry(b.conn, xproto.Drawable(win)).Reply()
	if err != nil {
		return 0, 0, 0, 0, err
	}
	// 将窗口客户端区原点翻译到根窗口坐标；不同屏幕（SameScreen==false）跳过。
	t, err := xproto.TranslateCoordinates(b.conn, win, b.root, 0, 0).Reply()
	if err != nil {
		return 0, 0, 0, 0, err
	}
	if !t.SameScreen {
		return 0, 0, 0, 0, errors.New("window on different X11 screen")
	}
	return int(t.DstX), int(t.DstY), int(g.Width), int(g.Height), nil
}

// atom 取一个原子（不存在则创建），按连接缓存，避免每次窗口枚举重复往返。调用方持有 mu。
func (b *x11Backend) atom(name string) (xproto.Atom, error) {
	if a, ok := b.atoms[name]; ok {
		return a, nil
	}
	r, err := xproto.InternAtom(b.conn, false, uint16(len(name)), name).Reply()
	if err != nil {
		return 0, err
	}
	if b.atoms == nil {
		b.atoms = make(map[string]xproto.Atom)
	}
	b.atoms[name] = r.Atom
	return r.Atom, nil
}
