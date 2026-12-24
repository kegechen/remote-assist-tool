package adblocal

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	adbCmdSYNC uint32 = 0x434e5953
	adbCmdCNXN uint32 = 0x4e584e43
	adbCmdOPEN uint32 = 0x4e45504f
	adbCmdOKAY uint32 = 0x59414b4f
	adbCmdCLSE uint32 = 0x45534c43
	adbCmdWRTE uint32 = 0x45545257
	adbCmdAUTH uint32 = 0x48545541
	adbCmdSTLS uint32 = 0x534c5453

	adbAuthToken        uint32 = 1
	adbAuthSignature    uint32 = 2
	adbAuthRSAPublicKey uint32 = 3

	adbVersion            uint32 = 0x01000001
	adbVersionSkipCheck   uint32 = 0x01000001
	adbSTLSVersion        uint32 = 0x01000000
	adbMaxPayload         uint32 = 1024 * 1024
	adbHeaderSize                = 24
	defaultConnectTimeout        = 12 * time.Second

	// ADB shell_v2 子包类型
	shellV2IDStdin            byte = 0
	shellV2IDStdout           byte = 1
	shellV2IDStderr           byte = 2
	shellV2IDExit             byte = 3
	shellV2IDCloseStdin       byte = 4
	shellV2IDWindowSizeChange byte = 5
)

const adbHostCNXNBanner = "host::features=shell_v2,cmd,stat_v2,ls_v2,fixed_push_mkdir,apex,abb,fixed_push_symlink_timestamp,abb_exec,remount_shell,track_app,sendrecv_v2,sendrecv_v2_brotli,sendrecv_v2_lz4,sendrecv_v2_zstd,sendrecv_v2_dry_run_send\x00"

type adbMessage struct {
	cmd  uint32
	arg0 uint32
	arg1 uint32
	data []byte
}

// Client 表示一条到本机（或局域网）Android adbd 的持久化多路复用连接。
type Client struct {
	addr         string
	port         int
	banner       string
	hasShellV2   bool
	maxPayload   uint32
	onDisconnect func(error)

	conn    net.Conn
	writeMu sync.Mutex

	nextLocalID atomic.Uint32
	streamsMu   sync.Mutex
	streams     map[uint32]*adbStream

	closedCh  chan struct{}
	closeOnce sync.Once
	closeErr  error
}

type adbStream struct {
	client   *Client
	localID  uint32
	remoteID uint32

	readyCh  chan error
	ackCh    chan struct{}
	closedCh chan struct{}

	// 按 ADB 协议单流 WRTE->OKAY 流控：readLoop 只做非阻塞入队，消费者取出后再回 OKAY，
	// 彻底杜绝 readLoop 被慢流阻塞或单流自死锁。
	recvMu     sync.Mutex
	recvQueue  [][]byte
	recvNotify chan struct{}

	mu     sync.Mutex
	closed bool
}

// Connect 连接到 Android adbd（支持 Android 11+ TLS 1.3 A_STLS 与旧版 TCP A_AUTH 认证）。
func Connect(ctx context.Context, host string, port int, key *Key, onDisconnect func(error)) (*Client, error) {
	if key == nil {
		return nil, errors.New("adblocal: nil adb key")
	}
	if port <= 0 || port > 65535 {
		return nil, fmt.Errorf("adblocal: 无效的 ADB 连接端口 %d", port)
	}
	if strings.TrimSpace(host) == "" {
		host = "127.0.0.1"
	}

	handshakeCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		handshakeCtx, cancel = context.WithTimeout(ctx, defaultConnectTimeout)
		defer cancel()
	}

	addr := net.JoinHostPort(host, strconv.Itoa(port))
	var d net.Dialer
	conn, err := d.DialContext(handshakeCtx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("adblocal: 连接 ADB 端口 %s 失败: %w", addr, err)
	}
	if dl, ok := handshakeCtx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	// 发送 A_CNXN
	if err := writeADBMessage(conn, adbCmdCNXN, adbVersion, adbMaxPayload, []byte(adbHostCNXNBanner)); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("adblocal: 发送 CNXN 失败: %w", err)
	}

	msg, err := readADBMessage(conn, adbMaxPayload)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("adblocal: 读取 CNXN 响应失败: %w", err)
	}

	authStage := 0 // 0=未发, 1=已发签名, 2=已发公钥
	for msg.cmd != adbCmdCNXN {
		switch msg.cmd {
		case adbCmdSTLS:
			if err := writeADBMessage(conn, adbCmdSTLS, adbSTLSVersion, 0, nil); err != nil {
				_ = conn.Close()
				return nil, fmt.Errorf("adblocal: 发送 STLS 响应失败: %w", err)
			}
			tlsConn := tls.Client(conn, key.ClientTLSConfig())
			if err := tlsConn.HandshakeContext(handshakeCtx); err != nil {
				_ = conn.Close()
				return nil, fmt.Errorf("adblocal: ADB TLS 1.3 握手失败（请先完成无线调试配对）: %w", err)
			}
			conn = tlsConn
			msg, err = readADBMessage(conn, adbMaxPayload)
			if err != nil {
				_ = conn.Close()
				return nil, fmt.Errorf("adblocal: TLS 握手后读取 CNXN 失败（密钥可能未配对）: %w", err)
			}

		case adbCmdAUTH:
			if msg.arg0 != adbAuthToken {
				_ = conn.Close()
				return nil, fmt.Errorf("adblocal: 意外的 AUTH 子类型 %d", msg.arg0)
			}
			switch authStage {
			case 0:
				sig, serr := key.SignToken(msg.data)
				if serr != nil {
					_ = conn.Close()
					return nil, serr
				}
				if err := writeADBMessage(conn, adbCmdAUTH, adbAuthSignature, 0, sig); err != nil {
					_ = conn.Close()
					return nil, err
				}
				authStage = 1
			case 1:
				pub, perr := key.ADBPublicKey()
				if perr != nil {
					_ = conn.Close()
					return nil, perr
				}
				if err := writeADBMessage(conn, adbCmdAUTH, adbAuthRSAPublicKey, 0, pub); err != nil {
					_ = conn.Close()
					return nil, err
				}
				authStage = 2
			default:
				_ = conn.Close()
				return nil, errors.New("adblocal: AUTH 认证被对端拒绝（请在手机端确认授权）")
			}
			msg, err = readADBMessage(conn, adbMaxPayload)
			if err != nil {
				_ = conn.Close()
				return nil, fmt.Errorf("adblocal: AUTH 认证失败: %w", err)
			}

		default:
			_ = conn.Close()
			return nil, fmt.Errorf("adblocal: 握手阶段收到未知命令 0x%08x", msg.cmd)
		}
	}

	_ = conn.SetDeadline(time.Time{})

	maxPayload := msg.arg1
	if maxPayload == 0 || maxPayload > adbMaxPayload {
		maxPayload = adbMaxPayload
	}
	if maxPayload < 4096 {
		maxPayload = 4096
	}
	banner := strings.TrimRight(string(msg.data), "\x00")

	c := &Client{
		addr:         addr,
		port:         port,
		banner:       banner,
		hasShellV2:   strings.Contains(banner, "shell_v2"),
		maxPayload:   maxPayload,
		onDisconnect: onDisconnect,
		conn:         conn,
		streams:      make(map[uint32]*adbStream),
		closedCh:     make(chan struct{}),
	}
	go c.readLoop()
	return c, nil
}

// Addr 返回当前连接的 host:port。
func (c *Client) Addr() string { return c.addr }

// Port 返回当前连接的端口号。
func (c *Client) Port() int { return c.port }

// Banner 返回 adbd 在 A_CNXN 中通告的设备横幅与特性列表。
func (c *Client) Banner() string { return c.banner }

// HasShellV2 返回远端 adbd 是否支持 shell_v2 协议。
func (c *Client) HasShellV2() bool { return c.hasShellV2 }

// Alive 返回当前 ADB 连接是否仍然活跃。
func (c *Client) Alive() bool {
	select {
	case <-c.closedCh:
		return false
	default:
		return true
	}
}

// Close 主动断开 ADB 连接并终止所有在途多路复用流。
func (c *Client) Close() {
	c.shutdown(errors.New("adblocal: client closed"))
}

func (c *Client) shutdown(err error) {
	c.closeOnce.Do(func() {
		c.closeErr = err
		close(c.closedCh)
		_ = c.conn.Close()

		c.streamsMu.Lock()
		all := make([]*adbStream, 0, len(c.streams))
		for id, st := range c.streams {
			all = append(all, st)
			delete(c.streams, id)
		}
		c.streamsMu.Unlock()

		for _, st := range all {
			st.finish(err)
		}
		if c.onDisconnect != nil {
			go c.onDisconnect(err)
		}
	})
}

func (c *Client) sendMsg(cmd, arg0, arg1 uint32, data []byte) error {
	select {
	case <-c.closedCh:
		return errors.New("adblocal: connection closed")
	default:
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := writeADBMessage(c.conn, cmd, arg0, arg1, data); err != nil {
		go c.shutdown(err)
		return err
	}
	return nil
}

func (c *Client) readLoop() {
	for {
		msg, err := readADBMessage(c.conn, c.maxPayload)
		if err != nil {
			c.shutdown(err)
			return
		}
		switch msg.cmd {
		case adbCmdOKAY:
			st := c.getStream(msg.arg1)
			if st != nil {
				st.onOkay(msg.arg0)
			}
		case adbCmdWRTE:
			st := c.getStream(msg.arg1)
			if st != nil {
				// 非阻塞入队；若为空包则立即回 OKAY，非空包留待消费者读出后由 readChunk 异步回 OKAY（反压流控）。
				if len(msg.data) == 0 {
					go func(lid, rid uint32) {
						_ = c.sendMsg(adbCmdOKAY, lid, rid, nil)
					}(st.localID, msg.arg0)
				} else {
					st.enqueueRecv(msg.arg0, msg.data)
				}
			} else {
				go func(lid, rid uint32) {
					_ = c.sendMsg(adbCmdCLSE, lid, rid, nil)
				}(msg.arg1, msg.arg0)
			}
		case adbCmdCLSE:
			st := c.removeStream(msg.arg1)
			if st != nil {
				// 回复 CLSE 确认流关闭
				if msg.arg0 != 0 {
					_ = c.sendMsg(adbCmdCLSE, st.localID, msg.arg0, nil)
				}
				st.finish(io.EOF)
			}
		default:
		}
	}
}

func (c *Client) getStream(localID uint32) *adbStream {
	c.streamsMu.Lock()
	defer c.streamsMu.Unlock()
	return c.streams[localID]
}

func (c *Client) removeStream(localID uint32) *adbStream {
	c.streamsMu.Lock()
	defer c.streamsMu.Unlock()
	st := c.streams[localID]
	delete(c.streams, localID)
	return st
}

func (c *Client) openStream(ctx context.Context, destination string) (*adbStream, error) {
	if !c.Alive() {
		return nil, errors.New("adblocal: connection closed")
	}
	localID := c.nextLocalID.Add(1)
	if localID == 0 {
		localID = c.nextLocalID.Add(1)
	}
	st := &adbStream{
		client:     c,
		localID:    localID,
		readyCh:    make(chan error, 1),
		ackCh:      make(chan struct{}, 1),
		recvNotify: make(chan struct{}, 1),
		closedCh:   make(chan struct{}),
	}

	c.streamsMu.Lock()
	select {
	case <-c.closedCh:
		c.streamsMu.Unlock()
		return nil, errors.New("adblocal: connection closed")
	default:
		c.streams[localID] = st
	}
	c.streamsMu.Unlock()

	destBytes := []byte(destination)
	if len(destBytes) == 0 || destBytes[len(destBytes)-1] != 0 {
		destBytes = append(destBytes, 0)
	}
	if err := c.sendMsg(adbCmdOPEN, localID, 0, destBytes); err != nil {
		c.removeStream(localID)
		return nil, err
	}

	select {
	case err := <-st.readyCh:
		if err != nil {
			c.removeStream(localID)
			return nil, err
		}
		return st, nil
	case <-ctx.Done():
		c.removeStream(localID)
		st.Close()
		return nil, ctx.Err()
	case <-c.closedCh:
		c.removeStream(localID)
		return nil, errors.New("adblocal: connection closed while opening stream")
	}
}

func (s *adbStream) onOkay(remoteID uint32) {
	s.mu.Lock()
	first := s.remoteID == 0
	if first {
		s.remoteID = remoteID
	}
	s.mu.Unlock()
	if first {
		select {
		case s.readyCh <- nil:
		default:
		}
		return
	}
	select {
	case s.ackCh <- struct{}{}:
	default:
	}
}

func (s *adbStream) enqueueRecv(remoteID uint32, data []byte) {
	cp := make([]byte, len(data))
	copy(cp, data)
	s.mu.Lock()
	if s.remoteID == 0 && remoteID != 0 {
		s.remoteID = remoteID
	}
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return
	}
	s.recvMu.Lock()
	s.recvQueue = append(s.recvQueue, cp)
	s.recvMu.Unlock()
	select {
	case s.recvNotify <- struct{}{}:
	default:
	}
}

func (s *adbStream) popRecv() ([]byte, bool) {
	s.recvMu.Lock()
	if len(s.recvQueue) == 0 {
		s.recvMu.Unlock()
		return nil, false
	}
	b := s.recvQueue[0]
	s.recvQueue[0] = nil
	s.recvQueue = s.recvQueue[1:]
	if len(s.recvQueue) == 0 {
		s.recvQueue = nil
	}
	s.recvMu.Unlock()
	return b, true
}

func (s *adbStream) finish(err error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	wasReady := s.remoteID != 0
	s.mu.Unlock()

	if !wasReady {
		if err == nil || errors.Is(err, io.EOF) {
			err = errors.New("adblocal: stream rejected by adbd")
		}
		select {
		case s.readyCh <- err:
		default:
		}
	}
	close(s.closedCh)
}

func (s *adbStream) Write(ctx context.Context, data []byte) error {
	maxChunk := int(s.client.maxPayload)
	if maxChunk <= 0 || maxChunk > 65536 {
		maxChunk = 65536
	}
	for len(data) > 0 {
		chunk := data
		if len(chunk) > maxChunk {
			chunk = data[:maxChunk]
		}
		s.mu.Lock()
		closed := s.closed
		remoteID := s.remoteID
		s.mu.Unlock()
		if closed || remoteID == 0 {
			return io.ErrClosedPipe
		}
		if err := s.client.sendMsg(adbCmdWRTE, s.localID, remoteID, chunk); err != nil {
			return err
		}
		select {
		case <-s.ackCh:
		case <-s.closedCh:
			return io.ErrClosedPipe
		case <-ctx.Done():
			// 写确认超时后关闭该流，防止迟到的 OKAY 破坏后续单包在途流控
			s.Close()
			return ctx.Err()
		case <-s.client.closedCh:
			return errors.New("adblocal: connection closed")
		}
		data = data[len(chunk):]
	}
	return nil
}

func (s *adbStream) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	remoteID := s.remoteID
	s.closed = true
	s.mu.Unlock()

	s.client.removeStream(s.localID)
	if remoteID != 0 {
		_ = s.client.sendMsg(adbCmdCLSE, s.localID, remoteID, nil)
	}
	close(s.closedCh)
}

func (s *adbStream) readChunk(ctx context.Context) ([]byte, error) {
	for {
		if b, ok := s.popRecv(); ok {
			s.ackRecv()
			return b, nil
		}
		select {
		case <-s.recvNotify:
		case <-s.closedCh:
			if b, ok := s.popRecv(); ok {
				return b, nil
			}
			return nil, io.EOF
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (s *adbStream) ackRecv() {
	s.mu.Lock()
	closed := s.closed
	remoteID := s.remoteID
	s.mu.Unlock()
	if !closed && remoteID != 0 {
		_ = s.client.sendMsg(adbCmdOKAY, s.localID, remoteID, nil)
	}
}

// ---------- shell_v2 子包解析器 ----------

type shellV2Parser struct {
	buf bytes.Buffer
}

func (p *shellV2Parser) feed(chunk []byte, onPacket func(id byte, payload []byte) error) error {
	p.buf.Write(chunk)
	for p.buf.Len() >= 5 {
		raw := p.buf.Bytes()
		id := raw[0]
		n := int(binary.LittleEndian.Uint32(raw[1:5]))
		if n < 0 || n > 4*1024*1024 {
			return fmt.Errorf("adblocal: invalid shell_v2 packet length %d", n)
		}
		if p.buf.Len() < 5+n {
			return nil
		}
		p.buf.Next(5)
		payload := make([]byte, n)
		_, _ = p.buf.Read(payload)
		if err := onPacket(id, payload); err != nil {
			return err
		}
	}
	return nil
}

func encodeShellV2Packet(id byte, payload []byte) []byte {
	out := make([]byte, 5+len(payload))
	out[0] = id
	binary.LittleEndian.PutUint32(out[1:5], uint32(len(payload)))
	copy(out[5:], payload)
	return out
}

// Exec 通过 ADB shell（优先 shell,v2,raw，支持独立 stdout/stderr 与精确退出码）执行命令。
func (c *Client) Exec(ctx context.Context, command string, stdin []byte, stdout, stderr io.Writer) (int, error) {
	if c.hasShellV2 {
		return c.execShellV2(ctx, command, stdin, stdout, stderr)
	}
	return c.execShellLegacy(ctx, command, stdout)
}

func (c *Client) execShellV2(ctx context.Context, command string, stdin []byte, stdout, stderr io.Writer) (int, error) {
	st, err := c.openStream(ctx, "shell,v2,raw:"+command+"\x00")
	if err != nil {
		return -1, err
	}
	defer st.Close()

	// 监听 ctx 取消并立刻发 CLSE 中止远端命令
	doneWatch := make(chan struct{})
	defer close(doneWatch)
	go func() {
		select {
		case <-ctx.Done():
			st.Close()
		case <-doneWatch:
		}
	}()

	if len(stdin) > 0 {
		if err := st.Write(ctx, encodeShellV2Packet(shellV2IDStdin, stdin)); err != nil {
			return -1, err
		}
	}
	_ = st.Write(ctx, encodeShellV2Packet(shellV2IDCloseStdin, nil))

	var parser shellV2Parser
	exitCode := 0
	gotExit := false
	for {
		chunk, rerr := st.readChunk(ctx)
		if len(chunk) > 0 {
			perr := parser.feed(chunk, func(id byte, payload []byte) error {
				switch id {
				case shellV2IDStdout:
					if stdout != nil && len(payload) > 0 {
						_, werr := stdout.Write(payload)
						return werr
					}
				case shellV2IDStderr:
					if stderr != nil && len(payload) > 0 {
						_, werr := stderr.Write(payload)
						return werr
					}
				case shellV2IDExit:
					if len(payload) > 0 {
						exitCode = int(payload[0])
					}
					gotExit = true
				}
				return nil
			})
			if perr != nil {
				return -1, perr
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				if !gotExit && ctx.Err() != nil {
					return -1, ctx.Err()
				}
				return exitCode, nil
			}
			return -1, rerr
		}
	}
}

func (c *Client) execShellLegacy(ctx context.Context, command string, stdout io.Writer) (int, error) {
	st, err := c.openStream(ctx, "shell:"+command+"\x00")
	if err != nil {
		return -1, err
	}
	defer st.Close()

	doneWatch := make(chan struct{})
	defer close(doneWatch)
	go func() {
		select {
		case <-ctx.Done():
			st.Close()
		case <-doneWatch:
		}
	}()

	for {
		chunk, rerr := st.readChunk(ctx)
		if len(chunk) > 0 && stdout != nil {
			if _, werr := stdout.Write(chunk); werr != nil {
				return -1, werr
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return 0, nil
			}
			return -1, rerr
		}
	}
}

// PTYStream 表示一条基于 ADB shell,v2 的交互式 uid=2000 真 PTY 会话。
type PTYStream struct {
	st      *adbStream
	shellV2 bool

	writeMu sync.Mutex
	outCh   chan []byte
	doneCh  chan struct{}

	mu       sync.Mutex
	exitCode int
	err      error
}

// OpenPTY 打开一条 ADB uid=2000 交互式真 PTY 终端，支持窗口缩放（SIGWINCH）与 Ctrl+C。
func (c *Client) OpenPTY(ctx context.Context, term string, cols, rows uint16) (*PTYStream, error) {
	cleanTerm := sanitizeADBTerm(term)
	dest := "shell,v2,TERM=" + cleanTerm + ":\x00"
	v2 := c.hasShellV2
	if !v2 {
		dest = "shell:\x00"
	}
	st, err := c.openStream(ctx, dest)
	if err != nil {
		return nil, err
	}
	ps := &PTYStream{
		st:      st,
		shellV2: v2,
		outCh:   make(chan []byte, 64),
		doneCh:  make(chan struct{}),
	}
	// 先启动输出消费协程再发送初始 Resize，确保流控顺畅不阻塞
	go ps.pumpOutput()
	if v2 && cols > 0 && rows > 0 {
		_ = ps.Resize(cols, rows)
	}
	return ps, nil
}

func sanitizeADBTerm(term string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(term) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' || r == '+' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "xterm-256color"
	}
	return b.String()
}

func (p *PTYStream) pumpOutput() {
	defer close(p.doneCh)
	var parser shellV2Parser
	for {
		chunk, err := p.st.readChunk(context.Background())
		if len(chunk) > 0 {
			if p.shellV2 {
				perr := parser.feed(chunk, func(id byte, payload []byte) error {
					switch id {
					case shellV2IDStdout, shellV2IDStderr:
						if len(payload) > 0 {
							cp := make([]byte, len(payload))
							copy(cp, payload)
							select {
							case p.outCh <- cp:
							case <-p.st.closedCh:
								return io.EOF
							}
						}
					case shellV2IDExit:
						if len(payload) > 0 {
							p.mu.Lock()
							p.exitCode = int(payload[0])
							p.mu.Unlock()
						}
					}
					return nil
				})
				if perr != nil {
					p.mu.Lock()
					if !errors.Is(perr, io.EOF) {
						p.err = perr
					}
					p.mu.Unlock()
					return
				}
			} else {
				cp := make([]byte, len(chunk))
				copy(cp, chunk)
				select {
				case p.outCh <- cp:
				case <-p.st.closedCh:
					return
				}
			}
		}
		if err != nil {
			p.mu.Lock()
			if !errors.Is(err, io.EOF) {
				p.err = err
			}
			p.mu.Unlock()
			return
		}
	}
}

// ReadOutput 阻塞读取下一块终端输出；会话结束并排空后返回 io.EOF。
func (p *PTYStream) ReadOutput(ctx context.Context) ([]byte, error) {
	select {
	case b := <-p.outCh:
		return b, nil
	default:
	}
	select {
	case b := <-p.outCh:
		return b, nil
	case <-p.doneCh:
		select {
		case b := <-p.outCh:
			return b, nil
		default:
			return nil, io.EOF
		}
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Write 向远端 PTY 写入输入字节（原始字节流，支持 Ctrl+C 等控制字符）。
func (p *PTYStream) Write(ctx context.Context, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if p.shellV2 {
		return p.st.Write(ctx, encodeShellV2Packet(shellV2IDStdin, data))
	}
	return p.st.Write(ctx, data)
}

// Resize 通过 shell_v2 ID_WINDOW_SIZE_CHANGE 通知内核 PTY 调整窗口尺寸。
func (p *PTYStream) Resize(cols, rows uint16) error {
	if !p.shellV2 || cols == 0 || rows == 0 {
		return nil
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	// AOSP adbd shell_v2 格式："<rows>x<cols>,<xpixel>x<ypixel>\x00"
	sz := fmt.Sprintf("%dx%d,0x0\x00", rows, cols)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return p.st.Write(ctx, encodeShellV2Packet(shellV2IDWindowSizeChange, []byte(sz)))
}

// Wait 等待 PTY 会话结束并返回退出码。
func (p *PTYStream) Wait() (int, error) {
	<-p.doneCh
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exitCode, p.err
}

// Close 主动关闭 PTY 流。
func (p *PTYStream) Close() {
	p.st.Close()
}

// ---------- ADB 24 字节消息帧编解码 ----------

func adbChecksum(data []byte) uint32 {
	var sum uint32
	for _, b := range data {
		sum += uint32(b)
	}
	return sum
}

func writeADBMessage(w io.Writer, cmd, arg0, arg1 uint32, data []byte) error {
	var hdr [adbHeaderSize]byte
	binary.LittleEndian.PutUint32(hdr[0:4], cmd)
	binary.LittleEndian.PutUint32(hdr[4:8], arg0)
	binary.LittleEndian.PutUint32(hdr[8:12], arg1)
	binary.LittleEndian.PutUint32(hdr[12:16], uint32(len(data)))
	binary.LittleEndian.PutUint32(hdr[16:20], adbChecksum(data))
	binary.LittleEndian.PutUint32(hdr[20:24], cmd^0xffffffff)
	if err := writeFull(w, hdr[:]); err != nil {
		return err
	}
	if len(data) > 0 {
		return writeFull(w, data)
	}
	return nil
}

func readADBMessage(r io.Reader, maxPayload uint32) (*adbMessage, error) {
	var hdr [adbHeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	cmd := binary.LittleEndian.Uint32(hdr[0:4])
	arg0 := binary.LittleEndian.Uint32(hdr[4:8])
	arg1 := binary.LittleEndian.Uint32(hdr[8:12])
	dataLen := binary.LittleEndian.Uint32(hdr[12:16])
	magic := binary.LittleEndian.Uint32(hdr[20:24])
	if magic != (cmd ^ 0xffffffff) {
		return nil, fmt.Errorf("adblocal: invalid adb header magic 0x%08x for cmd 0x%08x", magic, cmd)
	}
	if maxPayload == 0 {
		maxPayload = adbMaxPayload
	}
	if dataLen > maxPayload && dataLen > adbMaxPayload {
		return nil, fmt.Errorf("adblocal: payload length %d exceeds limit %d", dataLen, maxPayload)
	}
	var data []byte
	if dataLen > 0 {
		data = make([]byte, dataLen)
		if _, err := io.ReadFull(r, data); err != nil {
			return nil, err
		}
	}
	return &adbMessage{
		cmd:  cmd,
		arg0: arg0,
		arg1: arg1,
		data: data,
	}, nil
}
