package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"math/big"
	"net"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/remote-assist/tool/internal/proto"
)

// standaloneRelay 是 --standalone（LAN 单机）模式使用的轻量进程内 TLS 中继。
// 它只实现单机局域网协助所需的注册、配对、心跳与消息转发协议，不依赖重型服务端包
// （internal/relay、blocklist、pkg/relayext、STUN/QUIC/目录/配额等），既与公网 relay
// 保持一致的客户端线协议，又将 remote 客户端二进制体积缩减约 0.8 MB。

const (
	standaloneMaxMessageSize     = 4 << 20 // 4 MiB，与公网 relay 保持一致
	standaloneReadIdleTimeout    = 2 * time.Minute
	standaloneWriteTimeout       = 30 * time.Second
	standaloneTLSHandshakeWindow = 30 * time.Second
	standaloneMaxConns           = 64
	standaloneMaxConnsPerIP      = 8
	standaloneMaxSessions        = 16
	standaloneMaxJoinFailures    = 5
	standaloneJoinRateWindow     = time.Minute
	standaloneJoinMaxAttemptsIP  = 20
	standaloneJoinLimitMaxHosts  = 256
	standaloneCodeCharset        = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
	standaloneDefaultCodeLen     = 12
	standaloneMaxPeerRunes       = 120
)

type standaloneRelayConfig struct {
	ListenAddr  string
	TLSCertFile string
	TLSKeyFile  string
	CodeTTL     time.Duration
	CodeMaxAge  time.Duration
	CodeLength  int
	NoAuth      bool
}

type standaloneConn struct {
	id                 string
	conn               net.Conn
	remoteHost         string
	isLoopback         bool
	writeMu            sync.Mutex
	role               string // "", "share", "help"（仅在所属读循环 goroutine 访问）
	clientID           string
	version            string
	host               string
	supportsStickyCode bool
	helpTag            string
	joinFailures       int
}

type standaloneSession struct {
	id          string
	code        string
	clientID    string
	share       *standaloneConn
	help        *standaloneConn
	createdAt   time.Time
	expiresAt   time.Time
	shareOnline bool
	// shareReady 屏障：RegisterResponse 写出完毕后才置 true，防止并发 Join 把
	// SessionReady 抢先发给仍在等待 RegisterResponse 的 share 连接。
	shareReady bool
}

type standaloneJoinWindow struct {
	windowStart time.Time
	attempts    int
}

type standaloneRelay struct {
	cfg      standaloneRelayConfig
	listener net.Listener

	mu           sync.Mutex
	nonLoopback  int            // 仅统计非 loopback 连接，保证本机 share 重连永远不被外部 LAN 连接挤占名额
	connPerIP    map[string]int // 非 loopback 单 IP 当前并发连接数
	joinAttempts map[string]*standaloneJoinWindow
	activeConns  map[string]*standaloneConn
	byCode       map[string]*standaloneSession
	byClient     map[string]*standaloneSession
	byConnID     map[string]*standaloneSession
	closed       bool
}

func newStandaloneRelay(cfg standaloneRelayConfig) (*standaloneRelay, error) {
	if cfg.CodeTTL <= 0 {
		cfg.CodeTTL = 30 * time.Minute
	}
	if cfg.CodeLength <= 0 {
		cfg.CodeLength = standaloneDefaultCodeLen
	}
	cert, err := tls.LoadX509KeyPair(cfg.TLSCertFile, cfg.TLSKeyFile)
	if err != nil {
		return nil, err
	}
	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}
	ln, err := tls.Listen("tcp", cfg.ListenAddr, tlsCfg)
	if err != nil {
		return nil, err
	}
	return &standaloneRelay{
		cfg:          cfg,
		listener:     ln,
		connPerIP:    make(map[string]int),
		joinAttempts: make(map[string]*standaloneJoinWindow),
		activeConns:  make(map[string]*standaloneConn),
		byCode:       make(map[string]*standaloneSession),
		byClient:     make(map[string]*standaloneSession),
		byConnID:     make(map[string]*standaloneSession),
	}, nil
}

func (s *standaloneRelay) Addr() net.Addr {
	return s.listener.Addr()
}

func (s *standaloneRelay) Close() error {
	s.mu.Lock()
	s.closed = true
	conns := make([]*standaloneConn, 0, len(s.activeConns))
	for _, c := range s.activeConns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	err := s.listener.Close()
	for _, c := range conns {
		if c.conn != nil {
			_ = c.conn.Close()
		}
	}
	return err
}

func (s *standaloneRelay) StartWithContext(ctx context.Context) error {
	stopCleanup := make(chan struct{})
	defer close(stopCleanup)
	go s.cleanupLoop(stopCleanup)

	go func() {
		select {
		case <-ctx.Done():
			_ = s.Close()
		case <-stopCleanup:
		}
	}()

	for {
		conn, err := s.listener.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed {
				return nil
			}
			return err
		}
		go s.serveConn(conn)
	}
}

func (s *standaloneRelay) registerActiveConn(c *standaloneConn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	if !c.isLoopback {
		if s.nonLoopback >= standaloneMaxConns {
			return false
		}
		if c.remoteHost != "" && s.connPerIP[c.remoteHost] >= standaloneMaxConnsPerIP {
			return false
		}
		s.nonLoopback++
		if c.remoteHost != "" {
			s.connPerIP[c.remoteHost]++
		}
	}
	s.activeConns[c.id] = c
	return true
}

func (s *standaloneRelay) unregisterActiveConn(c *standaloneConn) {
	s.mu.Lock()
	if _, ok := s.activeConns[c.id]; ok {
		delete(s.activeConns, c.id)
		if !c.isLoopback {
			if s.nonLoopback > 0 {
				s.nonLoopback--
			}
			if c.remoteHost != "" {
				if n := s.connPerIP[c.remoteHost] - 1; n <= 0 {
					delete(s.connPerIP, c.remoteHost)
				} else {
					s.connPerIP[c.remoteHost] = n
				}
			}
		}
	}
	s.mu.Unlock()
}

func (s *standaloneRelay) cleanupLoop(stop <-chan struct{}) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			s.purgeExpired(time.Now())
		}
	}
}

// purgeExpired 清理已过期或超出绝对寿命（CodeMaxAge）的会话。
// 对齐公网 relay 语义：CodeMaxAge 到期时立即摘除 byCode 阻止新 join；进行中的
// share+help 会话保持 byConnID 不断流，空闲等待的 share 则回收索引并关闭连接促使换码。
func (s *standaloneRelay) purgeExpired(now time.Time) {
	var toClose []*standaloneConn
	s.mu.Lock()
	for code, sess := range s.byCode {
		maxAged := s.cfg.CodeMaxAge > 0 && now.Sub(sess.createdAt) >= s.cfg.CodeMaxAge
		ttlExpired := !sess.shareOnline && now.After(sess.expiresAt)
		if !maxAged && !ttlExpired {
			continue
		}
		delete(s.byCode, code)
		if sess.clientID != "" && s.byClient[sess.clientID] == sess {
			delete(s.byClient, sess.clientID)
		}
		// 若两端正在会话中，仅摘除 byCode/byClient 阻止新 join，保持当前数据通道不断流。
		if sess.shareOnline && sess.share != nil && sess.help != nil {
			continue
		}
		if sess.share != nil {
			delete(s.byConnID, sess.share.id)
			toClose = append(toClose, sess.share)
			sess.share = nil
		}
		if sess.help != nil {
			delete(s.byConnID, sess.help.id)
			toClose = append(toClose, sess.help)
			sess.help = nil
		}
		sess.shareOnline = false
		sess.shareReady = false
	}
	for k, w := range s.joinAttempts {
		if now.Sub(w.windowStart) >= standaloneJoinRateWindow {
			delete(s.joinAttempts, k)
		}
	}
	s.mu.Unlock()
	for _, c := range toClose {
		if c != nil && c.conn != nil {
			_ = c.conn.Close()
		}
	}
}

func (s *standaloneRelay) serveConn(conn net.Conn) {
	defer conn.Close()

	// 开启底层 TCP KeepAlive，加速检测 LAN 物理拔网线等半开连接。
	var rawConn net.Conn = conn
	if tc, ok := conn.(*tls.Conn); ok {
		rawConn = tc.NetConn()
	}
	if tcpConn, ok := rawConn.(*net.TCPConn); ok {
		_ = tcpConn.SetKeepAlive(true)
		_ = tcpConn.SetKeepAlivePeriod(30 * time.Second)
	}

	host := ""
	isLoop := false
	if conn.RemoteAddr() != nil {
		if h, _, err := net.SplitHostPort(conn.RemoteAddr().String()); err == nil {
			host = h
		} else {
			host = conn.RemoteAddr().String()
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			isLoop = true
		}
	}

	id, err := standaloneRandHex(16)
	if err != nil {
		return
	}
	c := &standaloneConn{
		id:         id,
		conn:       conn,
		remoteHost: host,
		isLoopback: isLoop,
	}
	if !s.registerActiveConn(c) {
		return
	}
	defer s.unregisterActiveConn(c)

	if tlsConn, ok := conn.(*tls.Conn); ok {
		_ = tlsConn.SetDeadline(time.Now().Add(standaloneTLSHandshakeWindow))
		if err := tlsConn.Handshake(); err != nil {
			return
		}
		_ = tlsConn.SetDeadline(time.Time{})
	}
	defer s.onDisconnect(c)

	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 0, 64*1024), standaloneMaxMessageSize)
	for {
		_ = conn.SetReadDeadline(time.Now().Add(standaloneReadIdleTimeout))
		if !scanner.Scan() {
			return
		}
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var msg proto.Message
		if err := json.Unmarshal(line, &msg); err != nil {
			return
		}
		if s.handleMessage(c, &msg) {
			return
		}
	}
}

func (s *standaloneRelay) handleMessage(c *standaloneConn, msg *proto.Message) (closeConn bool) {
	switch msg.Type {
	case proto.MsgRegisterRequest:
		if c.role != "" {
			return true
		}
		// standalone 中继仅为本机 share 提供内嵌中转：拒绝非 loopback 外部主机注册，
		// 防止 LAN 内第三方在 --no-auth 或已知 client_id 场景劫持本机 share，或批量注册打满内存。
		if !c.isLoopback {
			c.sendError("FORBIDDEN", "standalone relay only accepts local share registration")
			return true
		}
		var req proto.RegisterRequest
		if err := proto.DecodePayload(msg, &req); err != nil {
			return true
		}
		c.clientID = req.ClientID
		c.version = standaloneSanitizePeer(req.Version)
		c.host = standaloneSanitizePeer(req.Host)
		c.supportsStickyCode = req.SupportsStickyCode
		return s.handleRegister(c)

	case proto.MsgJoinRequest:
		if c.role != "" {
			return true
		}
		var req proto.JoinRequest
		if err := proto.DecodePayload(msg, &req); err != nil {
			return true
		}
		c.version = standaloneSanitizePeer(req.Version)
		c.host = standaloneSanitizePeer(req.Host)
		return s.handleJoin(c, req)

	case proto.MsgHeartbeat:
		if c.role == "" {
			return true
		}
		resp, _ := proto.NewMessage(proto.MsgHeartbeat, &proto.Heartbeat{Timestamp: time.Now().Unix()})
		_ = c.send(resp)
		return false

	case proto.MsgTunnelData,
		proto.MsgToolHello, proto.MsgToolHelloAck,
		proto.MsgToolReq, proto.MsgToolResp,
		proto.MsgToolStream, proto.MsgToolCancel,
		proto.MsgDeskReport:
		if c.role == "" {
			return true
		}
		if peer := s.findPeer(c.id); peer != nil {
			_ = peer.send(msg)
		}
		return false

	case proto.MsgPeerAddrAdvertise, proto.MsgP2PConnected:
		// standalone 模式禁用 P2P，忽略而不主动断连以兼容新版客户端。
		return c.role == ""

	default:
		return true
	}
}

// detachSessionLocked 彻底摘除一个旧会话的全部索引并清零状态，返回待锁外关闭的旧连接。
func (s *standaloneRelay) detachSessionLocked(sess *standaloneSession) (oldShare, oldHelp *standaloneConn) {
	if sess == nil {
		return nil, nil
	}
	if s.byCode[sess.code] == sess {
		delete(s.byCode, sess.code)
	}
	if sess.clientID != "" && s.byClient[sess.clientID] == sess {
		delete(s.byClient, sess.clientID)
	}
	if sess.share != nil {
		oldShare = sess.share
		delete(s.byConnID, oldShare.id)
		sess.share = nil
	}
	if sess.help != nil {
		oldHelp = sess.help
		delete(s.byConnID, oldHelp.id)
		sess.help = nil
	}
	sess.shareOnline = false
	sess.shareReady = false
	return oldShare, oldHelp
}

func (s *standaloneRelay) reportedExpiry(sess *standaloneSession, supportsSticky bool, now time.Time) int64 {
	var maxExp time.Time
	if s.cfg.CodeMaxAge > 0 {
		maxExp = sess.createdAt.Add(s.cfg.CodeMaxAge)
	}
	if !s.cfg.NoAuth && supportsSticky {
		if maxExp.IsZero() {
			return 0
		}
		return maxExp.Unix()
	}
	exp := now.Add(s.cfg.CodeTTL)
	if !maxExp.IsZero() && maxExp.Before(exp) {
		exp = maxExp
	}
	return exp.Unix()
}

func (s *standaloneRelay) handleRegister(c *standaloneConn) bool {
	now := time.Now()
	s.mu.Lock()
	var (
		sess      *standaloneSession
		toClose   []*standaloneConn
		oldHelps  []*standaloneConn
	)
	if c.clientID != "" {
		if existing := s.byClient[c.clientID]; existing != nil {
			maxAgeExpired := s.cfg.CodeMaxAge > 0 && now.Sub(existing.createdAt) >= s.cfg.CodeMaxAge
			if !maxAgeExpired && (existing.shareOnline || now.Before(existing.expiresAt)) && s.byCode[existing.code] == existing {
				sess = existing
				if existing.share != nil && existing.share != c {
					toClose = append(toClose, existing.share)
					delete(s.byConnID, existing.share.id)
				}
				if existing.help != nil {
					oldHelps = append(oldHelps, existing.help)
					delete(s.byConnID, existing.help.id)
					existing.help = nil
				}
				existing.share = c
				existing.shareOnline = true
				existing.shareReady = false
				existing.expiresAt = now.Add(s.cfg.CodeTTL)
				s.byConnID[c.id] = existing
			} else {
				// 旧会话已过绝对寿命/TTL 或已被替换：彻底摘除并回收旧连接，防止幽灵会话残留。
				os, oh := s.detachSessionLocked(existing)
				if os != nil && os != c {
					toClose = append(toClose, os)
				}
				if oh != nil {
					oldHelps = append(oldHelps, oh)
				}
			}
		}
	}

	if sess == nil {
		if !s.cfg.NoAuth && len(s.byCode) >= standaloneMaxSessions {
			s.mu.Unlock()
			c.sendError("TOO_MANY_SESSIONS", "standalone relay session limit reached")
			return true
		}
		code := proto.NoAuthCode
		if !s.cfg.NoAuth {
			found := false
			for i := 0; i < 8; i++ {
				cand, err := standaloneGenCode(s.cfg.CodeLength)
				if err != nil {
					s.mu.Unlock()
					c.sendError("CODE_GEN_FAILED", err.Error())
					return true
				}
				if _, taken := s.byCode[cand]; !taken {
					code = cand
					found = true
					break
				}
			}
			if !found {
				s.mu.Unlock()
				c.sendError("CODE_GEN_FAILED", "failed to allocate unique assistance code")
				return true
			}
		} else if existing := s.byCode[code]; existing != nil {
			// NoAuth 固定码被新 share 接管时，同步清理旧会话的 byClient/byCode/byConnID。
			os, oh := s.detachSessionLocked(existing)
			if os != nil && os != c {
				toClose = append(toClose, os)
			}
			if oh != nil {
				oldHelps = append(oldHelps, oh)
			}
		}
		sessID, err := standaloneRandHex(16)
		if err != nil {
			s.mu.Unlock()
			c.sendError("CODE_GEN_FAILED", err.Error())
			return true
		}
		sess = &standaloneSession{
			id:          sessID,
			code:        code,
			clientID:    c.clientID,
			share:       c,
			createdAt:   now,
			expiresAt:   now.Add(s.cfg.CodeTTL),
			shareOnline: true,
			shareReady:  false,
		}
		s.byCode[code] = sess
		if c.clientID != "" {
			s.byClient[c.clientID] = sess
		}
		s.byConnID[c.id] = sess
	}
	c.role = "share"
	code := sess.code
	reportedExp := s.reportedExpiry(sess, c.supportsStickyCode, now)
	s.mu.Unlock()

	for _, oc := range toClose {
		_ = oc.conn.Close()
	}

	// 必须先写出 RegisterResponse，再将 shareReady 置为 true，防止并发 Join 把
	// SessionReady 抢先发到 share 连接导致 register() 读到乱序消息。
	resp := &proto.RegisterResponse{
		Code:       code,
		ExpiresAt:  reportedExp,
		CodeSticky: !s.cfg.NoAuth,
	}
	msg, _ := proto.NewMessage(proto.MsgRegisterResponse, resp)
	if !c.send(msg) {
		return true
	}

	s.mu.Lock()
	published := sess.share == c && sess.shareOnline
	if published {
		sess.shareReady = true
	}
	s.mu.Unlock()
	if !published {
		return true
	}

	for _, oh := range oldHelps {
		oh.sendError(proto.ErrCodePeerReconnected, "被协助端连接已更新，请重新加入")
		_ = oh.conn.Close()
	}
	return false
}

func (s *standaloneRelay) handleJoin(c *standaloneConn, req proto.JoinRequest) bool {
	code := standaloneNormalizeCode(req.Code)
	canonical := ""
	if !s.cfg.NoAuth && req.SupportsCanonicalCode {
		code = strings.ToUpper(code)
		canonical = code
	}

	now := time.Now()
	s.mu.Lock()
	// 对非 loopback 来源按 IP 做滑动窗口 Join 速率限制，防止通过高速重连绕过单连接 5 次失败上限暴力枚举协助码。
	if !c.isLoopback && c.remoteHost != "" {
		if s.joinAttempts == nil {
			s.joinAttempts = make(map[string]*standaloneJoinWindow)
		}
		w, exists := s.joinAttempts[c.remoteHost]
		if !exists && len(s.joinAttempts) >= standaloneJoinLimitMaxHosts {
			for k, item := range s.joinAttempts {
				if now.Sub(item.windowStart) >= standaloneJoinRateWindow {
					delete(s.joinAttempts, k)
				}
			}
			// 清理过期项后仍满表：fail-closed 拒绝，防止多 IP 扫段撑爆内存或退化为 O(N^2) 扫描。
			if len(s.joinAttempts) >= standaloneJoinLimitMaxHosts {
				s.mu.Unlock()
				resp := &proto.JoinResponse{Success: false, Error: "too many join attempts"}
				msg, _ := proto.NewMessage(proto.MsgJoinResponse, resp)
				_ = c.send(msg)
				return true
			}
		}
		if w == nil || now.Sub(w.windowStart) >= standaloneJoinRateWindow {
			w = &standaloneJoinWindow{windowStart: now}
			s.joinAttempts[c.remoteHost] = w
		}
		w.attempts++
		if w.attempts > standaloneJoinMaxAttemptsIP {
			s.mu.Unlock()
			resp := &proto.JoinResponse{Success: false, Error: "too many join attempts"}
			msg, _ := proto.NewMessage(proto.MsgJoinResponse, resp)
			_ = c.send(msg)
			return true
		}
	}
	sess := s.byCode[code]
	var (
		rejectErr string
		share     *standaloneConn
		sessionID string
	)
	switch {
	case sess == nil || !sess.shareOnline || !sess.shareReady || sess.share == nil:
		rejectErr = "join failed"
		if !s.cfg.NoAuth && strings.ToUpper(code) != code {
			rejectErr = "协助码只含大写字母和数字，请用大写重试"
		}
	case s.cfg.CodeMaxAge > 0 && now.Sub(sess.createdAt) >= s.cfg.CodeMaxAge:
		rejectErr = "join failed"
	case sess.help != nil:
		if sess.help.remoteHost != "" && sess.help.remoteHost == c.remoteHost {
			rejectErr = proto.ErrJoinSessionBusySameAddr
		} else {
			rejectErr = "join failed"
		}
	default:
		if c.helpTag == "" {
			tag, err := standaloneRandHex(16)
			if err != nil {
				rejectErr = "join failed"
				break
			}
			c.helpTag = tag
		}
		sess.help = c
		s.byConnID[c.id] = sess
		c.role = "help"
		c.joinFailures = 0
		share = sess.share
		sessionID = sess.id
	}
	s.mu.Unlock()

	if rejectErr != "" {
		c.joinFailures++
		resp := &proto.JoinResponse{Success: false, Error: rejectErr}
		msg, _ := proto.NewMessage(proto.MsgJoinResponse, resp)
		_ = c.send(msg)
		return c.joinFailures >= standaloneMaxJoinFailures
	}

	joinResp := &proto.JoinResponse{
		Success:     true,
		SessionID:   sessionID,
		Code:        canonical,
		PeerVersion: share.version,
		PeerHost:    share.host,
	}
	msg, _ := proto.NewMessage(proto.MsgJoinResponse, joinResp)
	if !c.send(msg) {
		// 写 JoinResponse 失败时回滚 help 绑定，不向 share 发出虚假 SessionReady。
		s.mu.Lock()
		if sess.help == c {
			sess.help = nil
		}
		delete(s.byConnID, c.id)
		s.mu.Unlock()
		return true
	}

	ready := &proto.SessionReady{
		SessionID:   sessionID,
		PeerVersion: c.version,
		PeerHost:    c.host,
		HelpTag:     c.helpTag,
	}
	if req.ResumeProof.WellFormed() {
		ready.ResumeProof = req.ResumeProof
	}
	readyMsg, _ := proto.NewMessage(proto.MsgSessionReady, ready)
	_ = share.send(readyMsg)
	return false
}

func (s *standaloneRelay) findPeer(connID string) *standaloneConn {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.byConnID[connID]
	if sess == nil {
		return nil
	}
	if sess.share != nil && sess.share.id == connID {
		return sess.help
	}
	if sess.help != nil && sess.help.id == connID {
		return sess.share
	}
	return nil
}

func (s *standaloneRelay) onDisconnect(c *standaloneConn) {
	now := time.Now()
	s.mu.Lock()
	sess := s.byConnID[c.id]
	delete(s.byConnID, c.id)
	var (
		peerToNotify *standaloneConn
		peerMsg      string
	)
	if sess != nil {
		if sess.share == c {
			sess.share = nil
			sess.shareOnline = false
			sess.shareReady = false
			sess.expiresAt = now.Add(s.cfg.CodeTTL)
			if sess.help != nil {
				peerToNotify = sess.help
				peerMsg = "被协助端已断开连接"
				delete(s.byConnID, sess.help.id)
				sess.help = nil
			}
		} else if sess.help == c {
			sess.help = nil
			if sess.share != nil && sess.shareOnline {
				peerToNotify = sess.share
				peerMsg = "协助端已断开连接"
			}
		}
	}
	s.mu.Unlock()

	if peerToNotify != nil {
		peerToNotify.sendError(proto.ErrCodePeerDisconnected, peerMsg)
	}
}

func (c *standaloneConn) send(msg *proto.Message) bool {
	if c == nil || c.conn == nil {
		return false
	}
	data, err := json.Marshal(msg)
	if err != nil {
		log.Printf("standalone relay: marshal failed: %v", err)
		return false
	}
	data = append(data, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(standaloneWriteTimeout))
	if _, err := c.conn.Write(data); err != nil {
		_ = c.conn.Close()
		return false
	}
	return true
}

func (c *standaloneConn) sendError(code, message string) {
	msg, _ := proto.NewMessage(proto.MsgError, &proto.ErrorMessage{Code: code, Message: message})
	_ = c.send(msg)
}

func standaloneGenCode(length int) (string, error) {
	out := make([]byte, length)
	max := big.NewInt(int64(len(standaloneCodeCharset)))
	for i := range out {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		out[i] = standaloneCodeCharset[n.Int64()]
	}
	return string(out), nil
}

func standaloneNormalizeCode(code string) string {
	return strings.Map(func(r rune) rune {
		if r == '-' || r == ' ' || r == '_' {
			return -1
		}
		return r
	}, code)
}

func standaloneRandHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// standaloneSanitizePeer 按 rune 截断并清除控制字符及 Unicode BiDi 方向覆盖字符，
// 与 internal/relay/sanitize.go 保持同一口径。
func standaloneSanitizePeer(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	n := 0
	for _, r := range strings.TrimSpace(s) {
		if r < 0x20 || r == 0x7f || unicode.Is(unicode.Cf, r) {
			continue
		}
		b.WriteRune(r)
		n++
		if n >= standaloneMaxPeerRunes {
			break
		}
	}
	return b.String()
}
