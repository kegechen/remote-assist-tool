package gui

import (
	"encoding/binary"
	"encoding/json"
	"net/http"
	"strings"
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
