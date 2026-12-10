package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
)

// TestWindowIDRoundTrip 锁定 ID 编解码：十进制编码，往返一致，空串/非法串报错。
func TestWindowIDRoundTrip(t *testing.T) {
	for _, h := range []uint64{0, 1, 0x00A1B2C3, 0xFFFFFFFFFFFFFFFF} {
		id := encodeWindowID(h)
		got, err := decodeWindowID(id)
		if err != nil {
			t.Fatalf("decode(%q) 出错: %v", id, err)
		}
		if got != h {
			t.Fatalf("往返不一致: %d -> %q -> %d", h, id, got)
		}
	}
	if _, err := decodeWindowID(""); err == nil {
		t.Fatal("空 ID 应报错")
	}
	if _, err := decodeWindowID("0x10"); err == nil {
		t.Fatal("非法 ID（含 0x 前缀）应报错")
	}
	if _, err := decodeWindowID("-1"); err == nil {
		t.Fatal("负数 ID 应报错")
	}
}

func fakeWindowOps(wins []WindowInfo, listErr, focusErr error) (*DesktopOps, *[]string) {
	var focused []string
	ops := &DesktopOps{
		ListWindows: func() ([]WindowInfo, error) { return wins, listErr },
		FocusWindow: func(id string) error {
			focused = append(focused, id)
			return focusErr
		},
	}
	return ops, &focused
}

func runList(t *testing.T, tool *ListWindowsTool) (ListWindowsResult, error) {
	t.Helper()
	out, err := tool.Run(context.Background(), nil, nil)
	if err != nil {
		return ListWindowsResult{}, err
	}
	var r ListWindowsResult
	if e := json.Unmarshal(out, &r); e != nil {
		t.Fatal(e)
	}
	return r, nil
}

// TestListWindowsTool 覆盖枚举成功、禁用、平台不支持三条路径。
func TestListWindowsTool(t *testing.T) {
	wins := []WindowInfo{
		{ID: "100", Title: "Notepad", X: 10, Y: 20, W: 800, H: 600},
		{ID: "200", Title: "cmd", Minimized: true, Focused: true},
	}
	ops, _ := fakeWindowOps(wins, nil, nil)

	r, err := runList(t, &ListWindowsTool{enabled: true, ops: ops})
	if err != nil {
		t.Fatal(err)
	}
	if r.Count != 2 || len(r.Windows) != 2 {
		t.Fatalf("应返回 2 个窗口，实际 count=%d len=%d", r.Count, len(r.Windows))
	}
	if r.Windows[0].Title != "Notepad" || r.Windows[0].X != 10 {
		t.Fatalf("第一个窗口字段不对: %+v", r.Windows[0])
	}
	if !r.Windows[1].Minimized || !r.Windows[1].Focused {
		t.Fatalf("第二个窗口的状态位不对: %+v", r.Windows[1])
	}

	// 未启用：desktop_disabled
	if _, err := runList(t, &ListWindowsTool{enabled: false, ops: ops}); !errors.Is(err, ErrDesktopDisabled) {
		t.Fatalf("未启用应返回 ErrDesktopDisabled，实际 %v", err)
	}
	// 平台不支持：ops.ListWindows==nil
	if _, err := runList(t, &ListWindowsTool{enabled: true, ops: &DesktopOps{}}); !errors.Is(err, ErrWindowUnsupported) {
		t.Fatalf("未实现平台应返回 ErrWindowUnsupported，实际 %v", err)
	}
	// 枚举报错透传
	badOps, _ := fakeWindowOps(nil, errors.New("boom"), nil)
	if _, err := runList(t, &ListWindowsTool{enabled: true, ops: badOps}); err == nil {
		t.Fatal("枚举错误应透传")
	}
}

// TestListWindowsToolEmptyResult 空列表应序列化成 count=0、windows=[]（不是 null）。
func TestListWindowsToolEmptyResult(t *testing.T) {
	ops, _ := fakeWindowOps(nil, nil, nil)
	out, err := (&ListWindowsTool{enabled: true, ops: ops}).Run(context.Background(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	json.Unmarshal(out, &raw)
	if string(raw["windows"]) != "[]" {
		t.Fatalf("空列表应序列化为 []，实际 %s", raw["windows"])
	}
	if string(raw["count"]) != "0" {
		t.Fatalf("count 应为 0，实际 %s", raw["count"])
	}
}

// TestFocusWindowTool 覆盖聚焦成功（ID 传给后端）、必填校验、禁用、不支持、后端报错。
func TestFocusWindowTool(t *testing.T) {
	ops, focused := fakeWindowOps(nil, nil, nil)
	tool := &FocusWindowTool{enabled: true, ops: ops}

	out, err := tool.Run(context.Background(), json.RawMessage(`{"id":"4242"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(*focused) != 1 || (*focused)[0] != "4242" {
		t.Fatalf("后端应收到 id=4242，实际 %v", *focused)
	}
	var res map[string]any
	json.Unmarshal(out, &res)
	if res["ok"] != true || res["id"] != "4242" {
		t.Fatalf("返回结果不对: %v", res)
	}

	// 缺 id
	if _, err := tool.Run(context.Background(), json.RawMessage(`{}`), nil); err == nil {
		t.Fatal("缺 id 应报错")
	}
	// 禁用
	if _, err := (&FocusWindowTool{enabled: false, ops: ops}).Run(context.Background(), json.RawMessage(`{"id":"1"}`), nil); !errors.Is(err, ErrDesktopDisabled) {
		t.Fatalf("未启用应返回 ErrDesktopDisabled，实际 %v", err)
	}
	// 平台不支持
	if _, err := (&FocusWindowTool{enabled: true, ops: &DesktopOps{}}).Run(context.Background(), json.RawMessage(`{"id":"1"}`), nil); !errors.Is(err, ErrWindowUnsupported) {
		t.Fatalf("未实现平台应返回 ErrWindowUnsupported，实际 %v", err)
	}
	// 后端报错（如前台锁定）
	badOps, _ := fakeWindowOps(nil, nil, errors.New("SetForegroundWindow refused"))
	if _, err := (&FocusWindowTool{enabled: true, ops: badOps}).Run(context.Background(), json.RawMessage(`{"id":"1"}`), nil); err == nil {
		t.Fatal("后端错误应透传")
	}
}

// TestListWindowsTruncates 超过上限时只返回前 listWindowsMax 个并置 truncated，
// 防止极端多窗口桌面把响应撑到超过 relay 4MiB 消息上限。
func TestListWindowsTruncates(t *testing.T) {
	many := make([]WindowInfo, listWindowsMax+50)
	for i := range many {
		many[i] = WindowInfo{ID: strconv.Itoa(i), Title: "w"}
	}
	ops, _ := fakeWindowOps(many, nil, nil)
	r, err := runList(t, &ListWindowsTool{enabled: true, ops: ops})
	if err != nil {
		t.Fatal(err)
	}
	if !r.Truncated {
		t.Fatal("超过上限应置 truncated")
	}
	if r.Count != listWindowsMax || len(r.Windows) != listWindowsMax {
		t.Fatalf("应截断到 %d，实际 count=%d len=%d", listWindowsMax, r.Count, len(r.Windows))
	}
}

// TestWindowIDEncodeIsDecimal 钉住编码是十进制：若改成十六进制，focus_window 的既有调用会失效。
func TestWindowIDEncodeIsDecimal(t *testing.T) {
	if got := encodeWindowID(255); got != "255" {
		t.Fatalf("应为十进制 255，实际 %q", got)
	}
	if _, err := strconv.Atoi(encodeWindowID(255)); err != nil {
		t.Fatalf("编码结果应可被十进制解析: %v", err)
	}
}
