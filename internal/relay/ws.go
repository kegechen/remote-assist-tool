package relay

import (
	"bufio"
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	wsMagicGUID             = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	wsMaxControlPayload     = 125
	wsMaxFragments          = 256
	wsMaxConsecutiveIgnored = 64
	wsControlWriteTimeout   = 5 * time.Second
	wsCloseWriteTimeout     = 2 * time.Second
)

var (
	errWSProtocol       = errors.New("websocket protocol error")
	errWSMessageTooLong = errors.New("websocket message too large")
)

// computeWSAccept 按 RFC 6455 §1.3 计算 Sec-WebSocket-Accept。
func computeWSAccept(key string) string {
	h := sha1.New()
	h.Write([]byte(key))
	h.Write([]byte(wsMagicGUID))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func headerContainsToken(vals []string, want string) bool {
	for _, v := range vals {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(part), want) {
				return true
			}
		}
	}
	return false
}

// canonicalHostPort 去掉 http/https 默认端口，便于同源校验（兼容反代省略 :443/:80）。
func canonicalHostPort(hostport, scheme string) string {
	hostport = strings.TrimSpace(hostport)
	if hostport == "" {
		return ""
	}
	formatBareHost := func(h string) string {
		h = strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(h, "["), "]"))
		if strings.Contains(h, ":") {
			return "[" + h + "]"
		}
		return h
	}
	h, p, err := net.SplitHostPort(hostport)
	if err != nil {
		// 没带端口（或裸 IPv6）
		return formatBareHost(hostport)
	}
	bare := strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(h, "["), "]"))
	if (scheme == "https" || scheme == "wss") && p == "443" {
		return formatBareHost(bare)
	}
	if (scheme == "http" || scheme == "ws") && p == "80" {
		return formatBareHost(bare)
	}
	return net.JoinHostPort(bare, p)
}

// normalizeOrigin 校验并规范化浏览器 Origin（仅接受 http/https 且不含路径、查询、通配符）。
func normalizeOrigin(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("empty origin")
	}
	if raw == "*" || strings.Contains(raw, "*") {
		return "", errors.New("wildcard origin is not allowed; specify explicit https://host[:port]")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return "", fmt.Errorf("invalid origin %q", raw)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("origin %q must use http or https", raw)
	}
	if u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("origin %q must not contain credentials, path, query or fragment", raw)
	}
	return scheme + "://" + canonicalHostPort(u.Host, scheme), nil
}

// ValidateWebOrigins 校验 --web-origins 列表并返回规范化后的白名单。
func ValidateWebOrigins(origins []string) ([]string, error) {
	if len(origins) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(origins))
	seen := make(map[string]struct{}, len(origins))
	for _, raw := range origins {
		norm, err := normalizeOrigin(raw)
		if err != nil {
			return nil, err
		}
		if _, dup := seen[norm]; !dup {
			seen[norm] = struct{}{}
			out = append(out, norm)
		}
	}
	return out, nil
}

// sameOriginWS 校验浏览器 WebSocket 请求的 Origin：
//   - Origin 为空（非浏览器 CLI / 测试）时放行；多值 Origin 拒绝；
//   - 命中显式配置的 allowedOrigins 白名单（如 Cloudflare 托管域名）时放行；
//   - isTLS 为 true（直接 WSS）时，要求 Origin 必须为 https 且与当前 Host 同源；
//   - isTLS 为 false（明文 --web-plain 或 TLS 终结反代后方）时，允许同 host 的 https 或 http，
//     但各自按对应协议的默认端口规范化，不允许 http:80 匹配 https:443；
//   - 其余一律拒绝，防 CSWSH 跨站劫持。
func sameOriginWS(r *http.Request, allowedOrigins []string, isTLS bool) bool {
	originVals := r.Header.Values("Origin")
	if len(originVals) == 0 {
		return true
	}
	if len(originVals) > 1 {
		return false
	}
	origin := strings.TrimSpace(originVals[0])
	if origin == "" {
		return true
	}
	normOrigin, err := normalizeOrigin(origin)
	if err != nil {
		return false
	}
	for _, allow := range allowedOrigins {
		if normAllow, aerr := normalizeOrigin(allow); aerr == nil && normOrigin == normAllow {
			return true
		}
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return false
	}
	reqHost := strings.TrimSpace(r.Host)
	if reqHost == "" {
		return false
	}
	origScheme := strings.ToLower(u.Scheme)
	if isTLS || r.TLS != nil {
		if origScheme != "https" {
			return false
		}
		o := canonicalHostPort(u.Host, "https")
		h := canonicalHostPort(reqHost, "https")
		return o != "" && o == h
	}
	switch origScheme {
	case "https":
		o := canonicalHostPort(u.Host, "https")
		h := canonicalHostPort(reqHost, "https")
		return o != "" && o == h
	case "http":
		o := canonicalHostPort(u.Host, "http")
		h := canonicalHostPort(reqHost, "http")
		return o != "" && o == h
	default:
		return false
	}
}

// upgradeWebSocket 校验 RFC 6455 握手、劫持 HTTP 连接并返回可直接交给 serveConn 的 wsNetConn。
func upgradeWebSocket(w http.ResponseWriter, r *http.Request, allowedOrigins []string, isTLS bool) (*wsNetConn, error) {
	if !r.ProtoAtLeast(1, 1) {
		http.Error(w, "bad request: websocket requires HTTP/1.1", http.StatusBadRequest)
		return nil, errors.New("websocket upgrade requires HTTP/1.1")
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return nil, errors.New("websocket upgrade requires GET")
	}
	if !sameOriginWS(r, allowedOrigins, isTLS) {
		http.Error(w, "forbidden: cross-origin websocket", http.StatusForbidden)
		return nil, errors.New("cross-origin websocket rejected")
	}
	if !headerContainsToken(r.Header.Values("Connection"), "upgrade") ||
		!headerContainsToken(r.Header.Values("Upgrade"), "websocket") {
		http.Error(w, "bad request: expected websocket upgrade", http.StatusBadRequest)
		return nil, errors.New("missing websocket upgrade headers")
	}
	if strings.TrimSpace(r.Header.Get("Sec-WebSocket-Version")) != "13" {
		w.Header().Set("Sec-WebSocket-Version", "13")
		http.Error(w, "upgrade required", http.StatusUpgradeRequired)
		return nil, errors.New("unsupported websocket version")
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	decodedKey, err := base64.StdEncoding.DecodeString(key)
	if err != nil || len(decodedKey) != 16 {
		http.Error(w, "bad request: invalid Sec-WebSocket-Key", http.StatusBadRequest)
		return nil, errors.New("invalid Sec-WebSocket-Key")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "websocket hijack unsupported", http.StatusInternalServerError)
		return nil, errors.New("response writer does not support hijacking")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, fmt.Errorf("hijack websocket: %w", err)
	}

	accept := computeWSAccept(key)
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, err := rw.WriteString(resp); err != nil {
		conn.Close()
		return nil, err
	}
	if err := rw.Flush(); err != nil {
		conn.Close()
		return nil, err
	}
	_ = conn.SetWriteDeadline(time.Time{})

	return &wsNetConn{
		conn: conn,
		br:   rw.Reader,
	}, nil
}

// wsNetConn 将 RFC 6455 WebSocket 连接适配为 NDJSON net.Conn：
//   - Read：逐条读取完整客户端消息，缺尾 '\n' 时自动补 '\n' 供 serveConn 的 bufio.Scanner 消费；
//   - Write：把 serveConn 写出的一行或多行 JSON 逐行封为服务端 Text 帧发回浏览器。
type wsNetConn struct {
	conn net.Conn
	br   *bufio.Reader

	readMu  sync.Mutex
	readBuf []byte

	writeMu           sync.Mutex
	closed            atomic.Bool
	writeDeadlineNano atomic.Int64
}

func (c *wsNetConn) NetConn() net.Conn { return c.conn }

func (c *wsNetConn) Read(p []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()

	emptyCount := 0
	for len(c.readBuf) == 0 {
		msg, err := c.readMessageLocked()
		if err != nil {
			return 0, err
		}
		if len(msg) == 0 {
			emptyCount++
			if emptyCount > wsMaxConsecutiveIgnored {
				c.sendClose(1008, "too many empty frames")
				return 0, errWSProtocol
			}
			continue
		}
		if msg[len(msg)-1] != '\n' {
			if len(msg) >= maxMessageSize {
				c.sendClose(1009, "message too large")
				return 0, errWSMessageTooLong
			}
			msg = append(msg, '\n')
		}
		c.readBuf = msg
	}
	n := copy(p, c.readBuf)
	c.readBuf = c.readBuf[n:]
	if len(c.readBuf) == 0 {
		c.readBuf = nil
	}
	return n, nil
}

func (c *wsNetConn) readMessageLocked() ([]byte, error) {
	var frag []byte
	inFrag := false
	fragCount := 0
	controlCount := 0

	for {
		var hdr [2]byte
		if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
			return nil, err
		}
		fin := (hdr[0] & 0x80) != 0
		rsv := hdr[0] & 0x70
		opcode := hdr[0] & 0x0F
		masked := (hdr[1] & 0x80) != 0
		plen := uint64(hdr[1] & 0x7F)

		// RFC 6455：未协商扩展时 RSV 必须为 0；客户端发往服务端的帧必须带掩码。
		if rsv != 0 || !masked {
			c.sendClose(1002, "protocol error")
			return nil, errWSProtocol
		}

		// 分配载荷前先校验 opcode 与分片状态，避免非法帧触发内存分配或阻塞读。
		switch opcode {
		case 0x0:
			if !inFrag {
				c.sendClose(1002, "unexpected continuation frame")
				return nil, errWSProtocol
			}
		case 0x1, 0x2:
			if inFrag {
				c.sendClose(1002, "unexpected data frame during fragmentation")
				return nil, errWSProtocol
			}
		case 0x8, 0x9, 0xA:
			// valid control frame
		default:
			c.sendClose(1002, "unsupported opcode")
			return nil, errWSProtocol
		}

		switch plen {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return nil, err
			}
			plen = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return nil, err
			}
			plen = binary.BigEndian.Uint64(ext[:])
			if plen&(1<<63) != 0 {
				c.sendClose(1002, "invalid length")
				return nil, errWSProtocol
			}
		}

		isControl := (opcode & 0x08) != 0
		if isControl {
			if !fin || plen > wsMaxControlPayload {
				c.sendClose(1002, "invalid control frame")
				return nil, errWSProtocol
			}
		} else {
			if plen > uint64(maxMessageSize) || uint64(len(frag))+plen > uint64(maxMessageSize) {
				c.sendClose(1009, "message too large")
				return nil, errWSMessageTooLong
			}
		}

		var mask [4]byte
		if _, err := io.ReadFull(c.br, mask[:]); err != nil {
			return nil, err
		}

		payload := make([]byte, int(plen))
		if plen > 0 {
			if _, err := io.ReadFull(c.br, payload); err != nil {
				return nil, err
			}
			for i := range payload {
				payload[i] ^= mask[i&3]
			}
		}

		switch opcode {
		case 0x8: // Close
			c.sendClose(1000, "")
			return nil, io.EOF
		case 0x9: // Ping
			controlCount++
			if controlCount > wsMaxConsecutiveIgnored {
				c.sendClose(1008, "too many control frames")
				return nil, errWSProtocol
			}
			if err := c.writeControlFrame(0xA, payload, wsControlWriteTimeout); err != nil {
				return nil, err
			}
		case 0xA: // Pong
			controlCount++
			if controlCount > wsMaxConsecutiveIgnored {
				c.sendClose(1008, "too many control frames")
				return nil, errWSProtocol
			}
		case 0x1, 0x2: // Text / Binary
			if fin {
				return payload, nil
			}
			inFrag = true
			fragCount = 1
			frag = append(frag[:0], payload...)
		case 0x0: // Continuation
			fragCount++
			if fragCount > wsMaxFragments {
				c.sendClose(1008, "too many fragments")
				return nil, errWSProtocol
			}
			frag = append(frag, payload...)
			if fin {
				out := frag
				frag = nil
				inFrag = false
				return out, nil
			}
		}
	}
}

func (c *wsNetConn) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed.Load() {
		return 0, net.ErrClosed
	}
	lines := bytes.Split(p, []byte{'\n'})
	for _, line := range lines {
		if len(line) == 0 {
			continue
		}
		if err := c.writeFrameLocked(0x1, line); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (c *wsNetConn) writeControlFrame(opcode byte, payload []byte, timeout time.Duration) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed.Load() {
		return net.ErrClosed
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(timeout))
	err := c.writeFrameLocked(opcode, payload)
	if !c.closed.Load() {
		var prev time.Time
		if ns := c.writeDeadlineNano.Load(); ns > 0 {
			prev = time.Unix(0, ns)
		}
		_ = c.conn.SetWriteDeadline(prev)
	}
	return err
}

func (c *wsNetConn) writeFrameLocked(opcode byte, payload []byte) error {
	var hdr [10]byte
	hdr[0] = 0x80 | (opcode & 0x0F)
	n := 2
	l := len(payload)
	switch {
	case l < 126:
		hdr[1] = byte(l)
	case l <= 0xFFFF:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(l))
		n = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(l))
		n = 10
	}
	if err := writeFull(c.conn, hdr[:n]); err != nil {
		return err
	}
	if l > 0 {
		if err := writeFull(c.conn, payload); err != nil {
			return err
		}
	}
	return nil
}

func writeFull(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		b = b[n:]
	}
	return nil
}

func (c *wsNetConn) sendClose(code uint16, reason string) {
	if len(reason) > wsMaxControlPayload-2 {
		reason = reason[:wsMaxControlPayload-2]
	}
	buf := make([]byte, 2+len(reason))
	binary.BigEndian.PutUint16(buf[0:2], code)
	copy(buf[2:], reason)
	_ = c.writeControlFrame(0x8, buf, wsCloseWriteTimeout)
}

func (c *wsNetConn) Close() error {
	c.closed.Store(true)
	return c.conn.Close()
}

func (c *wsNetConn) LocalAddr() net.Addr  { return c.conn.LocalAddr() }
func (c *wsNetConn) RemoteAddr() net.Addr { return c.conn.RemoteAddr() }
func (c *wsNetConn) SetDeadline(t time.Time) error {
	if t.IsZero() {
		c.writeDeadlineNano.Store(0)
	} else {
		c.writeDeadlineNano.Store(t.UnixNano())
	}
	return c.conn.SetDeadline(t)
}
func (c *wsNetConn) SetReadDeadline(t time.Time) error { return c.conn.SetReadDeadline(t) }
func (c *wsNetConn) SetWriteDeadline(t time.Time) error {
	if t.IsZero() {
		c.writeDeadlineNano.Store(0)
	} else {
		c.writeDeadlineNano.Store(t.UnixNano())
	}
	return c.conn.SetWriteDeadline(t)
}
