package p2p

import (
	"bytes"
	"compress/flate"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/remote-assist/tool/internal/proto"
)

const (
	// Packet types
	pktTypeData      = 0x01
	pktTypeAck       = 0x02
	pktTypeKeepalive = 0x03
	// pktTypeDatagram 不可靠数据报（桌面流分片）：[type(1)][payload...]，不进 seq/ACK/
	// 重传/乱序缓冲，收到即投递、丢了不补。旧版 recvLoop 对未知类型只在 switch 里落空（且
	// 本类包远大于 5 字节，不会撞上 n<5 的丢弃），天然兼容。
	pktTypeDatagram = 0x05
	// pktTypeClose 主动关闭通知：一端 Close 时发给对端，对端据此立刻关隧道，
	// 不必干等 peerTimeout（60s，按 30s 读超时轮询，实际 60–90s）才发现。
	//
	// 向后兼容：旧版 recvLoop 对不认识的类型只在 switch 里落空——包够 5 字节就照常刷新
	// lastRecvTime，等同一个保活包，不会出错；新版收到旧版的关闭则仍靠 peerTimeout。
	//
	// 没有认证，与数据/ACK 包同级：能伪造它的人（须冒用对端的 IP:端口，或在 UDP 中继
	// 模式下是会话成员地址）同样能注入数据包搅乱序号，后果也一样——P2P 断开、工具流量
	// 回落中转，会话本身不受影响。
	pktTypeClose = 0x04
	// closeNotifyCopies 关闭通知连发的份数。UDP 不保证送达、关闭后也不再重传，
	// 多发两份把「对端还得等 60s」的概率压到很低。
	closeNotifyCopies = 3

	maxPacketSize     = 1400
	keepaliveInterval = 10 * time.Second

	// Reliable transport constants
	retransmitBase = 200 * time.Millisecond // Initial retransmit timeout
	maxRetries     = 5                      // (保留)旧的单包最大重试数；重传不再因此拆隧道
	maxRTO         = 2 * time.Second        // 重传退避封顶，避免 rto 无限增长
	recvChanSize   = 1024                   // In-order delivery channel buffer（增大，缓解投递背压导致的停发 ACK）
	maxRecvBuf     = 1024                   // Max out-of-order buffered packets（≥ maxSendSpan，避免乱序溢出被丢弃）
	maxInflight    = 256                    // 发送窗口上限：在途未 ACK 包数。Write 窗口满时阻塞等 ACK，
	// 取代原先一次性 burst 整个 buffer（512KB→~370 包）压垮链路 + 撑爆对端乱序缓冲的行为
	maxSendSpan = 256 // 发送窗口跨度上限（seq - sendBase）：单包丢失且后续包都被 ACK 时
	// len(sendWin) 仅剩 1，必须同时限制窗口跨度 ≤ 256，兼容含早期 maxRecvBuf=256 版本在内的所有对端，防止溢出死锁
	retransmitInterval = 50 * time.Millisecond // How often to check for retransmits
	peerTimeout        = 60 * time.Second      // Close tunnel if no packet from peer for this long
	readDeadline       = 30 * time.Second      // UDP read deadline (shorter than peerTimeout for responsive detection)

	// 压缩相关
	compressThreshold         = 128  // 小于此大小不压缩
	compressFlag              = 0x01 // payload 首字节标记：已压缩
	rawFlag                   = 0x00 // payload 首字节标记：未压缩
	incompressibleStreakLimit = 4    // 连续 4 个大包压缩收益 <5% 后跳过后续 DEFLATE（AEAD 密文/视频帧热路径）
	incompressibleSkipPackets = 64   // 每次跳过 64 个大包后再抽样复探 1 包
)

var (
	flateWriterPool = sync.Pool{
		New: func() interface{} {
			w, _ := flate.NewWriter(nil, flate.BestSpeed)
			return w
		},
	}
	bufPool = sync.Pool{
		New: func() interface{} {
			return new(bytes.Buffer)
		},
	}
)

// decompressData 根据首字节标记决定是否解压
func decompressData(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("empty payload")
	}
	if data[0] == rawFlag {
		out := make([]byte, len(data)-1)
		copy(out, data[1:])
		return out, nil
	}
	if data[0] == compressFlag {
		r := flate.NewReader(bytes.NewReader(data[1:]))
		defer r.Close()
		const maxPlainPayload = maxPacketSize - 6
		var buf bytes.Buffer
		// 限制解压上限防 DEFLATE 压缩炸弹 OOM：正常发送方单包明文不超过 maxPacketSize-6。
		n, err := io.Copy(&buf, io.LimitReader(r, maxPlainPayload+1))
		if err != nil {
			return nil, fmt.Errorf("decompress: %w", err)
		}
		if n > maxPlainPayload {
			return nil, fmt.Errorf("decompress: payload exceeds max size (%d)", maxPlainPayload)
		}
		return buf.Bytes(), nil
	}
	return nil, fmt.Errorf("unknown compression flag: 0x%02x", data[0])
}

// pendingPacket tracks an unacknowledged sent packet
type pendingPacket struct {
	data    []byte    // full packet bytes (header + payload)
	sentAt  time.Time // when last sent (for retransmit timing)
	retries int       // number of retransmit attempts
}

// UDPTunnel represents a reliable UDP tunnel with ordered delivery
type UDPTunnel struct {
	conn       *net.UDPConn
	remoteAddr *net.UDPAddr

	// Relay mode: if non-nil, prepend this header to all outbound packets
	relayHeader []byte

	// Send state
	sendMutex            sync.Mutex                // protects Write (chunking + seq assignment + adaptive compression)
	nextSendSeq          uint32                    // next sequence number to assign
	incompressibleStreak int                       // 连续大包压缩收益 <5% 的次数（保持 >= limit 确保复探仅 1 包）
	rawSkipRemain        int                       // 跳过 DEFLATE 直通的剩余大包数
	sendWin              map[uint32]*pendingPacket // unacked packets awaiting ACK
	sendBase             uint32                    // oldest unacked sequence number (protected by sendWinMu)
	sendNext             uint32                    // next sequence number to be assigned (protected by sendWinMu)
	sendWinMu            sync.Mutex                // protects sendWin / sendBase / sendNext / sendClosed
	sendCond             *sync.Cond                // 基于 sendWinMu：ACK 腾出窗口空间时唤醒被流控阻塞的 Write
	sendClosed           bool                      // Close 时置位 + Broadcast，令流控中的 Write 返回 EOF

	// Receive state
	nextRecvSeq uint32               // next expected sequence number
	recvBuf     map[uint32][]byte    // out-of-order packet buffer
	readyBuf    [recvChanSize][]byte // fixed ring buffer for in-order delivery (zero-alloc O(1))
	readyHead   int                  // ring head index
	readyCount  int                  // current queued items in readyBuf
	recvClosed  bool                 // Close 时置位并广播 recvCond，唤醒阻塞在 Read 的调用方
	recvMu      sync.Mutex           // protects nextRecvSeq, recvBuf, readyBuf/Head/Count, recvClosed
	recvCond    *sync.Cond           // 基于 recvMu：有按序数据或关闭时唤醒 Read
	// dgramCh 不可靠数据报的投递队列（不保序、可丢）；读端是 ReceiveDatagram。
	dgramCh chan []byte

	// Peer liveness detection (monotonic nanos since tunnelEpoch, lock-free atomic)
	lastRecvNano atomic.Int64

	// Partial read buffer (when payload > caller's Read buffer)
	partialData []byte
	partialOff  int

	closed     bool
	closeMutex sync.Mutex
	stopCh     chan struct{}
}

var tunnelEpoch = time.Now()

func tunnelMonoNow() int64 {
	return int64(time.Since(tunnelEpoch))
}

func tunnelMonoSince(ns int64) time.Duration {
	return time.Duration(tunnelMonoNow() - ns)
}

// NewUDPTunnel creates a new reliable UDP tunnel
func NewUDPTunnel(conn *net.UDPConn, remoteAddr *net.UDPAddr) *UDPTunnel {
	t := &UDPTunnel{
		conn:       conn,
		remoteAddr: remoteAddr,
		sendWin:    make(map[uint32]*pendingPacket),
		recvBuf:    make(map[uint32][]byte),
		dgramCh:    make(chan []byte, 256),
		stopCh:     make(chan struct{}),
	}
	tuneUDPBuffer(conn)
	t.lastRecvNano.Store(tunnelMonoNow())
	t.sendCond = sync.NewCond(&t.sendWinMu)
	t.recvCond = sync.NewCond(&t.recvMu)
	go t.recvLoop()
	go t.retransmitLoop()
	go t.keepaliveLoop()
	return t
}

// NewUDPRelayTunnel creates a tunnel that routes through a UDP relay server
func NewUDPRelayTunnel(conn *net.UDPConn, relayAddr *net.UDPAddr, sessionID string) *UDPTunnel {
	t := &UDPTunnel{
		conn:        conn,
		remoteAddr:  relayAddr,
		relayHeader: makeRelayHeader(sessionID),
		sendWin:     make(map[uint32]*pendingPacket),
		recvBuf:     make(map[uint32][]byte),
		dgramCh:     make(chan []byte, 256),
		stopCh:      make(chan struct{}),
	}
	tuneUDPBuffer(conn)
	t.lastRecvNano.Store(tunnelMonoNow())
	t.sendCond = sync.NewCond(&t.sendWinMu)
	t.recvCond = sync.NewCond(&t.recvMu)
	go t.recvLoop()
	go t.retransmitLoop()
	go t.keepaliveLoop()
	return t
}

// Path 隧道实际走的路：proto.P2PPathDirect 或 proto.P2PPathUDPRelay。
func (t *UDPTunnel) Path() string {
	if t.relayHeader != nil {
		return proto.P2PPathUDPRelay
	}
	return proto.P2PPathDirect
}

// Describe 给用户看的连接方式：「P2P 直连」或「UDP 中继（经 relay 地址）」。UDP 中继的流量
// 仍经服务器，不能说成直连——否则看到中转流量时会误以为 P2P 又回落了。
func (t *UDPTunnel) Describe() string {
	if t.relayHeader != nil {
		return "UDP 中继（经 " + t.remoteAddr.String() + "）"
	}
	return "P2P 直连"
}

// sendPacket sends a packet, adding relay header if in relay mode
func (t *UDPTunnel) sendPacket(pkt []byte) error {
	if t.relayHeader != nil {
		wrapped := make([]byte, len(t.relayHeader)+len(pkt))
		copy(wrapped, t.relayHeader)
		copy(wrapped[len(t.relayHeader):], pkt)
		_, err := t.conn.WriteToUDP(wrapped, t.remoteAddr)
		return err
	}
	_, err := t.conn.WriteToUDP(pkt, t.remoteAddr)
	return err
}

// Read reads in-order data from the tunnel
func (t *UDPTunnel) Read(b []byte) (int, error) {
	// Return partial data from previous oversized read
	if t.partialOff > 0 {
		n := copy(b, t.partialData[:t.partialOff])
		if n < t.partialOff {
			copy(t.partialData, t.partialData[n:t.partialOff])
		}
		t.partialOff -= n
		return n, nil
	}

	t.recvMu.Lock()
	for t.readyCount == 0 && !t.recvClosed {
		t.recvCond.Wait()
	}
	if t.readyCount == 0 && t.recvClosed {
		t.recvMu.Unlock()
		return 0, io.EOF
	}
	data := t.readyBuf[t.readyHead]
	t.readyBuf[t.readyHead] = nil
	t.readyHead = (t.readyHead + 1) % recvChanSize
	t.readyCount--
	// 腾出空位后顺手将 recvBuf 中已连续就绪的乱序包推进 readyBuf，避免额外等待。
	t.promoteBufferedLocked()
	t.recvMu.Unlock()

	n := copy(b, data)
	if n < len(data) {
		// Buffer remainder for next Read call without truncating oversized payloads.
		rem := data[n:]
		if cap(t.partialData) < len(rem) {
			sz := 64 * 1024
			if len(rem) > sz {
				sz = len(rem)
			}
			t.partialData = make([]byte, sz)
		} else {
			t.partialData = t.partialData[:cap(t.partialData)]
		}
		t.partialOff = copy(t.partialData, rem)
	}
	return n, nil
}

// pushReadyLocked 将按序包压入固定环形队列。调用方须持有 recvMu 且确保 readyCount < recvChanSize。
func (t *UDPTunnel) pushReadyLocked(data []byte) {
	tail := (t.readyHead + t.readyCount) % recvChanSize
	t.readyBuf[tail] = data
	t.readyCount++
}

// promoteBufferedLocked 将 recvBuf 中紧接 nextRecvSeq 的连续包搬入环形队列（不超过 recvChanSize）。
// 调用方须持有 recvMu。
func (t *UDPTunnel) promoteBufferedLocked() {
	for t.readyCount < recvChanSize {
		buffered, ok := t.recvBuf[t.nextRecvSeq]
		if !ok {
			return
		}
		t.pushReadyLocked(buffered)
		delete(t.recvBuf, t.nextRecvSeq)
		t.nextRecvSeq++
	}
}

// buildDataPacket 构造完整 DATA 包 [type(1)][seq(4)][flag(1)][payload]，由 sendMutex 保护。
// 对高熵密文/视频帧自动跳过无意义的 DEFLATE 压缩并零拷贝直通，100% 兼容既有线格式。
func (t *UDPTunnel) buildDataPacket(seq uint32, src []byte) []byte {
	makeRaw := func() []byte {
		pkt := make([]byte, 6+len(src))
		pkt[0] = pktTypeData
		binary.BigEndian.PutUint32(pkt[1:5], seq)
		pkt[5] = rawFlag
		copy(pkt[6:], src)
		return pkt
	}
	// 小包不参与自适应计数，避免高频小输入包快速耗尽跳过窗口。
	if len(src) < compressThreshold {
		return makeRaw()
	}
	if t.rawSkipRemain > 0 {
		t.rawSkipRemain--
		return makeRaw()
	}

	buf := bufPool.Get().(*bytes.Buffer)
	buf.Reset()
	w := flateWriterPool.Get().(*flate.Writer)
	w.Reset(buf)
	_, wErr := w.Write(src)
	cErr := w.Close()
	flateWriterPool.Put(w)

	if wErr != nil || cErr != nil {
		bufPool.Put(buf)
		return makeRaw()
	}
	compLen := buf.Len()
	// 收益阈值（95%）与发送阈值（<100%）分离：触发跳过后不清零 streak，保证满 64 包后仅复探 1 包。
	if compLen*100 >= len(src)*95 {
		if t.incompressibleStreak < incompressibleStreakLimit {
			t.incompressibleStreak++
		}
		if t.incompressibleStreak >= incompressibleStreakLimit {
			t.rawSkipRemain = incompressibleSkipPackets
		}
	} else {
		t.incompressibleStreak = 0
	}
	if compLen >= len(src) {
		bufPool.Put(buf)
		return makeRaw()
	}
	pkt := make([]byte, 6+compLen)
	pkt[0] = pktTypeData
	binary.BigEndian.PutUint32(pkt[1:5], seq)
	pkt[5] = compressFlag
	copy(pkt[6:], buf.Bytes())
	bufPool.Put(buf)
	return pkt
}

// Write writes data to the tunnel with reliable delivery
func (t *UDPTunnel) Write(b []byte) (int, error) {
	t.closeMutex.Lock()
	if t.closed {
		t.closeMutex.Unlock()
		return 0, io.EOF
	}
	t.closeMutex.Unlock()

	t.sendMutex.Lock()
	defer t.sendMutex.Unlock()

	totalWritten := 0
	for totalWritten < len(b) {
		// 预留 1 字节给压缩标记
		chunkSize := len(b) - totalWritten
		if chunkSize > maxPacketSize-6 {
			chunkSize = maxPacketSize - 6
		}

		seq := t.nextSendSeq
		pkt := t.buildDataPacket(seq, b[totalWritten:totalWritten+chunkSize])

		// 发送窗口流控：同时限制在途未 ACK 包数与窗口跨度（seq - sendBase），
		// 避免单包丢失后后续包持续被 ACK 导致发送端越过对端 maxRecvBuf（1024）而引发乱序丢包死锁。
		t.sendWinMu.Lock()
		for (len(t.sendWin) >= maxInflight || uint32(seq-t.sendBase) >= maxSendSpan) && !t.sendClosed {
			t.sendCond.Wait()
		}
		if t.sendClosed {
			t.sendWinMu.Unlock()
			return totalWritten, io.EOF
		}
		t.nextSendSeq++
		// Track for retransmission
		t.sendWin[seq] = &pendingPacket{
			data:   pkt,
			sentAt: time.Now(),
		}
		t.sendNext = seq + 1
		t.sendWinMu.Unlock()

		// Send packet
		if err := t.sendPacket(pkt); err != nil {
			return totalWritten, err
		}

		totalWritten += chunkSize
	}

	return totalWritten, nil
}

// SendDatagram 发一条不可靠数据报（桌面流分片走这条）：不做压缩/重传/流控，单个数据报
// 必须自己塞进一个 UDP 包。长度超限返回错误（调用方回退可靠流）；隧道已关返回 io.EOF。
func (t *UDPTunnel) SendDatagram(p []byte) error {
	if len(p) == 0 {
		return errors.New("p2p: empty datagram")
	}
	if len(t.relayHeader)+1+len(p) > maxPacketSize {
		return fmt.Errorf("p2p: datagram too large: %d", len(p))
	}
	t.closeMutex.Lock()
	closed := t.closed
	t.closeMutex.Unlock()
	if closed {
		return io.EOF
	}
	pkt := make([]byte, 1+len(p))
	pkt[0] = pktTypeDatagram
	copy(pkt[1:], p)
	return t.sendPacket(pkt)
}

// ReceiveDatagram 阻塞等下一条不可靠数据报；ctx 取消或隧道关闭时返回错误。
func (t *UDPTunnel) ReceiveDatagram(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-t.stopCh:
		return nil, io.EOF
	case b := <-t.dgramCh:
		return b, nil
	}
}

// deliverDatagram 把收到的数据报投进 dgramCh。消费端跟不上时丢最旧一条保最新（数据报本来
// 可丢，上层有 FEC 与关键帧自愈），绝不阻塞 recvLoop —— 否则会拖住可靠流的 ACK/重传。
func (t *UDPTunnel) deliverDatagram(b []byte) {
	select {
	case t.dgramCh <- b:
	default:
		select {
		case <-t.dgramCh:
		default:
		}
		select {
		case t.dgramCh <- b:
		default:
		}
	}
}

// Close 关闭隧道，并通知对端（见 pktTypeClose）。
func (t *UDPTunnel) Close() error {
	return t.close(true)
}

// Closed 报告隧道是否已关闭（本端关闭、对端通知关闭或判定对端超时）。
func (t *UDPTunnel) Closed() bool {
	t.closeMutex.Lock()
	defer t.closeMutex.Unlock()
	return t.closed
}

// close notify=false 用于「对端已经通知过我们关闭」：再回一份通知没有意义。
// peerTimeout 判死时仍要通知——那往往是单向不通，对端也许还收得到。
func (t *UDPTunnel) close(notify bool) error {
	t.closeMutex.Lock()
	defer t.closeMutex.Unlock()

	if t.closed {
		return nil
	}
	t.closed = true
	if notify {
		var pkt [5]byte
		pkt[0] = pktTypeClose
		for i := 0; i < closeNotifyCopies; i++ {
			if err := t.sendPacket(pkt[:]); err != nil {
				break // socket 已坏，再发也是白发
			}
		}
	}
	close(t.stopCh)
	// 唤醒可能阻塞在发送窗口流控里的 Write 与阻塞在 Read 的调用方，令其返回 EOF
	t.sendWinMu.Lock()
	t.sendClosed = true
	t.sendCond.Broadcast()
	t.sendWinMu.Unlock()
	t.recvMu.Lock()
	t.recvClosed = true
	t.recvCond.Broadcast()
	t.recvMu.Unlock()
	return t.conn.Close()
}

// RemoteAddr returns the remote address
func (t *UDPTunnel) RemoteAddr() string {
	return t.remoteAddr.String()
}

// recvLoop reads UDP packets and handles ACKs, reordering, and in-order delivery
func (t *UDPTunnel) recvLoop() {
	buf := make([]byte, maxPacketSize)
	for {
		select {
		case <-t.stopCh:
			return
		default:
		}

		t.conn.SetReadDeadline(time.Now().Add(readDeadline))
		n, addr, err := t.conn.ReadFromUDP(buf)
		if err != nil {
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				// Check if peer is still alive (keepalive arrives every 10s)
				if tunnelMonoSince(t.lastRecvNano.Load()) > peerTimeout {
					log.Printf("P2P: no packet from peer for %v, closing tunnel", peerTimeout)
					t.Close()
					return
				}
				continue
			}
			// Fatal error - close tunnel
			t.Close()
			return
		}

		// Ignore packets from wrong peer (avoid per-packet addr.String() allocations on 60fps hot path)
		if addr.Port != t.remoteAddr.Port || addr.Zone != t.remoteAddr.Zone || !addr.IP.Equal(t.remoteAddr.IP) {
			continue
		}

		if n < 1 {
			continue
		}
		pktType := buf[0]
		if pktType == pktTypeDatagram {
			// 不可靠数据报：无锁刷新单调活性后直接投递，不进 seq/ACK/乱序缓冲。
			t.lastRecvNano.Store(tunnelMonoNow())
			if n > 1 {
				b := make([]byte, n-1)
				copy(b, buf[1:n])
				t.deliverDatagram(b)
			}
			continue
		}
		if n < 5 {
			continue
		}

		// Peer is alive - update liveness tracker
		t.lastRecvNano.Store(tunnelMonoNow())

		seq := binary.BigEndian.Uint32(buf[1:5])

		switch pktType {
		case pktTypeKeepalive:
			// ignore

		case pktTypeClose:
			log.Printf("P2P: peer closed the tunnel")
			t.close(false)
			return

		case pktTypeAck:
			// Remove from send window - packet was received by peer
			t.sendWinMu.Lock()
			if _, ok := t.sendWin[seq]; ok {
				delete(t.sendWin, seq)
				for t.sendBase != t.sendNext {
					if _, pending := t.sendWin[t.sendBase]; pending {
						break
					}
					t.sendBase++
				}
				t.sendCond.Broadcast() // 腾出窗口空间或推进 sendBase，唤醒被流控阻塞的 Write
			}
			t.sendWinMu.Unlock()

		case pktTypeData:
			dataLen := n - 5
			if dataLen <= 0 {
				continue
			}

			// 先解压再确认：损坏包不能发 ACK，否则对端会把它从重传窗口永久删除。
			payload, err := decompressData(buf[5:n])
			if err != nil {
				log.Printf("P2P: decompress error seq=%d: %v", seq, err)
				continue
			}

			// 仅当包已被接受（顺序到达且 readyQ 未满 / 重复旧包 / 成功存入 recvBuf）时才回 ACK。
			// 绝不在 recvLoop 阻塞等待消费端：readyQ 满时不收新包不回 ACK，由发送端重传自然背压，
			// 确保 ACK、Keepalive 与不可靠数据报永不被慢消费端拖死。
			shouldAck := false
			t.recvMu.Lock()
			if t.recvClosed {
				t.recvMu.Unlock()
				return
			}
			diff := int32(seq - t.nextRecvSeq)
			if diff == 0 {
				if t.readyCount < recvChanSize {
					t.pushReadyLocked(payload)
					t.nextRecvSeq++
					t.promoteBufferedLocked()
					t.recvCond.Signal()
					shouldAck = true
				}
			} else if diff > 0 {
				// Out of order: buffer for later delivery
				if _, exists := t.recvBuf[seq]; exists {
					shouldAck = true
				} else if len(t.recvBuf) < maxRecvBuf {
					t.recvBuf[seq] = payload
					shouldAck = true
				}
			} else {
				// diff < 0 is a duplicate old packet; ACK so sender stops retransmitting
				shouldAck = true
			}
			t.recvMu.Unlock()
			if shouldAck {
				t.sendAck(seq)
			}
		}
	}
}

// enqueueReadyForTest 供包内测试直接向 readyBuf 注入数据。
func (t *UDPTunnel) enqueueReadyForTest(data []byte) {
	t.recvMu.Lock()
	if t.readyCount < recvChanSize {
		t.pushReadyLocked(data)
		t.recvCond.Signal()
	}
	t.recvMu.Unlock()
}

// sendAck sends an ACK packet for the given sequence number
func (t *UDPTunnel) sendAck(seq uint32) {
	pkt := make([]byte, 5)
	pkt[0] = pktTypeAck
	binary.BigEndian.PutUint32(pkt[1:5], seq)
	t.sendPacket(pkt)
}

// tuneUDPBuffer 尽力将隧道底层 UDP socket 的收发缓冲调至 4MiB，避免 4K60 关键帧
// 突发分片在操作系统默认 64~208KiB 缓冲中静默溢丢包。
func tuneUDPBuffer(conn *net.UDPConn) {
	if conn == nil {
		return
	}
	const bufSize = 4 << 20
	_ = conn.SetReadBuffer(bufSize)
	_ = conn.SetWriteBuffer(bufSize)
}

// retransmitLoop periodically checks for unacked packets and retransmits them
func (t *UDPTunnel) retransmitLoop() {
	ticker := time.NewTicker(retransmitInterval)
	defer ticker.Stop()

	var toSend [][]byte
	for {
		select {
		case <-t.stopCh:
			return
		case <-ticker.C:
			now := time.Now()
			toSend = toSend[:0]
			t.sendWinMu.Lock()
			for _, pkt := range t.sendWin {
				// 指数退避，shift 封顶避免移位溢出，rto 封顶 maxRTO
				shift := pkt.retries
				if shift > 4 {
					shift = 4
				}
				rto := retransmitBase << uint(shift)
				if rto > maxRTO {
					rto = maxRTO
				}
				if now.Sub(pkt.sentAt) < rto {
					continue
				}
				// 持续重传，不因单包重试次数拆掉整条隧道——偶发丢包 / 对端瞬时背压
				//（接收端写盘慢、recvCh 满而暂停发 ACK）都会让个别包多次重传，
				// 旧实现 5 次即 Close 整条隧道，导致大文件每几 MB 必断。隧道真正死亡
				// 由 recvLoop 的 peerTimeout（60s 收不到任何包）判定。
				pkt.retries++
				pkt.sentAt = now
				toSend = append(toSend, pkt.data)
			}
			t.sendWinMu.Unlock()
			// 锁外执行 UDP socket 写系统调用，避免发包抖动阻塞 ACK 释放窗口与业务 Write。
			for _, data := range toSend {
				t.sendPacket(data)
			}
			clear(toSend)
		}
	}
}

// keepaliveLoop sends keepalive packets to keep NAT mapping alive
func (t *UDPTunnel) keepaliveLoop() {
	ticker := time.NewTicker(keepaliveInterval)
	defer ticker.Stop()

	pkt := make([]byte, 5)
	pkt[0] = pktTypeKeepalive
	binary.BigEndian.PutUint32(pkt[1:5], 0)

	for {
		select {
		case <-t.stopCh:
			return
		case <-ticker.C:
			if err := t.sendPacket(pkt); err != nil {
				log.Printf("Keepalive send failed: %v", err)
				return
			}
		}
	}
}

// IsAlive 报告隧道是否仍然可用：未关闭，且距上次收到对端数据不超过 peerTimeout。
// share 端据此经心跳向 relay 上报 P2P 存活状态，只用于让 relay 的会话快照显示连接方式，隧道去留不看它。
func (t *UDPTunnel) IsAlive() bool {
	t.closeMutex.Lock()
	if t.closed {
		t.closeMutex.Unlock()
		return false
	}
	t.closeMutex.Unlock()

	alive := tunnelMonoSince(t.lastRecvNano.Load()) < peerTimeout
	return alive
}

// Stats returns tunnel statistics for debugging
func (t *UDPTunnel) Stats() string {
	t.sendWinMu.Lock()
	unacked := len(t.sendWin)
	t.sendWinMu.Unlock()

	t.recvMu.Lock()
	buffered := len(t.recvBuf)
	nextRecv := t.nextRecvSeq
	t.recvMu.Unlock()

	return fmt.Sprintf("unacked=%d buffered=%d nextRecvSeq=%d", unacked, buffered, nextRecv)
}
