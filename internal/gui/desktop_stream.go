package gui

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"strings"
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

	// 检查最近一次异步输入是否报错（如未开启 --enable-desktop），带回给前端提示。
	s.inputErrMu.Lock()
	prevErr := s.inputLastErr
	s.inputLastErr = ""
	s.inputErrMu.Unlock()

	onlyMove := desktopEventsOnlyMove(args["events"])
	sem := s.inputSem
	if sem != nil {
		if onlyMove {
			select {
			case sem <- struct{}{}:
			default:
				writeJSON(w, http.StatusOK, map[string]any{"ok": true, "dropped": true})
				return
			}
		} else {
			select {
			case sem <- struct{}{}:
			case <-r.Context().Done():
				return
			}
		}
	}

	s.inputMu.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	var err error
	if disp, ok := any(c).(desktopInputDispatcher); ok {
		err = disp.DispatchTool(ctx, "input", args, func(callErr error) {
			cancel()
			if sem != nil {
				<-sem
			}
			if callErr != nil {
				s.inputErrMu.Lock()
				s.inputLastErr = callErr.Error()
				s.inputErrMu.Unlock()
			}
		})
	} else {
		go func() {
			defer cancel()
			defer func() {
				if sem != nil {
					<-sem
				}
			}()
			if _, callErr := c.CallTool(ctx, "input", args); callErr != nil {
				s.inputErrMu.Lock()
				s.inputLastErr = callErr.Error()
				s.inputErrMu.Unlock()
			}
		}()
	}
	s.inputMu.Unlock()

	if err != nil {
		cancel()
		if sem != nil {
			<-sem
		}
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	if prevErr != "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": prevErr})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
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
