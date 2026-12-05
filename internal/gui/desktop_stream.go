package gui

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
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

	started := false
	var lenBuf [4]byte
	_, err := c.CallToolStream(r.Context(), "desktop_stream", args, func(stream string, data []byte) {
		if stream != "desktop" || len(data) == 0 {
			return
		}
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
	})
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
	dropped, ok, errMsg := s.dispatchDesktopInput(target, args)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": errMsg})
		return
	}
	if dropped {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "dropped": true})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// dispatchDesktopInput 写入一批键鼠事件，并给出结论：
//   - dropped=true：积压已满、本批只含 move，安全丢弃。
//   - ok=true：已写入隧道；远端在 inputResultWait 内没回话就按「结果未知」算成功。
//   - ok=false：请求根本没写进去（子进程已退出等），或本批 / 上一批被远端明确拒绝。
//     明确拒绝不会拦下任何一批：照常发出，只把原因报一次。
//
// 写入 stdin 用 inputMu 串行，保证并发到达的两批事件按顺序落到隧道上；等待结果不进锁。
func (s *Server) dispatchDesktopInput(c any, args map[string]any) (dropped, ok bool, errMsg string) {
	// 上一批被远端明确拒绝（如未开启 --enable-desktop）：补报一次，但不拦本批——
	// 拦下只会让用户输入的字消失，而对端一旦启用就该立刻恢复。
	// 取走即清空（takeInputErr），不会无限期带同一条旧错误；本批自己也有明确拒绝时以本批为准。
	prevErr := s.takeInputErr()
	var callErr error // 本批的明确结论；defer 里统一合成返回值
	ok = true
	defer func() {
		switch {
		case dropped:
			ok = true
		case callErr != nil && !desktopInputUnknown(callErr):
			ok, errMsg = false, callErr.Error()
		case prevErr != "":
			ok, errMsg = false, prevErr
		}
	}()

	onlyMove := desktopEventsOnlyMove(args["events"])
	sem := s.inputSem
	slotHeld := false
	if sem != nil {
		if onlyMove {
			select {
			case sem <- struct{}{}:
				slotHeld = true
			default:
				return true, true, ""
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
		if slotHeld && sem != nil {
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
	dispatchCtx, dispatchCancel := context.WithTimeout(context.Background(), desktopInputWait)
	defer dispatchCancel()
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
		// 连请求都没写进去（子进程已退出等）：这才是确定的失败，立刻还槽位。
		releaseSem()
		callErr = err
		return
	}

	// 写完就基本算数：这批事件已经按顺序落到隧道上，不必等远端 RTT（这是本管线低延迟的
	// 来源；前端 deskFlush 是串行的，在这里等满 15 秒等于让慢链路把整条输入拖住）。
	// 只再等 inputResultWait：远端明确拒绝通常很快就会回来，已到就当场报；等不到就按
	// 「结果未知」回 ok，让用户继续操作。
	// 结果先到就当场还；没等到则由 dispatchCtx 到期收尸时还（releaseSem 幂等）。
	timer := time.NewTimer(inputResultWait)
	defer timer.Stop()
	select {
	case callErr = <-doneCh:
		releaseSem()
	case <-timer.C:
		// 结果迟到：明确拒绝本来该报给用户的，只能记下来由下一批补报一次。
		go func() {
			select {
			case lateErr := <-doneCh:
				if lateErr != nil && !desktopInputUnknown(lateErr) {
					s.setInputErr(lateErr.Error())
				}
			case <-dispatchCtx.Done():
			}
		}()
	}
	return
}

var errNoInputPipeline = errors.New("客户端不支持输入管线")

// setInputErr 记下最近一次被远端明确拒绝的输入，等下一批补报一次。
func (s *Server) setInputErr(msg string) {
	s.inputErrMu.Lock()
	s.inputLastErr = msg
	s.inputErrMu.Unlock()
}

// takeInputErr 取走最近一次确定失败（如未开 --enable-desktop），只补报一次。
func (s *Server) takeInputErr() string {
	s.inputErrMu.Lock()
	defer s.inputErrMu.Unlock()
	msg := s.inputLastErr
	s.inputLastErr = ""
	return msg
}

// desktopInputUnknown 判断这条错误是不是「结果未知」而非「确定失败」。
// 超时与隧道断开都归入这一类：请求已经发出，可能已经生效；把它当成失败只会
// 让前端白刷一条错误、并清掉还没发完的按键。
func desktopInputUnknown(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "context deadline exceeded") ||
		strings.Contains(s, "tunnel_lost") ||
		strings.Contains(s, "deadline_exceeded") ||
		strings.Contains(s, "mcp process exited") ||
		strings.Contains(s, "not_connected")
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
