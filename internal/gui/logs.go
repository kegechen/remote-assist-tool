package gui

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	maxLogEntries   = 1000
	maxLogLineBytes = 64 << 10
)

// LogEntry 表示一条推送到 Web 底部日志面板的运行日志。
type LogEntry struct {
	Seq    uint64 `json:"seq"`
	Time   string `json:"time"`
	Source string `json:"source"`
	Level  string `json:"level"`
	Text   string `json:"text"`
}

type logHub struct {
	mu      sync.Mutex
	nextSeq uint64
	entries []LogEntry
	onEntry func(LogEntry)
}

func newLogHub(onEntry func(LogEntry)) *logHub {
	return &logHub{
		entries: make([]LogEntry, 0, 128),
		onEntry: onEntry,
	}
}

func classifyLogLevel(text string) string {
	low := strings.ToLower(text)
	switch {
	case strings.Contains(low, "error") || strings.Contains(low, "fatal") || strings.Contains(low, "failed") ||
		strings.Contains(text, "失败") || strings.Contains(text, "错误") || strings.Contains(low, "panic"):
		return "error"
	case strings.Contains(low, "warn") || strings.Contains(text, "警告") || strings.Contains(text, "超时") ||
		strings.Contains(text, "重试") || strings.Contains(text, "降级"):
		return "warn"
	default:
		return "info"
	}
}

func (h *logHub) Append(source, text string) LogEntry {
	text = strings.TrimRight(strings.ReplaceAll(text, "\r", ""), "\n")
	if strings.TrimSpace(text) == "" {
		return LogEntry{}
	}
	if source == "" {
		source = "webui"
	}
	h.mu.Lock()
	h.nextSeq++
	entry := LogEntry{
		Seq:    h.nextSeq,
		Time:   time.Now().Format("15:04:05"),
		Source: source,
		Level:  classifyLogLevel(text),
		Text:   text,
	}
	if len(h.entries) >= maxLogEntries {
		copy(h.entries, h.entries[1:])
		h.entries[len(h.entries)-1] = entry
	} else {
		h.entries = append(h.entries, entry)
	}
	cb := h.onEntry
	h.mu.Unlock()
	if cb != nil {
		cb(entry)
	}
	return entry
}

func (h *logHub) Snapshot() []LogEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]LogEntry, len(h.entries))
	copy(out, h.entries)
	return out
}

func (h *logHub) Clear() {
	h.mu.Lock()
	h.entries = h.entries[:0]
	h.mu.Unlock()
}

// lineCallbackWriter 线程安全地把写入字节镜像到 mirror，并按换行符切分后回调 onLine。
// 单行超过 maxLogLineBytes 时强制分段冲刷，避免上游持续输出无换行内容导致内存无界增长，
// 也不依赖有上限的 bufio.Scanner，可直接赋给 exec.Cmd.Stderr 由 os/exec 负责排空。
type lineCallbackWriter struct {
	mu     sync.Mutex
	mirror io.Writer
	onLine func(string)
	buf    bytes.Buffer
}

func newLineCallbackWriter(mirror io.Writer, onLine func(string)) *lineCallbackWriter {
	return &lineCallbackWriter{mirror: mirror, onLine: onLine}
}

func (w *lineCallbackWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	if w.mirror != nil {
		_, _ = w.mirror.Write(p)
	}
	var ready []string
	rem := p
	for len(rem) > 0 {
		room := maxLogLineBytes - w.buf.Len()
		if room <= 0 {
			ready = append(ready, w.buf.String())
			w.buf.Reset()
			room = maxLogLineBytes
		}
		chunk := rem
		if len(chunk) > room {
			chunk = rem[:room]
		}
		w.buf.Write(chunk)
		rem = rem[len(chunk):]
		for {
			data := w.buf.Bytes()
			idx := bytes.IndexByte(data, '\n')
			if idx < 0 {
				break
			}
			ready = append(ready, strings.TrimRight(string(data[:idx]), "\r"))
			w.buf.Next(idx + 1)
		}
		if w.buf.Len() >= maxLogLineBytes {
			ready = append(ready, strings.TrimRight(w.buf.String(), "\r"))
			w.buf.Reset()
		}
	}
	cb := w.onLine
	w.mu.Unlock()

	if cb != nil {
		for _, line := range ready {
			cb(line)
		}
	}
	return len(p), nil
}

// LogWriter 返回一个按行写入 WebUI 日志区并同时镜像到 mirror（如 os.Stderr）的 io.Writer。
func (s *Server) LogWriter(source string, mirror io.Writer) io.Writer {
	return newLineCallbackWriter(mirror, func(line string) {
		if s.logs != nil {
			s.logs.Append(source, line)
		}
	})
}

// AppendLog 记录一条日志并实时推送给前端日志面板。
func (s *Server) AppendLog(source, text string) {
	if s.logs == nil {
		return
	}
	s.logs.Append(source, text)
}

func (s *Server) broadcastLog(entry LogEntry) {
	b, err := json.Marshal(entry)
	if err != nil {
		return
	}
	s.broadcastLogEvent("event: log\ndata: " + string(b) + "\n")
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		var entries []LogEntry
		if s.logs != nil {
			entries = s.logs.Snapshot()
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "logs": entries})
	case http.MethodDelete:
		if s.logs != nil {
			s.logs.Clear()
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}
