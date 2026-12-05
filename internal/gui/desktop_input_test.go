package gui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// dispatchClient 冒充 MCPClient：DispatchTool 立刻“写成功”，结果由测试决定何时、以何错误回报。
// 和真实 MCPClient 一样按 ctx 收尸：ctx 结束后回调一定会来（带 ctx 错误）。
type dispatchClient struct {
	onDone chan func(error)
	got    chan map[string]any
	// blockUntilCtx：不主动回调，只在 ctx 收尸时回一次（等价远端迟迟不回）。
	blockUntilCtx bool
}

func (d *dispatchClient) CallTool(_ context.Context, _ string, _ map[string]any) (json.RawMessage, error) {
	return nil, nil
}

func (d *dispatchClient) CallToolStream(_ context.Context, _ string, _ map[string]any, _ func(string, []byte)) (json.RawMessage, error) {
	return nil, nil
}

func (d *dispatchClient) DispatchTool(ctx context.Context, _ string, args map[string]any, onDone func(error)) error {
	if d.got != nil {
		d.got <- args
	}
	d.onDone <- onDone
	if d.blockUntilCtx {
		go func() {
			<-ctx.Done()
			onDone(ctx.Err())
		}()
	}
	return nil
}

func newInputTestServer(c *dispatchClient) *Server {
	s := NewServer("nonexistent-remote-bin", "")
	s.client = &MCPClient{}
	s.connected = true
	s.inputClient = c
	return s
}

func postInput(t *testing.T, s *Server, body string) (int, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/desktop/input", bytesReader(body))
	req.Header.Set("X-Auth-Token", s.Token())
	rec := httptest.NewRecorder()
	s.handleDesktopInput(rec, req)
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应不是 JSON: %s", rec.Body.String())
	}
	return rec.Code, out
}

// 远端迟迟不回报（慢链路）：不能当成输入失败，不能把 context deadline exceeded 抛给浏览器。
func TestDesktopInputSlowPeerIsNotAnError(t *testing.T) {
	old := inputResultWait
	inputResultWait = 50 * time.Millisecond
	defer func() { inputResultWait = old }()

	// 与真实 MCPClient 一样按 ctx 收尸（remote 端用 CallTool，回调最终一定来），
	// 但远端回包被上行流量堵住：远超 inputResultWait 才轮得到它。
	dc := &dispatchClient{onDone: make(chan func(error), 4), blockUntilCtx: true}
	s := newInputTestServer(dc)

	code, out := postInput(t, s, `{"display":0,"events":[{"type":"key_down","key":"a"}]}`)
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("等不到远端结果时应返回 ok（结果未知≠失败），实际 %d %v", code, out)
	}
	if _, bad := out["error"]; bad {
		t.Fatalf("结果未知不应带错误: %v", out)
	}
}

// 被控端确实拒绝（比如没开 --enable-desktop）：这是确定的失败，必须报出来。
func TestDesktopInputRealFailureIsReported(t *testing.T) {
	dc := &dispatchClient{onDone: make(chan func(error), 4)}
	s := newInputTestServer(dc)
	go func() {
		fn := <-dc.onDone
		fn(errorsNew("desktop_disabled: remote desktop not enabled"))
	}()

	code, out := postInput(t, s, `{"display":0,"events":[{"type":"key_down","key":"a"}]}`)
	if code != http.StatusOK || out["ok"] != false {
		t.Fatalf("对端明确拒绝时应报失败，实际 %d %v", code, out)
	}
	if msg, _ := out["error"].(string); !strings.Contains(msg, "desktop_disabled") {
		t.Fatalf("应带回原始错误，实际 %v", out)
	}
}

// 上一批被明确拒绝时，本批照发但把原因补报一次：既不能吞掉正在输入的字，
// 也不能让「没开远程桌面」这种问题无声无息。
func TestDesktopInputPreviousFailureCarriedForward(t *testing.T) {
	dc := &dispatchClient{onDone: make(chan func(error), 8), got: make(chan map[string]any, 4)}
	s := newInputTestServer(dc)

	// 远端对每一批都立即拒绝（未开 --enable-desktop 就是这样）。
	go func() {
		for fn := range dc.onDone {
			fn(errorsNew("desktop_disabled: remote desktop not enabled"))
		}
	}()
	// 补报走的是「上一批」记录，与是否被收尸无关：直接放一条进去。
	s.setInputErr("desktop_disabled: remote desktop not enabled")

	code, out := postInput(t, s, `{"display":0,"events":[{"type":"key_down","key":"b"}]}`)
	if code != http.StatusOK || out["ok"] != false {
		t.Fatalf("上一批的拒绝应在下一批补报: %d %v", code, out)
	}
	if msg, _ := out["error"].(string); !strings.Contains(msg, "desktop_disabled") {
		t.Fatalf("补报的应是上一批原因，实际 %v", out)
	}
	select {
	case <-dc.got:
	default:
		t.Fatal("带补报的本批也必须照常写进隧道")
	}
}

// 超时（deadline_exceeded）是“结果未知”，不能当成下一批要补报的确定失败。
func TestDesktopInputUnknownNotCarriedForward(t *testing.T) {
	old := inputResultWait
	inputResultWait = 30 * time.Millisecond
	defer func() { inputResultWait = old }()

	dc := &dispatchClient{onDone: make(chan func(error), 4)}
	s := newInputTestServer(dc)

	// 第一批：回报 context.DeadlineExceeded。
	go func() { (<-dc.onDone)(context.DeadlineExceeded) }()
	if code, out := postInput(t, s, `{"display":0,"events":[{"type":"move","x":0.1,"y":0.1}]}`); code != http.StatusOK || out["ok"] != true {
		t.Fatalf("超时批次本身不应判失败: %d %v", code, out)
	}

	// 第二批成功：上一批的超时不得污染它。
	go func() { (<-dc.onDone)(nil) }()
	if code, out := postInput(t, s, `{"display":0,"events":[{"type":"move","x":0.2,"y":0.2}]}`); code != http.StatusOK || out["ok"] != true {
		t.Fatalf("超时是“结果未知”，不应污染下一批: %d %v", code, out)
	}
}

// 结果未知后槽位要按时还回去：每批都等满 15 秒才释放，6 个槽位很快耗尽，
// 连打字都会被当成积压丢掉。
func TestDesktopInputTimeoutReleasesSlot(t *testing.T) {
	old := inputResultWait
	inputResultWait = 20 * time.Millisecond
	defer func() { inputResultWait = old }()
	oldW := desktopInputWait
	desktopInputWait = 80 * time.Millisecond
	defer func() { desktopInputWait = oldW }()

	dc := &dispatchClient{onDone: make(chan func(error), 4)}
	s := newInputTestServer(dc)
	// 远端迟迟不回，只有 ctx 收尸时会来一次带 deadline 的回调。

	if code, out := postInput(t, s, `{"display":0,"events":[{"type":"key_down","key":"a"}]}`); code != http.StatusOK || out["ok"] != true {
		t.Fatalf("结果未知应返回 ok: %d %v", code, out)
	}
	// 取消后真实 MCPClient 的回调会再来一次；槽位必须仍只归还一次，不能把信号量还穿。
	time.Sleep(120 * time.Millisecond)
	if n := len(s.inputSem); n != 0 {
		t.Fatalf("收尸后应释放在途槽位且只还一次，实际仍占用 %d 个", n)
	}
}

// 槽位占满时按键批次仍要送达（最多等 inputSemWait），不能把正在输入的字丢掉。
func TestDesktopInputKeyBatchDeliveredWhenBacklogged(t *testing.T) {
	old := inputResultWait
	inputResultWait = 20 * time.Millisecond
	defer func() { inputResultWait = old }()

	dc := &dispatchClient{onDone: make(chan func(error), 4), got: make(chan map[string]any, 1)}
	s := newInputTestServer(dc)
	for i := 0; i < cap(s.inputSem); i++ {
		s.inputSem <- struct{}{}
	}
	defer func() {
		for i := 0; i < cap(s.inputSem); i++ {
			<-s.inputSem
		}
	}()

	go func() {
		<-dc.onDone
	}() // 不主动回报：只看这一批有没有写进隧道
	start := time.Now()
	code, out := postInput(t, s, `{"display":0,"events":[{"type":"key_down","key":"a"}]}`)
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("积压时按键批次也应送达: %d %v", code, out)
	}
	select {
	case <-dc.got:
	default:
		t.Fatal("积压时按键批次没有写进隧道")
	}
	// 没拿到槽位就照发，不能顺手 ‹-sem 把别人的槽位吃掉
	if n := len(s.inputSem); n != cap(s.inputSem) {
		t.Fatalf("未持槽位的批次不该动信号量，实际占用 %d/%d", n, cap(s.inputSem))
	}
	if waited := time.Since(start); waited > inputSemWait+3*time.Second {
		t.Fatalf("等槽位不应超过 inputSemWait 太多，实际 %v", waited)
	}
}

// 请求根本没写进隧道（子进程已退出等）：这是确定失败，且槽位也要还回来。
func TestDesktopInputWriteFailureReleasesSlot(t *testing.T) {
	dc := &dispatchClient{onDone: make(chan func(error), 4)}
	s := newInputTestServer(dc)
	s.inputClient = writeFailClient{}
	if code, out := postInput(t, s, `{"display":0,"events":[{"type":"key_down","key":"a"}]}`); code != http.StatusOK || out["ok"] != false {
		t.Fatalf("写失败应报失败: %d %v", code, out)
	}
	if n := len(s.inputSem); n != 0 {
		t.Fatalf("写失败路径也必须归还槽位，实际仍占用 %d 个", n)
	}
}

// writeFailClient 的 DispatchTool 在写 stdin 时失败。
type writeFailClient struct{}

func (writeFailClient) DispatchTool(context.Context, string, map[string]any, func(error)) error {
	return errorsNew("write to mcp: broken pipe")
}

// 纯 move 批次积压满了就直接丢，不排队——鼠标拖动的中间位置丢掉没有副作用。
func TestDesktopInputMoveBatchDroppedWhenBacklogged(t *testing.T) {
	dc := &dispatchClient{onDone: make(chan func(error), 8)}
	s := newInputTestServer(dc)
	for i := 0; i < cap(s.inputSem); i++ {
		s.inputSem <- struct{}{}
	}
	defer func() {
		for i := 0; i < cap(s.inputSem); i++ {
			<-s.inputSem
		}
	}()

	code, out := postInput(t, s, `{"display":0,"events":[{"type":"move","x":0.1,"y":0.1}]}`)
	if code != http.StatusOK || out["ok"] != true || out["dropped"] != true {
		t.Fatalf("纯 move 积压时应直接丢弃: %d %v", code, out)
	}
	select {
	case <-dc.onDone:
		t.Fatal("被丢弃的批次不应写入隧道")
	default:
	}
}

func TestDesktopInputUnknownClassify(t *testing.T) {
	unknown := []string{
		"context deadline exceeded",
		"tunnel_lost: no response within deadline",
		"deadline_exceeded: tool input: deadline_exceeded",
		"mcp process exited",
		"not_connected: 隧道已断开",
	}
	for _, m := range unknown {
		if !desktopInputUnknown(errorsNew(m)) {
			t.Errorf("%q 应判为结果未知", m)
		}
	}
	known := []string{
		"desktop_disabled: 未开启",
		"invalid args: events[0] (move) failed after 0 applied: SetCursorPos 失败",
		"desktop_unsupported: 不支持",
	}
	for _, m := range known {
		if desktopInputUnknown(errorsNew(m)) {
			t.Errorf("%q 不应判为结果未知", m)
		}
	}
}

// errorsNew 小工具，避免为一条用例引入额外 import。
func errorsNew(s string) error { return &plainErr{s} }

type plainErr struct{ s string }

func (e *plainErr) Error() string { return e.s }

func bytesReader(s string) *strings.Reader { return strings.NewReader(s) }
