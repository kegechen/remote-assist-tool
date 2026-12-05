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
	// reply/delay：模拟远端在 delay 后回一个明确结果。
	reply string
	delay time.Duration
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
	switch {
	case d.reply != "":
		go func() {
			select {
			case <-time.After(d.delay):
				onDone(errorsNew(d.reply))
			case <-ctx.Done():
			}
		}()
	case d.blockUntilCtx:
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
	old := inputResultWait
	inputResultWait = 2 * time.Second // 不靠 300ms 内的调度碰运气
	defer func() { inputResultWait = old }()
	oldW := desktopInputWait
	desktopInputWait = 3 * time.Second
	defer func() { desktopInputWait = oldW }()

	dc := &dispatchClient{onDone: make(chan func(error), 4), reply: "desktop_disabled: remote desktop not enabled"}
	s := newInputTestServer(dc)

	code, out := postInput(t, s, `{"display":0,"events":[{"type":"key_down","key":"a"}]}`)
	if code != http.StatusOK || out["ok"] != false {
		t.Fatalf("对端明确拒绝时应报失败，实际 %d %v", code, out)
	}
	if msg, _ := out["error"].(string); !strings.Contains(msg, "desktop_disabled") {
		t.Fatalf("应带回原始错误，实际 %v", out)
	}
	// 结果正常到达的路径也要把在途槽位还掉（由收尸协程统一归还，sync.Once 防双还）。
	if !waitFor(func() bool { return len(s.inputSem) == 0 }, time.Second) {
		t.Fatalf("结果到达后应归还槽位，实际仍占用 %d", len(s.inputSem))
	}
}

// 迟到的明确拒绝（超过 inputResultWait 才回来）不能贴成下一批的失败：
// 那一批是另一个操作，贴过去会让前端清掉正在输入的按键。只作提示。
func TestDesktopInputLateFailureIsNoticeOnly(t *testing.T) {
	old := inputResultWait
	inputResultWait = 30 * time.Millisecond
	defer func() { inputResultWait = old }()
	oldW := desktopInputWait
	desktopInputWait = 3 * time.Second
	defer func() { desktopInputWait = oldW }()

	dc := &dispatchClient{onDone: make(chan func(error), 8), reply: "desktop_disabled: late", delay: 150 * time.Millisecond, got: make(chan map[string]any, 4)}
	s := newInputTestServer(dc)

	// 第一批：结果在本批返回之后才到。
	if _, out := postInput(t, s, `{"display":0,"events":[{"type":"key_down","key":"a"}]}`); out["ok"] != true {
		t.Fatalf("迟到结果不应判第一批失败: %v", out)
	}
	// 等迟到结果写入提示。
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.inputErrMu.Lock()
		has := s.inputNotice != ""
		s.inputErrMu.Unlock()
		if has {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 第二批：不得被判失败（否则前端会清队列丢字），但可以带提示。
	code, out := postInput(t, s, `{"display":0,"events":[{"type":"key_down","key":"b"}]}`)
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("迟到的拒绝不得贴成下一批的失败: %d %v", code, out)
	}
	if _, bad := out["error"]; bad {
		t.Fatalf("迟到的拒绝不应以 error 形式出现: %v", out)
	}
	if msg, _ := out["notice"].(string); !strings.Contains(msg, "desktop_disabled") {
		t.Fatalf("迟到的拒绝应以 notice 提示一次，实际 %v", out)
	}
	// 取走即清，第三批不再重复弹。
	if _, out := postInput(t, s, `{"display":0,"events":[{"type":"key_down","key":"c"}]}`); out["notice"] != nil {
		t.Fatalf("提示只报一次: %v", out)
	}
}

// 连接级失败（没连、隧道断、MCP 子进程退出）必须让用户看到，不能静默吞成「结果未知」。
func TestDesktopInputConnLostIsWarned(t *testing.T) {
	for _, msg := range []string{"not_connected: 隧道已断开", "tunnel_lost: 隧道已断开", "mcp process exited", "context canceled"} {
		if desktopInputUnknown(errorsNew(msg)) {
			t.Errorf("%q 是连接级失败，不该算「结果未知」", msg)
		}
		if !desktopInputConnLost(errorsNew(msg)) {
			t.Errorf("%q 应识别为连接级失败", msg)
		}
	}
	if !desktopInputConnLost(context.Canceled) {
		t.Error("context.Canceled 应识别为连接级失败")
	}
	old := inputResultWait
	inputResultWait = 2 * time.Second
	defer func() { inputResultWait = old }()

	dc := &dispatchClient{onDone: make(chan func(error), 4), reply: "not_connected: 隧道已断开"}
	s := newInputTestServer(dc)
	code, out := postInput(t, s, `{"display":0,"events":[{"type":"key_down","key":"a"}]}`)
	if code != http.StatusOK || out["ok"] != false || out["conn_lost"] != true {
		t.Fatalf("连接级失败应报失败并带 conn_lost: %d %v", code, out)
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

// 本地等不到结果就返回了，但请求还在隧道里：这段「在途」不能被提前归还，
// 否则 6 批上限形同虚设（慢链路上正是最需要它的时候）。收尸（15s）才归还。
func TestDesktopInputSlotHeldWhileInFlight(t *testing.T) {
	old := inputResultWait
	inputResultWait = 20 * time.Millisecond
	defer func() { inputResultWait = old }()
	oldW := desktopInputWait
	// 收尸窗口放得足够长（2s），断言就不会被 CI 卡顿抢在收尸之后跑而误报。
	desktopInputWait = 2 * time.Second
	defer func() { desktopInputWait = oldW }()

	dc := &dispatchClient{onDone: make(chan func(error), 4), blockUntilCtx: true}
	s := newInputTestServer(dc)

	if code, out := postInput(t, s, `{"display":0,"events":[{"type":"key_down","key":"a"}]}`); code != http.StatusOK || out["ok"] != true {
		t.Fatalf("结果未知应返回 ok: %d %v", code, out)
	}
	// 返回后的一小段时间内槽位必须一直被占着（请求仍在隧道里）。
	if !waitFor(func() bool { return len(s.inputSem) == 1 }, 300*time.Millisecond) {
		t.Fatalf("请求仍在隧道里时应继续占用槽位，实际 %d", len(s.inputSem))
	}
	if !waitFor(func() bool { return len(s.inputSem) == 0 }, 5*time.Second) {
		t.Fatalf("收尸后应释放在途槽位，实际仍占用 %d 个", len(s.inputSem))
	}
	// 收尸 + 回调都来过之后，槽位不能被还穿。
	time.Sleep(50 * time.Millisecond)
	if n := len(s.inputSem); n != 0 {
		t.Fatalf("槽位只能归还一次，实际被还穿到 %d", n)
	}
}

// 槽位占满时按键批次仍要送达（最多等 inputSemWait），不能把正在输入的字丢掉。
func TestDesktopInputKeyBatchDeliveredWhenBacklogged(t *testing.T) {
	old := inputResultWait
	inputResultWait = 20 * time.Millisecond
	defer func() { inputResultWait = old }()
	oldW := desktopInputWait
	desktopInputWait = 300 * time.Millisecond
	defer func() { desktopInputWait = oldW }()

	dc := &dispatchClient{onDone: make(chan func(error), 4), got: make(chan map[string]any, 1), blockUntilCtx: true}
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

// waitFor 轮询等待条件成立，避免用固定 sleep 赌调度（CI 慢机上会 flaky）。
func waitFor(cond func() bool, limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return cond()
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

// 本批被明确拒绝时，刚取走的迟到提示也要一起带回：取走即清的语义不能让它凭空消失。
func TestDesktopInputFailureStillCarriesNotice(t *testing.T) {
	old := inputResultWait
	inputResultWait = 2 * time.Second
	defer func() { inputResultWait = old }()

	dc := &dispatchClient{onDone: make(chan func(error), 4), reply: "desktop_disabled: now"}
	s := newInputTestServer(dc)
	s.setInputNotice("tunnel_lost: earlier")
	_, out := postInput(t, s, `{"display":0,"events":[{"type":"key_down","key":"a"}]}`)
	if out["ok"] != false {
		t.Fatalf("本批被明确拒绝应按失败返回: %v", out)
	}
	if msg, _ := out["notice"].(string); !strings.Contains(msg, "tunnel_lost") {
		t.Fatalf("本批失败时也应带回迟到提示，实际 %v", out)
	}
}

// 纯 move 批次被丢弃时，刚取走的迟到提示不能跟着一起丢：那是另一个操作的结果。
func TestDesktopInputDroppedBatchStillCarriesNotice(t *testing.T) {
	dc := &dispatchClient{onDone: make(chan func(error), 4), reply: "desktop_disabled: late"}
	s := newInputTestServer(dc)
	s.setInputNotice("desktop_disabled: late")
	for i := 0; i < cap(s.inputSem); i++ {
		s.inputSem <- struct{}{}
	}
	defer func() {
		for i := 0; i < cap(s.inputSem); i++ {
			<-s.inputSem
		}
	}()
	_, out := postInput(t, s, `{"display":0,"events":[{"type":"move","x":0.1,"y":0.1}]}`)
	if out["dropped"] != true {
		t.Fatalf("积压时纯 move 应被丢弃: %v", out)
	}
	if msg, _ := out["notice"].(string); !strings.Contains(msg, "desktop_disabled") {
		t.Fatalf("被丢弃的批次也应带回迟到提示，实际 %v", out)
	}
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
	// 只有「这一批结果未知」算未知；连接级失败必须让用户看到（见 ConnLost 用例）。
	unknown := []string{
		"context deadline exceeded",
		"deadline_exceeded: tool input: deadline_exceeded",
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
