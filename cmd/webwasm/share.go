//go:build js && wasm

package main

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall/js"
	"time"

	"github.com/remote-assist/tool/internal/agent"
	"github.com/remote-assist/tool/internal/webshare"
)

const maxShareStreamQueue = 3

type shareCallResult struct {
	raw json.RawMessage
	err error
}

type shareChunkItem struct {
	stream string
	data   []byte
}

type pendingShareCall struct {
	doneCh  chan shareCallResult
	chunkCh chan shareChunkItem
	stopCh  chan struct{}
	once    sync.Once
}

func (c *pendingShareCall) closeStop() {
	c.once.Do(func() {
		close(c.stopCh)
	})
}

var (
	shareMu      sync.Mutex
	curShare     *webshare.Host
	shareRxQueue = newOrderedQueue()

	shareCallsMu sync.Mutex
	shareCalls   = map[string]*pendingShareCall{}
	shareCallSeq atomic.Uint64

	md5Mu    sync.Mutex
	md5Map   = map[string]hash.Hash{}
	md5Seq   atomic.Uint64
)

func getShareHost() *webshare.Host {
	shareMu.Lock()
	defer shareMu.Unlock()
	return curShare
}

func abortAllShareCalls(reason string) {
	shareCallsMu.Lock()
	all := make([]*pendingShareCall, 0, len(shareCalls))
	for id, c := range shareCalls {
		all = append(all, c)
		delete(shareCalls, id)
	}
	shareCallsMu.Unlock()
	err := errors.New(reason)
	for _, c := range all {
		c.closeStop()
		select {
		case c.doneCh <- shareCallResult{err: err}:
		default:
		}
	}
}

type jsShareInvoker struct {
	onInvoke js.Value
	onCancel js.Value
}

func (j *jsShareInvoker) Invoke(ctx context.Context, tool string, args json.RawMessage, sink agent.StreamSink) (json.RawMessage, error) {
	callID := "sc_" + strconv.FormatUint(shareCallSeq.Add(1), 10)
	pc := &pendingShareCall{
		doneCh:  make(chan shareCallResult, 1),
		chunkCh: make(chan shareChunkItem, maxShareStreamQueue),
		stopCh:  make(chan struct{}),
	}

	shareCallsMu.Lock()
	shareCalls[callID] = pc
	shareCallsMu.Unlock()

	defer func() {
		shareCallsMu.Lock()
		delete(shareCalls, callID)
		shareCallsMu.Unlock()
		pc.closeStop()
	}()

	// 有流输出时起独立发送协程，避免 JS 推帧阻塞 Worker 事件循环并严格保序。
	var pumpWG sync.WaitGroup
	if sink != nil {
		pumpWG.Add(1)
		go func() {
			defer pumpWG.Done()
			for {
				select {
				case item := <-pc.chunkCh:
					if err := sink.Send(item.stream, item.data); err != nil {
						pc.closeStop()
						select {
						case pc.doneCh <- shareCallResult{err: err}:
						default:
						}
						if j.onCancel.Type() == js.TypeFunction {
							j.onCancel.Invoke(callID)
						}
						return
					}
				case <-pc.stopCh:
					return
				case <-ctx.Done():
					return
				}
			}
		}()
	}

	argsStr := "{}"
	if len(args) > 0 {
		argsStr = string(args)
	}
	if j.onInvoke.Type() != js.TypeFunction {
		pc.closeStop()
		pumpWG.Wait()
		return nil, errors.New("share invoker callback missing")
	}
	j.onInvoke.Invoke(callID, tool, argsStr)

	var res shareCallResult
	select {
	case res = <-pc.doneCh:
	case <-ctx.Done():
		if j.onCancel.Type() == js.TypeFunction {
			j.onCancel.Invoke(callID)
		}
		res = shareCallResult{err: ctx.Err()}
	}
	pc.closeStop()
	pumpWG.Wait()
	return res.raw, res.err
}

func registerShareBindings(g js.Value) {
	// ratShareStart(reqJSON, sendFn, closeFn, onEventFn, onToolInvokeFn, onToolCancelFn, doneFn)
	g.Set("ratShareStart", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 7 {
			return nil
		}
		reqJSON := args[0].String()
		sendFn := args[1]
		closeFn := args[2]
		onEventFn := args[3]
		onToolInvokeFn := args[4]
		onToolCancelFn := args[5]
		doneFn := args[6]

		var req webshare.StartRequest
		if err := json.Unmarshal([]byte(reqJSON), &req); err != nil {
			if doneFn.Type() == js.TypeFunction {
				doneFn.Invoke(jsonString(map[string]any{"ok": false, "error": "参数解析失败: " + err.Error()}))
			}
			return nil
		}

		abortAllShareCalls("share session restarted")
		tr := &jsTransport{sendFn: sendFn, closeFn: closeFn}
		inv := &jsShareInvoker{onInvoke: onToolInvokeFn, onCancel: onToolCancelFn}
		host := webshare.New(tr, inv, func(event, data string) {
			if onEventFn.Type() == js.TypeFunction {
				onEventFn.Invoke(event, data)
			}
		})

		shareMu.Lock()
		prev := curShare
		curShare = host
		shareMu.Unlock()
		if prev != nil {
			go prev.Stop()
		}

		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			res, err := host.Start(ctx, req)
			if err != nil {
				shareMu.Lock()
				if curShare == host {
					curShare = nil
				}
				shareMu.Unlock()
				host.Stop()
				if doneFn.Type() == js.TypeFunction {
					doneFn.Invoke(jsonString(map[string]any{"ok": false, "error": err.Error()}))
				}
				return
			}
			if doneFn.Type() == js.TypeFunction {
				doneFn.Invoke(jsonString(map[string]any{"ok": true, "result": res}))
			}
		}()
		return nil
	}))

	// ratShareFeed(rawJSON)
	g.Set("ratShareFeed", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 1 {
			return nil
		}
		host := getShareHost()
		if host == nil {
			return nil
		}
		raw := []byte(args[0].String())
		if !shareRxQueue.Push(func() { host.Feed(raw) }) {
			go func() {
				if getShareHost() == host {
					abortAllShareCalls("receive queue overflow")
				}
				host.OnTransportClosed("接收队列过载，共享会话已保护性断开")
			}()
		}
		return nil
	}))

	// ratShareWsClosed(reason)
	g.Set("ratShareWsClosed", js.FuncOf(func(_ js.Value, args []js.Value) any {
		reason := ""
		if len(args) > 0 {
			reason = args[0].String()
		}
		host := getShareHost()
		if host == nil {
			return nil
		}
		if !shareRxQueue.Push(func() {
			if getShareHost() == host {
				abortAllShareCalls("websocket closed")
			}
			host.OnTransportClosed(reason)
		}) {
			go func() {
				if getShareHost() == host {
					abortAllShareCalls("websocket closed")
				}
				host.OnTransportClosed(reason)
			}()
		}
		return nil
	}))

	// ratShareSetPolicy(policyJSON)
	g.Set("ratShareSetPolicy", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 1 {
			return false
		}
		host := getShareHost()
		if host == nil {
			return false
		}
		var p webshare.SharePolicy
		if err := json.Unmarshal([]byte(args[0].String()), &p); err != nil {
			return false
		}
		host.SetPolicy(p)
		return true
	}))

	// ratShareSetP2P(aliveBool, pathStr, peerGenNum)
	g.Set("ratShareSetP2P", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 1 || args[0].Type() != js.TypeBoolean {
			return false
		}
		host := getShareHost()
		if host == nil {
			return false
		}
		alive := args[0].Bool()
		path := ""
		if len(args) > 1 && args[1].Type() == js.TypeString {
			path = args[1].String()
		}
		var peerGen uint64
		if len(args) > 2 && args[2].Type() == js.TypeNumber {
			if n := args[2].Int(); n > 0 {
				peerGen = uint64(n)
			}
		}
		if !shareRxQueue.Push(func() {
			if getShareHost() == host {
				host.SetP2PStatus(alive, path, peerGen)
			}
		}) {
			go func() {
				if getShareHost() == host {
					host.SetP2PStatus(alive, path, peerGen)
				}
			}()
		}
		return true
	}))

	// ratShareStop(doneFn)
	g.Set("ratShareStop", js.FuncOf(func(_ js.Value, args []js.Value) any {
		var doneFn js.Value
		if len(args) > 0 {
			doneFn = args[0]
		}
		abortAllShareCalls("share stopped")
		shareMu.Lock()
		host := curShare
		curShare = nil
		shareMu.Unlock()

		go func() {
			if host != nil {
				host.Stop()
			}
			if doneFn.Type() == js.TypeFunction {
				doneFn.Invoke(jsonString(map[string]any{"ok": true}))
			}
		}()
		return nil
	}))

	// ratShareStatus(doneFn)
	g.Set("ratShareStatus", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 1 || args[0].Type() != js.TypeFunction {
			return nil
		}
		doneFn := args[0]
		host := getShareHost()
		if host == nil {
			doneFn.Invoke(jsonString(webshare.StatusSnapshot{Active: false}))
			return nil
		}
		doneFn.Invoke(jsonString(host.Status()))
		return nil
	}))

	// ratShareToolDone(callID, okBool, payloadStr)
	g.Set("ratShareToolDone", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 3 {
			return nil
		}
		callID := args[0].String()
		ok := args[1].Bool()
		payload := args[2].String()

		shareCallsMu.Lock()
		pc := shareCalls[callID]
		shareCallsMu.Unlock()
		if pc == nil {
			return nil
		}
		var res shareCallResult
		if ok {
			if payload == "" {
				payload = "{}"
			}
			res.raw = json.RawMessage(payload)
		} else {
			if payload == "" {
				payload = "tool failed"
			}
			res.err = errors.New(payload)
		}
		select {
		case pc.doneCh <- res:
		default:
		}
		return nil
	}))

	// ratShareStreamChunk(callID, streamName, uint8Array) -> queuedCount (-1 表示未入队/已结束)
	g.Set("ratShareStreamChunk", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 3 {
			return -1
		}
		callID := args[0].String()
		streamName := args[1].String()
		arr := args[2]

		shareCallsMu.Lock()
		pc := shareCalls[callID]
		shareCallsMu.Unlock()
		if pc == nil {
			return -1
		}

		n := arr.Get("byteLength").Int()
		if n <= 0 {
			return len(pc.chunkCh)
		}
		buf := make([]byte, n)
		js.CopyBytesToGo(buf, arr)

		select {
		case <-pc.stopCh:
			return -1
		case pc.chunkCh <- shareChunkItem{stream: streamName, data: buf}:
			return len(pc.chunkCh)
		default:
			// 队列满时返回 -2 提示 JS 触发背压/丢帧重编
			return -2
		}
	}))

	// 流式 MD5 计算（分块喂入，避免大文件整块拷贝进 WASM 线性内存导致 OOM）
	g.Set("ratMD5Open", js.FuncOf(func(_ js.Value, _ []js.Value) any {
		id := "m_" + strconv.FormatUint(md5Seq.Add(1), 10)
		md5Mu.Lock()
		md5Map[id] = md5.New()
		md5Mu.Unlock()
		return id
	}))

	g.Set("ratMD5Update", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 2 {
			return false
		}
		id := args[0].String()
		arr := args[1]
		md5Mu.Lock()
		h, ok := md5Map[id]
		md5Mu.Unlock()
		if !ok {
			return false
		}
		n := arr.Get("byteLength").Int()
		if n > 0 {
			buf := make([]byte, n)
			js.CopyBytesToGo(buf, arr)
			_, _ = h.Write(buf)
		}
		return true
	}))

	g.Set("ratMD5Sum", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 1 {
			return ""
		}
		id := args[0].String()
		md5Mu.Lock()
		h, ok := md5Map[id]
		delete(md5Map, id)
		md5Mu.Unlock()
		if !ok {
			return ""
		}
		return hex.EncodeToString(h.Sum(nil))
	}))

	g.Set("ratMD5Close", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) < 1 {
			return nil
		}
		id := args[0].String()
		md5Mu.Lock()
		delete(md5Map, id)
		md5Mu.Unlock()
		return nil
	}))
}
