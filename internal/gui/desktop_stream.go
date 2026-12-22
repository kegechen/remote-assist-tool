package gui

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

// POST /api/desktop/stream：把被控端的 desktop_stream 二进制推流直接以
// [4字节大端长度][36字节帧头 + 裸编码 payload] 推送给浏览器，省去 GUI↔浏览器侧 JSON/Base64 开销。
// 若对端是旧版 share（不支持 desktop_stream），在写出任何帧前返回 HTTP 501，前端自动回落 screen_capture 轮询。
func (s *Server) handleDesktopStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	if s.rejectWhileUpgrading(w) {
		return
	}
	c, ok := s.currentClient()
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "未连接对端"})
		return
	}
	s.serveDesktopStream(w, r, c)
}

func (s *Server) serveDesktopStream(w http.ResponseWriter, r *http.Request, c ptyClientCalls) {
	var args map[string]any
	if r.Body != nil {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16))
		if err := dec.Decode(&args); err != nil && err.Error() != "EOF" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid json: " + err.Error()})
			return
		}
	}
	if args == nil {
		args = map[string]any{}
	}
	// MCP server 与 share daemon 按 args.stream=true 启用流式分块通道。
	args["stream"] = true
	flusher, _ := w.(http.Flusher)

	// 多 lane 会话下，同一个调用相邻的帧会交替从 P2P 与 relay 两条路到达，于是这个回调
	// 会被两个读循环并发调用（help 侧的 relayLoop 与 P2P 读循环都调 HandleInbound）。
	// ResponseWriter 不是并发安全的，必须在这里串行化。这把锁还保证重排后的写出顺序：
	// 按帧头 Seq 还原发送顺序是必须的——H.264/H.265 的 P 帧与 JPEG delta 帧都对先后
	// 有依赖，交错到达后直接写给浏览器就是花屏。
	var (
		mu        sync.Mutex
		started   bool
		startedAt = time.Now()
		reorder   = newDesktopFrameReorder()
		lenBuf    [4]byte
	)
	nowMs := func() int64 { return time.Since(startedAt).Milliseconds() }
	writeFrame := func(data []byte) {
		if !started {
			started = true
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.WriteHeader(http.StatusOK)
		}
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(data)))
		_, _ = w.Write(lenBuf[:])
		_, _ = w.Write(data)
		if flusher != nil {
			flusher.Flush()
		}
	}
	// 重排缓冲里等着的帧不能只靠「下一帧到达」来推动：对端画面停住时可能很久不来
	// 新帧，那些帧就会一直卡在缓冲里。定时器每 30ms 推进一次，等够时限的就放出去。
	stopTick := make(chan struct{})
	var tickWG sync.WaitGroup
	tickWG.Add(1)
	go func() {
		defer tickWG.Done()
		t := time.NewTicker(30 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-stopTick:
				return
			case <-t.C:
				mu.Lock()
				for _, f := range reorder.tick(nowMs()) {
					writeFrame(f)
				}
				mu.Unlock()
			}
		}
	}()
	_, err := c.CallToolStream(r.Context(), "desktop_stream", args, func(stream string, data []byte) {
		if stream != "desktop" || len(data) == 0 {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		for _, f := range reorder.push(data, nowMs()) {
			writeFrame(f)
		}
	})
	// 调用收尾：停掉定时器，把重排缓冲里还留着的帧按序交付，别让画面停在半途。
	close(stopTick)
	tickWG.Wait()
	mu.Lock()
	for _, f := range reorder.flush() {
		writeFrame(f)
	}
	mu.Unlock()
	if err != nil && !started {
		msg := err.Error()
		if strings.Contains(strings.ToLower(msg), "unknown tool") {
			writeJSON(w, http.StatusNotImplemented, map[string]any{
				"ok":       false,
				"fallback": true,
				"error":    msg,
			})
			return
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": msg})
		return
	}
	if err != nil {
		// 浏览器主动取消（切换标签页、调整画质/帧率、最小化窗口或主动重连）属于正常收尾，
		// 不记作错误日志；仅记录非客户端主动取消的异常结束（如 stream_incomplete / 隧道断开）。
		if !(r.Context().Err() != nil && errors.Is(err, context.Canceled)) {
			log.Printf("desktop stream ended with error after %v: %v", time.Since(startedAt).Round(time.Millisecond), err)
		}
	}
}

type desktopInputDispatcher interface {
	DispatchTool(ctx context.Context, name string, args map[string]any, onDone func(error)) error
}

// desktopInputWait 是一次 input 调用在本地登记表里的最长存活时间（到期收尸、释放在途
// 槽位）。到期拿到的是 ctx 错误，代表「结果未知」而不是失败——远端可能仍在执行
// （慢链路 + 高画质推流占满上行时尤其常见）。这种错误绝不能当成硬失败抛给用户，
// 否则就是每 15 秒弹一次英文的 context deadline exceeded，而鼠标其实还在动。
// 变量仅为测试能缩短时限。
var desktopInputWait = 15 * time.Second

// inputResultWait 是 dispatchDesktopInput 写完之后额外等结论的时长。局域网一个往返
// 通常几十毫秒，300ms 足够让「明确拒绝」当场报出来；同时它是每批输入的等待上限——
// 前端 deskFlush 串行发送，等得越久打字越顿，慢链路上更不该在这儿堆时间。
// 等不到就按「结果未知」成功返回，迟到的拒绝由下一批补报一次。
// 变量仅为测试能缩短等待。
var inputResultWait = 300 * time.Millisecond

// inputSemWait 是在途槽位已满时，按键类批次为等一个槽位愿意多等的时间。
// 等不到也照发（写入顺序由 inputMu 保证）：隧道堵住时最要紧的是别把正在输入的
// 字丢掉，少带几批小包远好过让用户对着「输入积压过多」干瞪眼。
const inputSemWait = 1 * time.Second

// inputNoticeTTL 是迟到失败提示的有效期：过期就不再打扰用户。
const inputNoticeTTL = 5 * time.Second

// POST /api/desktop/input：远程桌面低延迟输入管线。
// 按请求到达顺序同步写入 MCP stdin（严格保序），不必等远端 RTT 返回就立刻响应浏览器，
// 消除鼠标拖动和连续打字时逐批等待 RTT 的顿挫。最多允许 6 批在途；积压满时若本批
// 仅含 move 则安全丢弃，避免慢网下鼠标移动堆积。
func (s *Server) handleDesktopInput(w http.ResponseWriter, r *http.Request) {
	if s.rejectWhileUpgrading(w) {
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	c, ok := s.currentClient()
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "未连接对端"})
		return
	}
	var args map[string]any
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16))
	if err := dec.Decode(&args); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid json: " + err.Error()})
		return
	}
	if args == nil {
		args = map[string]any{}
	}
	target := any(c)
	if s.inputClient != nil {
		target = s.inputClient // 测试注入点；生产恒为 nil
	}
	res := s.dispatchDesktopInput(target, args)
	if !res.ok {
		out := map[string]any{"ok": false, "error": res.errMsg}
		if res.connLost {
			// 连接级失败：必须让用户看到「键鼠没反应」的原因，而不是静默吞掉。
			out["conn_lost"] = true
		}
		if res.notice != "" {
			// 迟到提示已从登记表取走，丢在这里就再也不会提示了；一并带回去。
			out["notice"] = res.notice
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	if res.dropped {
		out := map[string]any{"ok": true, "dropped": true}
		if res.notice != "" {
			// 丢弃的是鼠标移动，不影响这条迟到提示照常送到前端。
			out["notice"] = res.notice
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	resp := map[string]any{"ok": true}
	if res.notice != "" {
		// 早先批次迟到的失败：只提示，不影响本批结论（前端不会因此清队列）。
		resp["notice"] = res.notice
	}
	writeJSON(w, http.StatusOK, resp)
}

// desktopInputResult 是一批输入的处理结论。
type desktopInputResult struct {
	dropped  bool   // 积压已满、纯 move 批次，安全丢弃
	ok       bool   // 是否按成功回包
	errMsg   string // ok=false 时的原因
	notice   string // 只提示不判失败的迟到失败（可为空）
	connLost bool   // 连接已断（前端要提示重连，而不是静默）
}

// dispatchDesktopInput 写入一批键鼠事件，并给出结论：
//   - dropped=true：积压已满、本批只含 move，安全丢弃。
//   - ok=true：已写入隧道；远端在 inputResultWait 内没回话就按「结果未知」算成功。
//   - ok=false：请求根本没写进去（子进程已退出等），或本批被远端明确拒绝。
//     明确拒绝不会拦下任何一批：照常发出，只把原因报一次。
//   - connLost=true：失败属于连接级（没连、隧道断、子进程退出），前端要提示重连。
//   - notice：早先批次迟到的明确失败，只用于提示，不会让本批判失败。
//
// 写入 stdin 用 inputMu 串行，保证并发到达的两批事件按顺序落到隧道上；等待结果不进锁。
func (s *Server) dispatchDesktopInput(c any, args map[string]any) (res desktopInputResult) {
	// 早先批次迟到的明确失败只作提示（notice），绝不让本批判失败：本批是另一个操作，
	// 把它贴成本批的失败会让前端误判并丢掉正在输入的按键。
	res.notice = s.takeInputNotice()
	var callErr error // 本批的明确结论
	defer func() {
		switch {
		case res.dropped:
			res.ok = true
		case callErr != nil && !desktopInputUnknown(callErr):
			res.ok, res.errMsg = false, callErr.Error()
			if desktopInputConnLost(callErr) {
				// 连接级失败：本批按失败返回，并让前端提示「连接已断开」。
				res.connLost = true
			}
		}
	}()
	res.ok = true

	onlyMove := desktopEventsOnlyMove(args["events"])
	sem := s.inputSem
	slotHeld := false
	if sem != nil {
		if onlyMove {
			select {
			case sem <- struct{}{}:
				slotHeld = true
			default:
				res.dropped = true
				return
			}
		} else {
			// 按键类批次必须送达：槽位满了等一小会儿，仍然没有就照发（见 inputSemWait）。
			// 没拿到槽位就不占用在途名额——绝不能在归还时取走别人的槽位。
			select {
			case sem <- struct{}{}:
				slotHeld = true
			case <-time.After(inputSemWait):
			}
		}
	}
	doneCh := make(chan error, 1)
	// 槽位恰好归还一次：谁先到谁还（结果路径或收尸路径），sync.Once 兜住重复。
	// slotHeld 只在启动收尸 goroutine 之前写，之后只读，无需再加锁。
	var semOnce sync.Once
	releaseSem := func() {
		if slotHeld {
			semOnce.Do(func() { <-sem })
		}
	}
	finish := func(callErr error) {
		select {
		case doneCh <- callErr:
		default:
		}
	}

	// 总时限用 desktopInputWait 收尸：别让一个永不回来的调用把 pending 永久留在表里，
	// 也保证槽位按时归还。到期拿到的是 ctx 错误 = 结果未知，不是失败。
	// 收尸协程在写 stdin 之前就挂上，保证下面任何提前返回都能把槽位还掉。
	// 它读的 slotHeld 在此之后不再被改写，无竞态。
	// 注意：这里**不在函数返回时 cancel**——返回只代表浏览器拿到答复，请求仍在隧道上，
	// ctx 要活到结果回来或 15 秒收尸，否则迟到结果会变成 context.Canceled，真正的
	// 「明确拒绝」就永远看不到了。
	dispatchCtx, dispatchCancel := context.WithTimeout(context.Background(), desktopInputWait)
	go func() {
		<-dispatchCtx.Done()
		releaseSem()
	}()
	s.inputMu.Lock()
	var err error
	if disp, has := any(c).(desktopInputDispatcher); has {
		err = disp.DispatchTool(dispatchCtx, "input", args, finish)
	} else if caller, has := any(c).(interface {
		CallTool(ctx context.Context, name string, args map[string]any) (json.RawMessage, error)
	}); has {
		go func() {
			_, callErr := caller.CallTool(dispatchCtx, "input", args)
			finish(callErr)
		}()
	} else {
		err = errNoInputPipeline
	}
	s.inputMu.Unlock()
	if err != nil {
		// 连请求都没写进去（子进程已退出等）：这才是确定的失败，立刻收尾还槽位。
		dispatchCancel()
		releaseSem()
		callErr = err
		return
	}

	// 写完就基本算数：这批事件已经按顺序落到隧道上，不必等远端 RTT（这是本管线低延迟的
	// 来源；前端 deskFlush 是串行的，在这里等满 15 秒等于让慢链路把整条输入拖住）。
	// 只再等 inputResultWait：远端明确拒绝通常很快就会回来，已到就当场报；等不到就按
	// 「结果未知」回 ok，让用户继续操作。
	// 槽位不随本地等待结束归还：请求还在隧道里就仍算「在途」，否则 6 批上限形同虚设。
	timer := time.NewTimer(inputResultWait)
	defer timer.Stop()
	select {
	case callErr = <-doneCh:
		dispatchCancel() // 结果已到：本地登记可以收了，收尸协程顺带还槽位
	case <-timer.C:
		// 结果迟到：这一批早已按「结果未知」返回，不能再把它的失败贴到下一批上——
		// 那是另一个操作（可能是别的按键、甚至对端已恢复），贴过去会让前端误判并
		// 丢弃正在输入的按键。留一次提示给前端，但不拦发。
		go func() {
			select {
			case lateErr := <-doneCh:
				if lateErr != nil && !desktopInputUnknown(lateErr) {
					s.setInputNotice(lateErr.Error())
				}
			case <-dispatchCtx.Done():
			}
			dispatchCancel() // 结果迟到但已到：收尸协程还槽位
		}()
	}
	return
}

var errNoInputPipeline = errors.New("客户端不支持输入管线")

// setInputNotice 记下一条只用于提示的迟到失败。它不会让任何一批输入被判失败，
// 前端在下一批的响应里看到它时会弹一次提示。
func (s *Server) setInputNotice(msg string) {
	s.inputErrMu.Lock()
	s.inputNotice, s.inputNoticeAt = msg, time.Now()
	s.inputErrMu.Unlock()
}

// takeInputNotice 取走最近一条迟到失败的提示，取走即清。
// 超过 inputNoticeTTL 的旧提示直接丢弃：几秒前的失败现在再弹只会让人困惑。
func (s *Server) takeInputNotice() string {
	s.inputErrMu.Lock()
	defer s.inputErrMu.Unlock()
	msg, at := s.inputNotice, s.inputNoticeAt
	s.inputNotice, s.inputNoticeAt = "", time.Time{}
	if time.Since(at) > inputNoticeTTL {
		return ""
	}
	return msg
}

// desktopInputUnknown 判断这条错误是不是「这一批结果未知」而非「确定失败」。
// 只有超时算这一类：请求已经写进隧道，远端可能已经照做，当成失败只会让前端白刷
// 一条错误、并丢掉还没发完的按键。
// 连接级失败（连接已断开、隧道丢失、MCP 子进程退出）**不算**「未知」：那正是用户
// 最需要看到提示的时候——静默吞掉会出现「键鼠毫无反应、界面一声不吭」。
func desktopInputUnknown(err error) bool {
	if err == nil {
		return false
	}
	// 注意：不把 context.Canceled 算进来——它多数来自连接拆除，属于连接级失败。
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	s := err.Error()
	if strings.Contains(s, "tunnel_lost") || strings.Contains(s, "not_connected") ||
		strings.Contains(s, "mcp process exited") ||
		strings.Contains(s, context.Canceled.Error()) {
		return false
	}
	return strings.Contains(s, "context deadline exceeded") ||
		strings.Contains(s, "deadline_exceeded")
}

// desktopInputConnLost 判断这条错误是不是连接级失败（连接已断、隧道丢失、MCP 子进程退出）。
// 这类失败必须让用户看到提示，不能静默吞掉——否则会出现「键鼠完全没反应、界面一声不吭」。
// 口径与 desktopInputUnknown 保持一致：Canceled 来自连接拆除，也归这一类。
func desktopInputConnLost(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "not_connected") ||
		strings.Contains(s, "tunnel_lost") ||
		strings.Contains(s, "mcp process exited") ||
		strings.Contains(s, context.Canceled.Error())
}

func desktopEventsOnlyMove(v any) bool {
	list, ok := v.([]any)
	if !ok || len(list) == 0 {
		return false
	}
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok || m["type"] != "move" {
			return false
		}
	}
	return true
}
