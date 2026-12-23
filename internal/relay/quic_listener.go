package relay

import (
	"context"
	"crypto/tls"
	"errors"
	"log"
	"net"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/quictransport"
)

// quicStreamAcceptTimeout 握手完成后等客户端开流的上限。正常客户端连上立刻发
// register/join，开流就在那一刻；握手完却迟迟不开流的连接直接关掉。
var quicStreamAcceptTimeout = 10 * time.Second

// quicListener 是 QUIC 监听器与它独占的 UDP socket。自建 Transport 才能开源地址校验，
// 代价是关 Listener 不会顺带关 Transport，而 Transport 也不关调用方传入的 socket，
// 所以三者一起关，否则端口会一直被占着。
type quicListener struct {
	*quic.Listener
	tr *quic.Transport
	pc net.PacketConn
}

func (l *quicListener) Close() {
	_ = l.Listener.Close()
	_ = l.tr.Close()
	_ = l.pc.Close()
}

// listenQUIC 在 QUICListenAddr 上监听 QUIC。QUIC 强制 TLS，所以没有证书时直接报错，
// 而不是悄悄只开 TCP——显式配置了却没生效，现场只会表现成「UDP 连不上」。
func (s *Server) listenQUIC(tlsConfig *tls.Config) (*quicListener, error) {
	if tlsConfig == nil {
		return nil, errors.New("--quic-listen requires TLS (--cert/--key)")
	}
	udpAddr, err := net.ResolveUDPAddr("udp", s.config.QUICListenAddr)
	if err != nil {
		return nil, err
	}
	pc, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		return nil, err
	}
	quictransport.TuneUDPConn(pc)
	tr := &quic.Transport{
		Conn: pc,
		// 一律先做源地址校验（Retry）：未经校验的 UDP 首包就能让 relay 做一次握手签名，
		// 伪造源地址可以白嫖这份算力；多一个 RTT 对兜底通道无所谓。校验过后才按真实
		// 源 IP 占连接名额，per-IP 限流才有意义。
		VerifySourceAddress: func(net.Addr) bool { return true },
	}
	ln, err := tr.Listen(quictransport.TLSConfig(tlsConfig), quictransport.ServerConfig())
	if err != nil {
		_ = tr.Close()
		_ = pc.Close()
		return nil, err
	}
	return &quicListener{Listener: ln, tr: tr, pc: pc}, nil
}

// serveQUIC 是 QUIC 的 Accept 循环。
func (s *Server) serveQUIC(ctx context.Context, ln *quicListener) {
	for {
		qc, err := ln.Accept(ctx)
		if err != nil {
			// quic-go 的 Accept 一旦出错就是终态（监听或底层 socket 已关），继续循环只会
			// 拿到同一个错误空转，所以除关停外记一行就退出。
			if ctx.Err() == nil {
				log.Printf("QUIC accept stopped: %v", err)
			}
			return
		}
		// Add 在 serveQUIC（父协程）里做；Serve 收尾先等本循环退出再排空 connWG，
		// 这里的 Add 不会与排空的 Wait 并发。
		s.connWG.Add(1)
		go func() {
			defer s.connWG.Done()
			s.acceptQUICConn(ctx, qc)
		}()
	}
}

// acceptQUICConn 先查黑名单、按源 IP 占连接名额，再等客户端开流——不能等开流后再占：
// 握手完成而不开流的连接同样占着 goroutine 和连接状态，否则单个 IP 能开任意多条，挤满
// quic-go 有限的 Accept 队列，挡住正常客户端。之后与 TCP 一样进 serveConn。
//
// 黑名单查在握手之后：quic-go 的 Accept 只交出握完手的连接，查不到更早。源地址已经过
// Retry 校验，被封 IP 至多换来一次握手开销。关闭原因带上「访问受限」：老客户端直接打印
// 错误也能看到，新客户端据此识别为被封。
func (s *Server) acceptQUICConn(ctx context.Context, qc *quic.Conn) {
	clientIP := qc.RemoteAddr().String()
	if s.blocklist != nil {
		if bh, _, err := net.SplitHostPort(clientIP); err == nil && !s.blocklist.CheckAccept(bh) {
			// 先记再关：客户端一看到关闭就可能去读计数（测试就是这样），先关的话可能读到 0。
			s.recordBlocked(bh)
			_ = qc.CloseWithError(0, proto.BlockedMessage)
			return
		}
	}
	host, ok := s.admitConn(clientIP)
	if !ok {
		_ = qc.CloseWithError(0, "too many connections")
		return
	}
	defer s.releaseConnSlot(host)

	sctx, cancel := context.WithTimeout(ctx, quicStreamAcceptTimeout)
	stream, err := qc.AcceptStream(sctx)
	cancel()
	if err != nil {
		_ = qc.CloseWithError(0, "no stream")
		return
	}
	s.serveConn(quictransport.NewConn(qc, stream), clientIP, host)
}
