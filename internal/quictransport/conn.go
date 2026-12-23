// Package quictransport 是 relay 控制连接的 QUIC（UDP）备用传输。
//
// 只在 TCP 不可达时兜底：例如 relay 所在 IP 被丢弃回程 TCP（SYN 到得了服务端，SYN-ACK
// 回不来），但 UDP 仍然通。应用层协议完全不变——一条 QUIC 连接只承载一条双向流，
// 包装成 net.Conn 后交给与 TCP 相同的读写代码，限流、黑名单、会话逻辑全部复用。
package quictransport

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/remote-assist/tool/internal/proto"
)

// ALPN 区分 relay 协议与同端口上可能存在的其他 QUIC 服务（如 HTTP/3）。
const ALPN = "rat-relay/1"

const (
	// keepAlivePeriod 取代 TCP keepalive：UDP 没有连接状态，NAT 映射一般 30s 左右就回收。
	keepAlivePeriod = 15 * time.Second
	// maxIdleTimeout 对端静默超过这么久视为断开。应用层另有 readIdleTimeout 兜底。
	maxIdleTimeout = 60 * time.Second
	// handshakeIdleTimeout 握手阶段的静默上限，挡住只发首包不完成握手的连接。
	handshakeIdleTimeout = 10 * time.Second
	// closeLinger 关闭时等对端收完已发数据的上限：先发 FIN，再关连接，避免拒绝原因
	// 之类的最后一条消息被连接关闭一起丢掉（TCP 的 close 会把缓冲区发完，QUIC 不会）。
	closeLinger = 2 * time.Second
	// clientCloseLinger 客户端同步等待的上限。客户端常在 Close 后立刻退出进程，异步
	// 关连接的 goroutine 会随进程消失、CONNECTION_CLOSE 发不出去，relay 只能等
	// maxIdleTimeout 才发现断开；所以客户端同步等一小段再同步关，代价是 Close 最多慢这么久。
	clientCloseLinger = 500 * time.Millisecond
)

// ServerConfig relay 侧的 QUIC 参数：每个连接只允许一条双向流，不允许单向流。
//
// 两端都关闭 PMTUD，固定用 quic-go 的初始包长（1280 字节 UDP 载荷）。quic-go 的 PMTUD 只把
// 包长往上探，路径 MTU 事后变小（Wi-Fi 漫游、换出口、隧道）时只有连接迁移才会重置；在那之前
// 满长度的数据包全被丢，而 ACK/PING 小包照样能过——QUIC 不判空闲超时，控制流却收不到心跳，
// relay 以 readIdleTimeout（deadline exceeded）踢掉连接。控制连接流量不大，放弃更大的包长换稳定。
func ServerConfig() *quic.Config {
	return &quic.Config{
		MaxIncomingStreams:      1,
		MaxIncomingUniStreams:   -1,
		KeepAlivePeriod:         keepAlivePeriod,
		MaxIdleTimeout:          maxIdleTimeout,
		HandshakeIdleTimeout:    handshakeIdleTimeout,
		DisablePathMTUDiscovery: true,
		// EnableDatagrams 打开 RFC 9221 QUIC 数据报（relay 2.0 / 工具协议 v3 的桌面流数据报
		// 通道）。这是传输参数协商：旧对端不开则双方都看到 SupportsDatagrams.Remote=false，
		// 不声明、不使用，行为与没有这一项一致。
		EnableDatagrams: true,
	}
}

// ClientConfig 客户端侧的 QUIC 参数：不接受对端开流，流只由客户端打开。
func ClientConfig() *quic.Config {
	return &quic.Config{
		MaxIncomingStreams:      -1,
		MaxIncomingUniStreams:   -1,
		KeepAlivePeriod:         keepAlivePeriod,
		MaxIdleTimeout:          maxIdleTimeout,
		HandshakeIdleTimeout:    handshakeIdleTimeout,
		DisablePathMTUDiscovery: true, // 见 ServerConfig 注释
		EnableDatagrams:         true, // 见 ServerConfig 注释
	}
}

// TLSConfig 在 TCP 用的 tls.Config 基础上设置 ALPN。证书、TOFU 钉扎回调原样沿用，
// 所以同一台 relay 走 TCP 还是 QUIC 看到的是同一个指纹。QUIC 本身强制 TLS 1.3。
func TLSConfig(base *tls.Config) *tls.Config {
	var c *tls.Config
	if base != nil {
		c = base.Clone()
	} else {
		c = &tls.Config{}
	}
	c.NextProtos = []string{ALPN}
	if c.MinVersion < tls.VersionTLS13 {
		c.MinVersion = tls.VersionTLS13
	}
	return c
}

// UDPBufferSize QUIC 底层 UDP socket 的目标收发缓冲区大小（4 MiB）。
// 4K60 关键帧突发可达数百个 UDP 分片，OS 默认 64~208 KiB 缓冲极易静默溢丢包导致马赛克。
const UDPBufferSize = 4 << 20

// TuneUDPConn 尽力将 UDP socket 的读写缓冲区调大至 UDPBufferSize；受限容器/低 rmem_max
// 环境下失败时静默忽略，由操作系统保留可用上限，不阻断建连。
func TuneUDPConn(pc *net.UDPConn) {
	if pc == nil {
		return
	}
	_ = pc.SetReadBuffer(UDPBufferSize)
	_ = pc.SetWriteBuffer(UDPBufferSize)
}

// DialClient 使用自定义 4MiB 缓冲 UDP socket 拨号建立 QUIC 控制+数据报连接并打开首条双向流。
// 遵循 quic.DialAddr 语义：DNS 解析受 ctx 控制，且当 tlsCfg.ServerName 为空、目标为域名时
// 自动回填 ServerName，保障 --ca / 系统 CA 校验正常握手。返回连接在 Close/Abort 时自动清理
// 底层 Transport 与 UDPConn，无资源泄漏。
func DialClient(ctx context.Context, addr string, tlsCfg *tls.Config) (*Conn, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	port, err := net.DefaultResolver.LookupPort(ctx, "udp", portStr)
	if err != nil {
		return nil, err
	}
	var udpAddr *net.UDPAddr
	if ip := net.ParseIP(host); ip != nil {
		udpAddr = &net.UDPAddr{IP: ip, Port: port}
	} else {
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, &net.DNSError{Err: "no such host", Name: host}
		}
		picked := ips[0]
		for _, cand := range ips {
			if cand.IP.To4() != nil {
				picked = cand
				break
			}
		}
		udpAddr = &net.UDPAddr{IP: picked.IP, Port: port, Zone: picked.Zone}
	}
	network := "udp6"
	if udpAddr.IP.To4() != nil {
		network = "udp4"
	}
	pc, err := net.ListenUDP(network, &net.UDPAddr{Port: 0})
	if err != nil {
		return nil, err
	}
	TuneUDPConn(pc)
	tr := &quic.Transport{Conn: pc}
	cleanup := func() {
		_ = tr.Close()
		_ = pc.Close()
	}
	tcfg := TLSConfig(tlsCfg)
	if tcfg.ServerName == "" && net.ParseIP(host) == nil {
		tcfg.ServerName = host
	}
	qc, err := tr.Dial(ctx, udpAddr, tcfg, ClientConfig())
	if err != nil {
		cleanup()
		return nil, err
	}
	stream, err := qc.OpenStreamSync(ctx)
	if err != nil {
		_ = qc.CloseWithError(0, "")
		cleanup()
		if IsBlockedClose(err) {
			return nil, proto.ErrBlocked
		}
		return nil, err
	}
	return &Conn{conn: qc, stream: stream, syncClose: true, client: true, onClose: cleanup}, nil
}

// Conn 把一条 QUIC 双向流包装成 net.Conn。
type Conn struct {
	conn   *quic.Conn
	stream *quic.Stream
	// writeMu 串行化 Write 与 Close 里的 stream.Close：quic-go 约定二者不得并发，
	// 而 relay 写失败时、读循环退出时都会在别的 goroutine 里 Close。
	writeMu   sync.Mutex
	closeOnce sync.Once
	// syncClose 客户端侧：Close 同步等对端、同步发出 CONNECTION_CLOSE（见 clientCloseLinger）。
	syncClose bool
	// client 客户端侧：relay 以封禁原因关闭连接时，Read/Write 返回 proto.ErrBlocked。
	// relay 侧不做这层映射：客户端关连接时填什么原因都不该改变 relay 的处理。
	client bool
	// onClose 可选的底层传输/socket 清理回调，在 conn 关闭完成后最多执行一次。
	onClose func()
}

var _ net.Conn = (*Conn)(nil)

// DatagramConn 是 RFC 9221 QUIC 数据报的收发接口。只有 quictransport.Conn（且对端也开了
// 数据报）才实现它；TCP 连接、TLS over TCP 不实现，调用方据此判断"这条连接能不能发数据报"。
type DatagramConn interface {
	// SupportsDatagram 报告本连接与对端都打开了 QUIC 数据报扩展。
	SupportsDatagram() bool
	// SendDatagram 发一条不可靠数据报；载荷超过当前路径上限时返回 *quic.DatagramTooLargeError，
	// 发送队列满时直接丢弃并返回 nil（不可靠语义，不阻塞调用方）。
	SendDatagram(p []byte) error
	// ReceiveDatagram 阻塞等下一条数据报；ctx 取消或连接关闭时返回错误。
	ReceiveDatagram(ctx context.Context) ([]byte, error)
}

// NewConn 包装 relay 侧的连接与其上唯一的一条流。Close 会同时关闭两者，关连接异步完成。
func NewConn(conn *quic.Conn, stream *quic.Stream) *Conn {
	return &Conn{conn: conn, stream: stream}
}

// NewClientConn 同 NewConn，但 Close 同步完成，进程随后退出也能让 relay 立刻感知断开。
func NewClientConn(conn *quic.Conn, stream *quic.Stream) *Conn {
	return &Conn{conn: conn, stream: stream, syncClose: true, client: true}
}

// IsBlockedClose 报告 err 是否是 relay 因封禁关闭了 QUIC 连接：对端发来的应用层关闭，
// 原因恰为 proto.BlockedMessage。旧 relay 关连接不带原因，不会被认成封禁。
func IsBlockedClose(err error) bool {
	var ae *quic.ApplicationError
	return errors.As(err, &ae) && ae.Remote && ae.ErrorMessage == proto.BlockedMessage
}

func (c *Conn) mapErr(err error) error {
	if err != nil && c.client && IsBlockedClose(err) {
		return proto.ErrBlocked
	}
	return err
}

func (c *Conn) Read(p []byte) (int, error) {
	n, err := c.stream.Read(p)
	return n, c.mapErr(err)
}

func (c *Conn) Write(p []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	n, err := c.stream.Write(p)
	return n, c.mapErr(err)
}

// Close 按 net.Conn 语义立即唤醒阻塞中的 Read 与 Write，同时尽量把已写出的数据送达：
// 停止接收、发 FIN，等对端收完（或 linger 到期）后再关连接。
func (c *Conn) Close() error {
	c.closeOnce.Do(func() {
		c.stream.CancelRead(0)
		// 让卡在流控上的 Write 立刻返回，否则下面拿 writeMu 会一直等它。只影响 Write
		// 调用的返回，已进发送队列的数据照常发出。
		_ = c.stream.SetWriteDeadline(time.Now())
		c.writeMu.Lock()
		_ = c.stream.Close()
		c.writeMu.Unlock()
		if c.syncClose {
			c.closeConnAfter(clientCloseLinger)
			return
		}
		go c.closeConnAfter(closeLinger)
	})
	return nil
}

func (c *Conn) closeConnAfter(linger time.Duration) {
	select {
	case <-c.conn.Context().Done():
	case <-time.After(linger):
	}
	_ = c.conn.CloseWithError(0, "")
	if c.onClose != nil {
		c.onClose()
	}
}

// Abort 立即关闭连接，不发 FIN、不等对端。用于竞速中输掉的那一路：它从没被使用过，
// 走 Close 反而会让 relay 收到一条只带 FIN 的流、白白进一次连接处理。
func (c *Conn) Abort() {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() {
		_ = c.conn.CloseWithError(0, "")
		if c.onClose != nil {
			c.onClose()
		}
	})
}

func (c *Conn) LocalAddr() net.Addr                { return c.conn.LocalAddr() }
func (c *Conn) RemoteAddr() net.Addr               { return c.conn.RemoteAddr() }
func (c *Conn) SetDeadline(t time.Time) error      { return c.stream.SetDeadline(t) }
func (c *Conn) SetReadDeadline(t time.Time) error  { return c.stream.SetReadDeadline(t) }
func (c *Conn) SetWriteDeadline(t time.Time) error { return c.stream.SetWriteDeadline(t) }

// SupportsDatagram 报告两端都打开了 RFC 9221 数据报扩展（本端 EnableDatagrams + 对端传输参数）。
func (c *Conn) SupportsDatagram() bool {
	st := c.conn.ConnectionState()
	return st.SupportsDatagrams.Local && st.SupportsDatagrams.Remote
}

// SendDatagram 发一条 QUIC 数据报（不可靠；过大的载荷返回 *quic.DatagramTooLargeError）。
func (c *Conn) SendDatagram(p []byte) error { return c.conn.SendDatagram(p) }

// ReceiveDatagram 等下一条 QUIC 数据报；ctx 取消或连接关闭时返回错误。
func (c *Conn) ReceiveDatagram(ctx context.Context) ([]byte, error) {
	return c.conn.ReceiveDatagram(ctx)
}

// ConnectionState 返回这条 QUIC 连接的 TLS 状态，与 *tls.Conn 的同名方法一致：调用方不分传输就能取对端证书。
func (c *Conn) ConnectionState() tls.ConnectionState { return c.conn.ConnectionState().TLS }
