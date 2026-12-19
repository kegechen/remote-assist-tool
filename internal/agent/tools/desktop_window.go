package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/remote-assist/tool/internal/agent"
)

// 结构化 UI 操作（窗口枚举 / 聚焦）。这是「按标题定位窗口」的第一阶段：只枚举可见顶层
// 窗口并切换前台，不做可访问性树（UIA/AX）——那是数倍工程量且需要 cgo，留待以后。
//
// 与 DesktopOps 的关系：平台后端在 ListWindows/FocusWindow 两个可选字段里实现具体枚举/
// 聚焦；未实现的平台留空，工具返回 desktop_unsupported。这与 Cursor 的做法一致——
// 用可选字段而非另立接口，避免各平台后端要额外实现一个空壳类型。

// WindowInfo 一个可见顶层窗口的快照。坐标是虚拟桌面物理像素。
type WindowInfo struct {
	// ID 是平台句柄的稳定编码（Windows HWND / X11 XID / macOS CGWindowNumber 的十进制串）。
	// 只保证「同一会话内由 ListWindows 返回、可被 FocusWindow 使用」，不承诺跨重启稳定。
	ID        string `json:"id"`
	Title     string `json:"title"`
	App       string `json:"app,omitempty"`
	X         int    `json:"x"`
	Y         int    `json:"y"`
	W         int    `json:"w"`
	H         int    `json:"h"`
	Minimized bool   `json:"minimized,omitempty"`
	Focused   bool   `json:"focused,omitempty"`
}

type ListWindowsResult struct {
	Windows []WindowInfo `json:"windows"`
	// Count 是返回的窗口数，便于调用方不必再数一遍。
	Count int `json:"count"`
	// Truncated 表示窗口数超过上限、只返回了前 listWindowsMax 个。窗口多到触发截断的
	// 桌面很罕见，但单个响应受 relay 4MiB 消息上限约束，必须有个兜底，不能把上千个窗口
	// 一次性序列化回传。
	Truncated bool `json:"truncated,omitempty"`
	// Env 是当前图形会话环境（"interactive" / "locked" / "headless"）；后端不支持判断时省略。
	// 锁屏/无头时窗口列表可能是空的，Env 让调用方知道原因并改走 exec。
	Env string `json:"env,omitempty"`
}

// listWindowsMax 单次 list_windows 返回的窗口上限。与 list_dir 默认 200 对齐：一般桌面
// 远达不到，仅防极端情况下响应过大。
const listWindowsMax = 200

// windowTitleMaxBytes 单个窗口标题的字节上限。X11 的 _NET_WM_NAME 由被控端任意应用设置，
// 长度不受控（GetProperty 一次最多读 256KiB）；一个异常的超长标题 × 若干窗口就能逼近
// relay 4MiB 消息上限（超了按 oversize 断连）。这里按 UTF-8 安全边界截断到 1KiB——
// 标题只用于识别，截断不影响定位。
const windowTitleMaxBytes = 1024

// clampWindowTitle 把标题截到 windowTitleMaxBytes 以内，且不切开多字节字符。
func clampWindowTitle(s string) string {
	if len(s) <= windowTitleMaxBytes {
		return s
	}
	// 退到最近的 UTF-8 字符边界，避免留下半个字符（json 编码会替换成 U+FFFD）。
	cut := windowTitleMaxBytes
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut]
}

type ListWindowsTool struct {
	enabled bool
	ops     *DesktopOps
}

func NewListWindows(enabled bool) *ListWindowsTool { return &ListWindowsTool{enabled: enabled} }

func (t *ListWindowsTool) Name() string { return "list_windows" }

func (t *ListWindowsTool) Run(ctx context.Context, raw json.RawMessage, _ agent.StreamSink) (json.RawMessage, error) {
	if !t.enabled {
		return nil, ErrDesktopDisabled
	}
	ops := t.ops
	if ops == nil {
		ops = lazyDesktopOps()
	}
	if ops == nil || ops.ListWindows == nil {
		return nil, ErrWindowUnsupported
	}
	defer touchDesktopIdle()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// 参数目前为空；留出反序列化出口，未来加过滤字段（标题匹配、是否只看本进程）不动签名。
	if len(raw) > 0 {
		var a struct{}
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, fmt.Errorf("invalid args: %w", err)
		}
	}
	wins, err := ops.ListWindows()
	if err != nil {
		return nil, err
	}
	if wins == nil {
		wins = []WindowInfo{}
	}
	truncated := false
	if len(wins) > listWindowsMax {
		wins = wins[:listWindowsMax]
		truncated = true
	}
	// 标题按字节上限截断：X11 侧标题长度不受控，单条可达数百 KiB，必须在这里兜住，
	// 否则极端情况下整个响应会突破 relay 的 4MiB 消息上限。
	for i := range wins {
		wins[i].Title = clampWindowTitle(wins[i].Title)
	}
	env := ops.envState()
	if env == "interactive" {
		env = ""
	}
	return json.Marshal(ListWindowsResult{Windows: wins, Count: len(wins), Truncated: truncated, Env: env})
}

type FocusWindowArgs struct {
	ID string `json:"id"`
}

type FocusWindowTool struct {
	enabled bool
	ops     *DesktopOps
}

func NewFocusWindow(enabled bool) *FocusWindowTool { return &FocusWindowTool{enabled: enabled} }

func (t *FocusWindowTool) Name() string { return "focus_window" }

func (t *FocusWindowTool) Run(ctx context.Context, raw json.RawMessage, _ agent.StreamSink) (json.RawMessage, error) {
	if !t.enabled {
		return nil, ErrDesktopDisabled
	}
	ops := t.ops
	if ops == nil {
		ops = lazyDesktopOps()
	}
	if ops == nil || ops.FocusWindow == nil {
		return nil, ErrWindowUnsupported
	}
	defer touchDesktopIdle()
	var a FocusWindowArgs
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, fmt.Errorf("invalid args: %w", err)
	}
	if a.ID == "" {
		return nil, errors.New("invalid args: id is required")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := ops.FocusWindow(a.ID); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"ok": true, "id": a.ID})
}

// ErrWindowUnsupported 当前平台没有窗口枚举/聚焦实现（如 macOS、Wayland）。
var ErrWindowUnsupported = errors.New("window_unsupported: 当前平台暂不支持窗口枚举/聚焦")

// encodeWindowID 把平台句柄编码成十进制字符串（所有平台共用）。用十进制而非十六进制，
// 是因为句柄本身是无符号整数，十进制往返无歧义；前端/模型也不需要理解进制。
func encodeWindowID(handle uint64) string { return strconv.FormatUint(handle, 10) }

// decodeWindowID 解析 encodeWindowID 的结果。空串或非法数字返回错误。
func decodeWindowID(id string) (uint64, error) {
	if id == "" {
		return 0, errors.New("empty window id")
	}
	v, err := strconv.ParseUint(id, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid window id %q: %w", id, err)
	}
	return v, nil
}
