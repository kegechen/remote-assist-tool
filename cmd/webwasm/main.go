//go:build js && wasm

// cmd/webwasm 是面向浏览器应急 Web 入口的 Go WebAssembly 协议引擎：
// 运行在浏览器 Web Worker 内，通过 syscall/js 驱动浏览器 WebSocket，
// 完整复用 internal/proto + internal/mcp.Bridge + internal/webclient 实现端到端加密通信。
package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"syscall/js"
	"time"

	"github.com/remote-assist/tool/internal/mcp"
	"github.com/remote-assist/tool/internal/version"
	"github.com/remote-assist/tool/internal/webclient"
)

const (
	maxRxQueueLen    = 8192
	maxInputQueueLen = 64
)

type jsTransport struct {
	sendFn  js.Value
	closeFn js.Value
}

func (t *jsTransport) SendText(msg string) error {
	res := t.sendFn.Invoke(msg)
	if res.Type() == js.TypeString && res.String() != "" {
		return errors.New(res.String())
	}
	return nil
}

func (t *jsTransport) Close() error {
	if t.closeFn.Type() == js.TypeFunction {
		t.closeFn.Invoke()
	}
	return nil
}

type activeStream struct {
	cancel context.CancelFunc
}

type ptyState struct {
	ctx    context.Context
	cancel context.CancelFunc
	wsem   chan struct{}
}

type inputTask struct {
	cli      *webclient.Client
	raw      json.RawMessage
	moveOnly bool
	doneFn   js.Value
}

// desktopInputQueue 单消费者有序输入队列：
// 严格保序发送所有 down/up/key/wheel/text 事件，拥塞时只合并尾部相邻纯 move 批次，
// 绝不乱序并发或静默丢弃按键/点击释放事件。
type desktopInputQueue struct {
	mu    sync.Mutex
	cond  *sync.Cond
	items []inputTask
}

func newDesktopInputQueue() *desktopInputQueue {
	q := &desktopInputQueue{}
	q.cond = sync.NewCond(&q.mu)
	go q.loop()
	return q
}

func (q *desktopInputQueue) Enqueue(t inputTask) {
	var dropped js.Value
	overflow := false

	q.mu.Lock()
	n := len(q.items)
	if t.moveOnly && n > 0 && q.items[n-1].moveOnly && q.items[n-1].cli == t.cli {
		dropped = q.items[n-1].doneFn
		q.items[n-1] = t
	} else if n >= maxInputQueueLen {
		if t.moveOnly {
			dropped = t.doneFn
		} else {
			overflow = true
		}
	} else {
		q.items = append(q.items, t)
	}
	q.mu.Unlock()

	if dropped.Type() == js.TypeFunction {
		dropped.Invoke(jsonString(map[string]any{"ok": true, "dropped": true}))
	}
	if overflow {
		if t.doneFn.Type() == js.TypeFunction {
			t.doneFn.Invoke(jsonString(map[string]any{"ok": false, "error": "input queue full"}))
		}
		return
	}
	q.cond.Signal()
}

func (q *desktopInputQueue) loop() {
	for {
		q.mu.Lock()
		for len(q.items) == 0 {
			q.cond.Wait()
		}
		task := q.items[0]
		copy(q.items, q.items[1:])
		q.items[len(q.items)-1] = inputTask{}
		q.items = q.items[:len(q.items)-1]
		q.mu.Unlock()

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		_, err := task.cli.CallTool(ctx, "input", task.raw)
		cancel()
		if task.doneFn.Type() == js.TypeFunction {
			if err != nil {
				task.doneFn.Invoke(jsonString(map[string]any{"ok": false, "error": err.Error()}))
			} else {
				task.doneFn.Invoke(jsonString(map[string]any{"ok": true}))
			}
		}
	}
}

var (
	clientMu   sync.Mutex
	curCli     *webclient.Client
	rxQueue    = newOrderedQueue()
	inputQueue = newDesktopInputQueue()

	streamsMu sync.Mutex
	streams   = map[string]*activeStream{}

	ptyMu  sync.Mutex
	ptyMap = map[string]*ptyState{}
)

func getClient() *webclient.Client {
	clientMu.Lock()
	defer clientMu.Unlock()
	return curCli
}

// orderedQueue 保证来自浏览器 WebSocket 的帧在不阻塞 JS 事件循环的前提下严格按 FIFO 顺序喂给协议层。
type orderedQueue struct {
	mu    sync.Mutex
	cond  *sync.Cond
	items []func()
}

func newOrderedQueue() *orderedQueue {
	q := &orderedQueue{}
	q.cond = sync.NewCond(&q.mu)
	go q.loop()
	return q
}

func (q *orderedQueue) Push(fn func()) bool {
	q.mu.Lock()
	if len(q.items) >= maxRxQueueLen {
		q.mu.Unlock()
		return false
	}
	q.items = append(q.items, fn)
	q.mu.Unlock()
	q.cond.Signal()
	return true
}

func (q *orderedQueue) loop() {
	for {
		q.mu.Lock()
		for len(q.items) == 0 {
			q.cond.Wait()
		}
		batch := q.items
		q.items = nil
		q.mu.Unlock()
		for _, fn := range batch {
			fn()
		}
	}
}

func randomHexID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func cancelAllStreams() {
	streamsMu.Lock()
	all := make([]*activeStream, 0, len(streams))
	for id, s := range streams {
		all = append(all, s)
		delete(streams, id)
	}
	streamsMu.Unlock()
	for _, s := range all {
		s.cancel()
	}

	ptyMu.Lock()
	for id, p := range ptyMap {
		p.cancel()
		delete(ptyMap, id)
	}
	ptyMu.Unlock()
}

func jsonString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func isMoveOnlyInput(raw json.RawMessage) bool {
	var body struct {
		Events []struct {
			Type string `json:"type"`
		} `json:"events"`
	}
	if json.Unmarshal(raw, &body) != nil || len(body.Events) == 0 {
		return false
	}
	for _, ev := range body.Events {
		if ev.Type != "mouse_move" && ev.Type != "move" {
			return false
		}
	}
	return true
}

func main() {
	g := js.Global()

	// ratConnect(reqJSON, sendFn, closeFn, onEventFn, doneFn)
	g.Set("ratConnect", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 5 {
			return nil
		}
		reqJSON := args[0].String()
		sendFn := args[1]
		closeFn := args[2]
		onEventFn := args[3]
		doneFn := args[4]

		var req webclient.ConnectRequest
		if err := json.Unmarshal([]byte(reqJSON), &req); err != nil {
			if doneFn.Type() == js.TypeFunction {
				doneFn.Invoke(jsonString(map[string]any{"ok": false, "code": "other", "reason": "参数解析失败", "error": err.Error()}))
			}
			return nil
		}

		// 在同步回调内完成旧会话替换与新 client 注册，避免与随后的 ratFeed / ratDisconnect 竞态。
		cancelAllStreams()
		tr := &jsTransport{sendFn: sendFn, closeFn: closeFn}
		cli := webclient.New(tr, func(event, data string) {
			if onEventFn.Type() == js.TypeFunction {
				onEventFn.Invoke(event, data)
			}
		})
		clientMu.Lock()
		prevCli := curCli
		curCli = cli
		clientMu.Unlock()
		if prevCli != nil {
			go prevCli.Disconnect()
		}

		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
			defer cancel()
			res, err := cli.Connect(ctx, req)
			if err != nil {
				clientMu.Lock()
				if curCli == cli {
					curCli = nil
				}
				clientMu.Unlock()
				cli.Disconnect()

				var ce *webclient.ConnectError
				if errors.As(err, &ce) {
					doneFn.Invoke(jsonString(map[string]any{
						"ok":            false,
						"code":          ce.Code,
						"reason":        ce.Reason,
						"error":         ce.Error(),
						"needs_confirm": ce.NeedsConfirm,
						"server":        req.Server,
					}))
					return
				}
				doneFn.Invoke(jsonString(map[string]any{
					"ok":     false,
					"code":   "other",
					"reason": "连接失败",
					"error":  err.Error(),
				}))
				return
			}
			// 包装成与 gui.Server /api/connect 一致的响应（frontend parseMCP 解析 result）
			rawRes, _ := json.Marshal(res)
			doneFn.Invoke(jsonString(map[string]any{
				"ok":       true,
				"result":   json.RawMessage(rawRes),
				"fallback": res.Fallback,
			}))
		}()
		return nil
	}))

	// ratFeed(rawJSON)
	g.Set("ratFeed", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 1 {
			return nil
		}
		cli := getClient()
		if cli == nil {
			return nil
		}
		raw := []byte(args[0].String())
		// 单消费者 FIFO 队列：不阻塞 Worker JS 事件循环，同时保证 WebSocket 帧严格按到达顺序投递。
		if !rxQueue.Push(func() { cli.Feed(raw) }) {
			go func() {
				if getClient() == cli {
					cancelAllStreams()
				}
				cli.OnTransportClosed("接收队列过载，连接已保护性断开")
			}()
		}
		return nil
	}))

	// ratWsClosed(reason)
	g.Set("ratWsClosed", js.FuncOf(func(_ js.Value, args []js.Value) any {
		reason := ""
		if len(args) > 0 {
			reason = args[0].String()
		}
		cli := getClient()
		if cli == nil {
			return nil
		}
		if !rxQueue.Push(func() {
			if getClient() == cli {
				cancelAllStreams()
			}
			cli.OnTransportClosed(reason)
		}) {
			go func() {
				if getClient() == cli {
					cancelAllStreams()
				}
				cli.OnTransportClosed(reason)
			}()
		}
		return nil
	}))

	// ratDisconnect(doneFn)
	g.Set("ratDisconnect", js.FuncOf(func(_ js.Value, args []js.Value) any {
		var doneFn js.Value
		if len(args) > 0 {
			doneFn = args[0]
		}
		// 同步摘除 curCli 并取消活跃流，避免与紧随其后的 ratConnect 竞态。
		cancelAllStreams()
		clientMu.Lock()
		cli := curCli
		curCli = nil
		clientMu.Unlock()

		go func() {
			if cli != nil {
				cli.Disconnect()
			}
			if doneFn.Type() == js.TypeFunction {
				doneFn.Invoke(jsonString(map[string]any{"ok": true}))
			}
		}()
		return nil
	}))

	// ratStatus(probeBool, doneFn)
	g.Set("ratStatus", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 2 {
			return nil
		}
		probe := args[0].Bool()
		doneFn := args[1]
		go func() {
			cli := getClient()
			if cli == nil {
				doneFn.Invoke(jsonString(webclient.StatusSnapshot{
					OK:           false,
					Connected:    false,
					HelpVersion:  version.Info() + "-wasm",
					CLIVersion:   version.Info() + "-wasm",
					WebUIVersion: version.Info() + "-web",
					Mode:         "web-wasm",
				}))
				return
			}
			snap := cli.Status(context.Background(), probe)
			doneFn.Invoke(jsonString(snap))
		}()
		return nil
	}))

	// ratCall(callID, tool, argsJSON, doneFn, [rawModeBool])
	g.Set("ratCall", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 4 {
			return nil
		}
		callID := args[0].String()
		tool := args[1].String()
		argsJSON := args[2].String()
		doneFn := args[3]
		rawMode := len(args) > 4 && args[4].Truthy()

		cli := getClient()
		if cli == nil {
			if doneFn.Type() == js.TypeFunction {
				doneFn.Invoke(jsonString(map[string]any{"ok": false, "error": "not connected; call /api/connect first"}))
			}
			return nil
		}

		// 同步登记 cancel，确保立即调用 ratCancelStream(callID) 也能命中。
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		streamsMu.Lock()
		streams[callID] = &activeStream{cancel: cancel}
		streamsMu.Unlock()

		go func() {
			defer func() {
				cancel()
				streamsMu.Lock()
				delete(streams, callID)
				streamsMu.Unlock()
			}()

			rawArgs := json.RawMessage(argsJSON)
			if len(rawArgs) == 0 {
				rawArgs = json.RawMessage(`{}`)
			}
			res, err := cli.CallTool(ctx, tool, rawArgs)
			if err != nil {
				doneFn.Invoke(jsonString(map[string]any{"ok": false, "error": err.Error()}))
				return
			}
			if rawMode {
				doneFn.Invoke(jsonString(map[string]any{"ok": true, "result": json.RawMessage(res)}))
				return
			}
			doneFn.Invoke(jsonString(map[string]any{"ok": true, "result": mcp.HumanizeToolResult(tool, res)}))
		}()
		return nil
	}))

	// ratDesktopInput(argsJSON, doneFn) — 严格保序的单队列输入管线（仅合并尾部纯 move 批次）
	g.Set("ratDesktopInput", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 2 {
			return nil
		}
		argsJSON := args[0].String()
		doneFn := args[1]

		cli := getClient()
		if cli == nil {
			if doneFn.Type() == js.TypeFunction {
				doneFn.Invoke(jsonString(map[string]any{"ok": false, "error": "未连接对端"}))
			}
			return nil
		}
		raw := json.RawMessage(argsJSON)
		inputQueue.Enqueue(inputTask{
			cli:      cli,
			raw:      raw,
			moveOnly: isMoveOnlyInput(raw),
			doneFn:   doneFn,
		})
		return nil
	}))

	// ratStartStream(streamID, kind, reqJSON, onChunkFn, onEndFn)
	// kind:
	//   - "desktop": 输出 [4B大端长度][RATF/RATC body] Uint8Array（直接兼容 assets.go 解析器）
	//   - "exec":    输出 NDJSON 行（{"type":"chunk"|"result"|"error", ...}）
	//   - "pty":     输出 NDJSON 行（{"type":"session"|"chunk"|"result"|"error", ...}）
	g.Set("ratStartStream", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 5 {
			return nil
		}
		streamID := args[0].String()
		kind := args[1].String()
		reqJSON := args[2].String()
		onChunkFn := args[3]
		onEndFn := args[4]

		cli := getClient()
		if cli == nil {
			if onEndFn.Type() == js.TypeFunction {
				onEndFn.Invoke(400, "not connected")
			}
			return nil
		}

		// 同步登记 stream cancel，避免立即取消流时竞态漏掉。
		ctx, cancel := context.WithCancel(context.Background())
		streamsMu.Lock()
		streams[streamID] = &activeStream{cancel: cancel}
		streamsMu.Unlock()

		go func() {
			defer func() {
				cancel()
				streamsMu.Lock()
				delete(streams, streamID)
				streamsMu.Unlock()
			}()

			var chunkMu sync.Mutex
			var ended atomic.Bool
			safeChunk := func(b []byte) {
				chunkMu.Lock()
				defer chunkMu.Unlock()
				if ended.Load() {
					return
				}
				arr := js.Global().Get("Uint8Array").New(len(b))
				js.CopyBytesToJS(arr, b)
				onChunkFn.Invoke(arr)
			}
			safeEnd := func(status int, msg string) {
				chunkMu.Lock()
				if ended.Swap(true) {
					chunkMu.Unlock()
					return
				}
				chunkMu.Unlock()
				onEndFn.Invoke(status, msg)
			}

			switch kind {
			case "desktop":
				var m map[string]any
				_ = json.Unmarshal([]byte(reqJSON), &m)
				if m == nil {
					m = map[string]any{}
				}
				m["stream"] = true
				// 应急浏览器模式强制走可靠流（避免 share 等待不存在的 QUIC 数据报）
				m["datagram"] = false
				rawArgs, _ := json.Marshal(m)

				var started atomic.Bool
				_, err := cli.CallToolStream(ctx, "desktop_stream", rawArgs, func(stream string, data []byte) {
					if stream != "desktop" || len(data) == 0 {
						return
					}
					started.Store(true)
					framed := make([]byte, 4+len(data))
					binary.BigEndian.PutUint32(framed[0:4], uint32(len(data)))
					copy(framed[4:], data)
					safeChunk(framed)
				})
				if err != nil && !started.Load() {
					if isUnknownToolErr(err) {
						safeEnd(501, err.Error())
						return
					}
					safeEnd(502, err.Error())
					return
				}
				safeEnd(200, "")

			case "exec":
				var m map[string]any
				_ = json.Unmarshal([]byte(reqJSON), &m)
				if m == nil {
					m = map[string]any{}
				}
				m["stream"] = true
				rawArgs, _ := json.Marshal(m)

				emitLine := func(v any) {
					safeChunk([]byte(jsonString(v) + "\n"))
				}
				res, err := cli.CallToolStream(ctx, "exec", rawArgs, func(stream string, data []byte) {
					emitLine(map[string]any{
						"type":   "chunk",
						"stream": stream,
						"data":   base64.StdEncoding.EncodeToString(data),
					})
				})
				if err != nil {
					emitLine(map[string]any{"type": "error", "error": err.Error()})
				} else {
					emitLine(map[string]any{"type": "result", "result": mcp.HumanizeToolResult("exec", res)})
				}
				safeEnd(200, "")

			case "pty":
				var m map[string]any
				_ = json.Unmarshal([]byte(reqJSON), &m)
				if m == nil {
					m = map[string]any{}
				}
				ptyID := randomHexID()
				m["session"] = ptyID
				m["stream"] = true
				rawArgs, _ := json.Marshal(m)

				ptyMu.Lock()
				ptyMap[ptyID] = &ptyState{ctx: ctx, cancel: cancel, wsem: make(chan struct{}, 1)}
				ptyMu.Unlock()
				defer func() {
					ptyMu.Lock()
					delete(ptyMap, ptyID)
					ptyMu.Unlock()
					go func() {
						cctx, ccancel := context.WithTimeout(context.Background(), 5*time.Second)
						defer ccancel()
						p, _ := json.Marshal(map[string]any{"session": ptyID})
						_, _ = cli.CallTool(cctx, "pty_close", p)
					}()
				}()

				emitLine := func(v any) {
					safeChunk([]byte(jsonString(v) + "\n"))
				}
				emitLine(map[string]any{"type": "session", "id": ptyID})

				res, err := cli.CallToolStream(ctx, "pty_open", rawArgs, func(_ string, data []byte) {
					emitLine(map[string]any{"type": "chunk", "data": data})
				})
				if err != nil {
					emitLine(map[string]any{"type": "error", "error": err.Error()})
				} else {
					// pty_open 返回结构含 reason（如 pty_disabled）/ exit_code，原样透传给前端
					emitLine(map[string]any{"type": "result", "result": json.RawMessage(res)})
				}
				safeEnd(200, "")

			default:
				safeEnd(400, "unknown stream kind: "+kind)
			}
		}()
		return nil
	}))

	// ratCancelStream(streamID)
	g.Set("ratCancelStream", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 1 {
			return nil
		}
		id := args[0].String()
		streamsMu.Lock()
		s, ok := streams[id]
		streamsMu.Unlock()
		if ok && s != nil {
			s.cancel()
		}
		return nil
	}))

	// ratPtyWrite(id, dataB64, doneFn)
	g.Set("ratPtyWrite", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 3 {
			return nil
		}
		id := args[0].String()
		dataB64 := args[1].String()
		doneFn := args[2]
		go func() {
			cli := getClient()
			if cli == nil {
				doneFn.Invoke(jsonString(map[string]any{"ok": false, "error": "not connected"}))
				return
			}
			ptyMu.Lock()
			ps, ok := ptyMap[id]
			ptyMu.Unlock()
			if !ok {
				doneFn.Invoke(jsonString(map[string]any{"ok": false, "error": "pty_not_found"}))
				return
			}
			rawBytes, err := base64.StdEncoding.DecodeString(dataB64)
			if err != nil {
				doneFn.Invoke(jsonString(map[string]any{"ok": false, "error": err.Error()}))
				return
			}
			urgent := isUrgentPTYBytes(rawBytes)
			if !urgent {
				select {
				case ps.wsem <- struct{}{}:
					defer func() { <-ps.wsem }()
				case <-ps.ctx.Done():
					doneFn.Invoke(jsonString(map[string]any{"ok": false, "error": "pty_closed"}))
					return
				case <-time.After(15 * time.Second):
					doneFn.Invoke(jsonString(map[string]any{"ok": false, "error": "pty_write_blocked"}))
					return
				}
			}
			ctx, cancel := context.WithTimeout(ps.ctx, 15*time.Second)
			defer cancel()
			p, _ := json.Marshal(map[string]any{"session": id, "data": rawBytes})
			if _, err := cli.CallTool(ctx, "pty_write", p); err != nil {
				doneFn.Invoke(jsonString(map[string]any{"ok": false, "error": err.Error()}))
				return
			}
			doneFn.Invoke(jsonString(map[string]any{"ok": true}))
		}()
		return nil
	}))

	// ratPtyResize(id, cols, rows, doneFn)
	g.Set("ratPtyResize", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 4 {
			return nil
		}
		id := args[0].String()
		cols := args[1].Int()
		rows := args[2].Int()
		doneFn := args[3]
		go func() {
			if cols < 1 || rows < 1 || cols > 1000 || rows > 1000 {
				doneFn.Invoke(jsonString(map[string]any{"ok": false, "error": "cols/rows out of range"}))
				return
			}
			cli := getClient()
			if cli == nil {
				doneFn.Invoke(jsonString(map[string]any{"ok": false, "error": "not connected"}))
				return
			}
			ptyMu.Lock()
			ps, ok := ptyMap[id]
			ptyMu.Unlock()
			if !ok {
				doneFn.Invoke(jsonString(map[string]any{"ok": false, "error": "pty_not_found"}))
				return
			}
			select {
			case ps.wsem <- struct{}{}:
				defer func() { <-ps.wsem }()
			case <-ps.ctx.Done():
				doneFn.Invoke(jsonString(map[string]any{"ok": false, "error": "pty_closed"}))
				return
			case <-time.After(15 * time.Second):
				doneFn.Invoke(jsonString(map[string]any{"ok": false, "error": "pty_write_blocked"}))
				return
			}
			ctx, cancel := context.WithTimeout(ps.ctx, 15*time.Second)
			defer cancel()
			p, _ := json.Marshal(map[string]any{"session": id, "cols": cols, "rows": rows})
			if _, err := cli.CallTool(ctx, "pty_resize", p); err != nil {
				doneFn.Invoke(jsonString(map[string]any{"ok": false, "error": err.Error()}))
				return
			}
			doneFn.Invoke(jsonString(map[string]any{"ok": true}))
		}()
		return nil
	}))

	// ratPtyClose(id, doneFn)
	g.Set("ratPtyClose", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 2 {
			return nil
		}
		id := args[0].String()
		doneFn := args[1]
		go func() {
			ptyMu.Lock()
			ps, ok := ptyMap[id]
			if ok {
				delete(ptyMap, id)
			}
			ptyMu.Unlock()
			if ok && ps != nil {
				ps.cancel()
			}
			if cli := getClient(); cli != nil {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				p, _ := json.Marshal(map[string]any{"session": id})
				_, _ = cli.CallTool(ctx, "pty_close", p)
			}
			doneFn.Invoke(jsonString(map[string]any{"ok": true}))
		}()
		return nil
	}))

	registerShareBindings(g)

	// 通知 Worker：WASM 已注册完所有导出函数
	if ready := g.Get("onRatWasmReady"); ready.Type() == js.TypeFunction {
		ready.Invoke()
	}

	select {}
}

func isUrgentPTYBytes(b []byte) bool {
	if len(b) == 0 || len(b) > 64 {
		return false
	}
	for _, c := range b {
		if c == 0x03 || c == 0x1a || c == 0x1c {
			return true
		}
	}
	return false
}

func isUnknownToolErr(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	for i := 0; i+12 <= len(s); i++ {
		if (s[i] == 'u' || s[i] == 'U') &&
			(s[i+1] == 'n' || s[i+1] == 'N') &&
			(s[i+2] == 'k' || s[i+2] == 'K') &&
			(s[i+3] == 'n' || s[i+3] == 'N') &&
			(s[i+4] == 'o' || s[i+4] == 'O') &&
			(s[i+5] == 'w' || s[i+5] == 'W') &&
			(s[i+6] == 'n' || s[i+6] == 'N') &&
			s[i+7] == ' ' &&
			(s[i+8] == 't' || s[i+8] == 'T') &&
			(s[i+9] == 'o' || s[i+9] == 'O') &&
			(s[i+10] == 'o' || s[i+10] == 'O') &&
			(s[i+11] == 'l' || s[i+11] == 'L') {
			return true
		}
	}
	return false
}
