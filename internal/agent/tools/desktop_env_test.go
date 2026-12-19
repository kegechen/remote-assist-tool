package tools

import (
	"encoding/json"
	"errors"
	"image"
	"strings"
	"testing"
)

func TestListWindowsEnvField(t *testing.T) {
	f := &fakeOps{rect: image.Rect(0, 0, 1000, 800)}
	ops := f.ops()
	ops.ListWindows = func() ([]WindowInfo, error) { return []WindowInfo{{ID: "7", Title: "App"}}, nil }

	// 锁屏：结果带 env: locked。
	ops.Env = func() string { return "locked" }
	tool := &ListWindowsTool{enabled: true, ops: ops}
	out, err := tool.Run(t.Context(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var res ListWindowsResult
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatal(err)
	}
	if res.Env != "locked" || res.Count != 1 {
		t.Fatalf("结果不符: %+v", res)
	}

	// 正常交互桌面：省略 env（不往每帧/每次枚举里塞无信息字段）。
	ops.Env = func() string { return "interactive" }
	out, err = tool.Run(t.Context(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	res = ListWindowsResult{}
	json.Unmarshal(out, &res)
	if res.Env != "" || strings.Contains(string(out), `"env"`) {
		t.Fatalf("interactive 不应输出 env: %s", out)
	}

	// 后端未实现 Env：同样省略。
	ops.Env = nil
	out, _ = tool.Run(t.Context(), nil, nil)
	if strings.Contains(string(out), `"env"`) {
		t.Fatalf("无 Env 后端不应输出 env: %s", out)
	}
}

func TestScreenCaptureErrorCarriesEnv(t *testing.T) {
	f := &fakeOps{rect: image.Rect(0, 0, 1000, 800)}
	ops := f.ops()
	ops.Capture = func(int) (*image.RGBA, image.Rectangle, error) {
		return nil, image.Rectangle{}, errors.New("BitBlt: 拒绝访问")
	}
	ops.Env = func() string { return "locked" }
	sc := &ScreenCaptureTool{enabled: true, ops: ops}
	_, err := sc.Run(t.Context(), nil, nil)
	if err == nil {
		t.Fatal("抓屏失败应报错")
	}
	if !strings.Contains(err.Error(), "env=locked") || !strings.Contains(err.Error(), "BitBlt") {
		t.Fatalf("错误应带 env=locked 且保留原始原因: %v", err)
	}
	// interactive 时保持原样，不给普通失败加噪声。
	ops.Env = func() string { return "interactive" }
	if _, err := sc.Run(t.Context(), nil, nil); err == nil || strings.Contains(err.Error(), "env=") {
		t.Fatalf("interactive 失败不应带 env: %v", err)
	}
}
