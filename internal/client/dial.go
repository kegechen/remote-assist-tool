package client

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/quictransport"
)

// 传输方式（--transport）。
const (
	TransportAuto = "auto" // TCP 与 QUIC 竞速，默认
	TransportTCP  = "tcp"  // 只走 TCP（旧行为）
	TransportQUIC = "quic" // 只走 QUIC（UDP）
)

// quicGrace auto 模式下 TCP 先完成时额外等 QUIC 的宽限。
//
// auto 现在同时拨 TCP 与 QUIC（见 dialRelayAddr）：QUIC 是工具协议 v3 桌面流数据报通道
// （RFC 9221）的唯一载体，UDP 可用时优先选它。跨公网 QUIC/TLS1.3 握手通常 1~2 RTT，
// 海外节点实测 150~500ms，原来 150ms 宽限会让 TCP 屡屡抢先、把 QUIC 中止掉，数据报
// 永远协商不到；放宽到 800ms 覆盖公网握手，UDP 不通时最多多等这么久即回落 TCP。
// var 仅为测试可调。
var quicGrace = 800 * time.Millisecond

// loserSettle 是决定采用一路之后、给另一路一个很短的最后收尾窗口（收集它的失败原因/证书
// 告警，例如另一路出示了列表之外的证书），到点还没结果就取消并后台收尸。
var loserSettle = 100 * time.Millisecond

// errTCPAlsoConnected 标记「QUIC 竞速先赢、另一路 TCP 其实也连上了」。只给日志区分用：
// 不能对用户说 TCP 不可达（TCP 是通的），与真正没连上的 nil（还在途）分开。
var errTCPAlsoConnected = errors.New("tcp also connected")

// tcpStalls 是本进程里发现 TCP 连得上、relay 发来的数据却收不到的地址（小写），见 Client.silentErr。
// auto 现在总是同时拨 TCP 与 QUIC，不再需要"先拨哪一路"；这份记录仍用于日志（说明为什么改用了 QUIC）
// 与重试提示，保留原有 15 分钟 TTL 语义。
//
// 记录在 tcpStallTTL 内有效：Wi-Fi 切换、休眠唤醒这类一过性原因也会记下，不该让进程余生都当它坏。
// 过期后照旧先记 TCP，再静默会重新记下（并再打一行说明）。
//
// 进程级而不是每个 Client 一份：MCP 每次 connect 都新建 HelpMode 和 Client，记在 Client 上的话下一次 connect
// 又要先在 TCP 上白等一轮。只记在进程内，理由同 Client.transport。
//
// idle 是常驻读循环里最近一次静默的时间（见 repeatTCPSilence），同样按小写地址记。
var tcpStalls = struct {
	sync.Mutex
	addrs map[string]time.Time
	idle  map[string]time.Time
}{addrs: map[string]time.Time{}, idle: map[string]time.Time{}}

// tcpStallTTL 是「TCP 收不到数据」记录的有效期。var 仅为测试可调。
var tcpStallTTL = 15 * time.Minute

// tcpRepeatSilenceWindow：同一地址的 TCP 连接在常驻读循环里静默，上一次静默还不到这么久，就当成这个地址的 TCP
// 收不到数据（见 repeatTCPSilence）。静默的 90 秒加上重连，干扰下两次之间三分钟左右。var 仅为测试可调。
var tcpRepeatSilenceWindow = 10 * time.Minute

// markTCPStalled 记下 addr 的 TCP 收不到数据，返回是不是新记下的（第一次记、或旧记录已过期后重记）。
func markTCPStalled(addr string) bool {
	key := strings.ToLower(addr)
	tcpStalls.Lock()
	defer tcpStalls.Unlock()
	if t, ok := tcpStalls.addrs[key]; ok && time.Since(t) < tcpStallTTL {
		return false
	}
	tcpStalls.addrs[key] = time.Now()
	return true
}

// tcpStalled 报告本进程里是否记着（未过期的）addr 的 TCP 收不到数据。
func tcpStalled(addr string) bool {
	key := strings.ToLower(addr)
	tcpStalls.Lock()
	defer tcpStalls.Unlock()
	t, ok := tcpStalls.addrs[key]
	return ok && time.Since(t) < tcpStallTTL
}

// repeatTCPSilence 记下 addr 的 TCP 连接在常驻读循环里静默了一次，报告离上一次是否不到 tcpRepeatSilenceWindow。
//
// 单独一次分不出是断网、换网络、relay 掉电，还是发回的数据被网络丢掉，不改传输。常驻读循环之前每条连接都确认过
// 下行收得到（注册、加入之后的 probeDownlink），所以短时间里又静默一次，就是「连上、确认通过、过一阵又收不到」反复
// 出现：干扰从连上一阵子之后才开始丢数据。真断网的话重连本身连不上，走不到第二次。报告 true 时清掉这次的记录，
// 之后重新数。
func repeatTCPSilence(addr string) bool {
	key := strings.ToLower(addr)
	tcpStalls.Lock()
	defer tcpStalls.Unlock()
	if t, ok := tcpStalls.idle[key]; ok && time.Since(t) < tcpRepeatSilenceWindow {
		delete(tcpStalls.idle, key)
		return true
	}
	tcpStalls.idle[key] = time.Now()
	return false
}

// ValidTransport 报告 s 是否是合法的 --transport 取值（空串视作 auto）。
func ValidTransport(s string) bool {
	switch s {
	case "", TransportAuto, TransportTCP, TransportQUIC:
		return true
	}
	return false
}

type dialResult struct {
	conn      net.Conn
	transport string
	err       error
}

// dialRelay 按 Config.Transport 建立到 Config.ServerAddr 的连接（含 TLS 握手），返回实际使用的传输。
// preferred 是上一次成功的传输（空=TCP），auto 模式下它先拨。auto 模式下 otherErr 是没被选用的另一路的失败原因
// （它还没返回、没起跑为 nil），供 logTransport 如实说明为什么用了这一路。
func (c *Client) dialRelay(tlsConfig *tls.Config, preferred string) (conn net.Conn, transport string, otherErr, err error) {
	return dialRelayAddr(context.Background(), c.config.ServerAddr, c.config.Transport, tlsConfig, preferred)
}

// dialRelayAddr 是 dialRelay 的无状态版本：拨 addr，传输模式 mode（空串=auto），parent 取消时拨号中止。
// 整个拨号（TCP/QUIC 竞速、各自的 TLS 握手）受 dialTimeout 限制。已经建好的连接不受 parent 之后取消的影响。
// 自动选节点要同时拨几个节点、各自带着不同的地址与证书指纹，所以不能走 Client 里的单一配置。
// auto 模式下 preferred 是 QUIC、或者本进程里发现过 addr 的 TCP 收不到数据（tcpStalls）时，先拨 QUIC。
func dialRelayAddr(parent context.Context, addr, mode string, tlsConfig *tls.Config, preferred string) (conn net.Conn, transport string, otherErr, err error) {
	if mode == "" {
		mode = TransportAuto
	}
	if !ValidTransport(mode) {
		return nil, "", nil, fmt.Errorf("unknown transport %q (want auto, tcp or quic)", mode)
	}
	// QUIC 强制 TLS。明文 relay（--tls=false，仅限内网/测试）只能走 TCP。
	if tlsConfig == nil {
		if mode == TransportQUIC {
			return nil, "", nil, errors.New("transport quic requires TLS")
		}
		mode = TransportTCP
	}

	ctx, cancel := context.WithTimeout(parent, dialTimeout)
	defer cancel()
	// 调用方在拨号前就取消了：一路都不拨（不再有"起第二路前再查一次"的窗口，两路在开始时一起起）。
	if err := ctx.Err(); err != nil {
		return nil, "", nil, err
	}
	// 先取到本地：竞速里的 goroutine 可能比这次调用活得久，读全局变量会和后面的测试替换它冲突。
	dial := dialOneFunc

	switch mode {
	case TransportTCP, TransportQUIC:
		conn, err := dial(ctx, addr, mode, tlsConfig)
		return conn, mode, nil, err
	}

	// auto：TCP 与 QUIC 同时起跑。QUIC 先成功就用 QUIC；TCP 先成功则最多再等 quicGrace，
	// QUIC 在这期间完成仍改用 QUIC（数据报可用），否则用 TCP 并中止还在飞的 QUIC。
	// preferred / tcpStalled 不再决定先拨哪一路（两路都拨），保留参数只为调用方兼容。
	_ = preferred
	_ = tcpStalled(addr)
	results := make(chan dialResult, 2)
	start := func(kind string) {
		go func() {
			conn, err := dial(ctx, addr, kind, tlsConfig)
			results <- dialResult{conn: conn, transport: kind, err: err}
		}()
	}
	start(TransportTCP)
	start(TransportQUIC)

	var errs []error
	failed := map[string]error{} // 已经失败的那几路
	received := 0
	var tcpConn net.Conn
	var graceTimer *time.Timer
	var graceC <-chan time.Time
	defer func() {
		if graceTimer != nil {
			graceTimer.Stop()
		}
	}()
	// abandonLoser 在决定采用某一路之后收尾另一路：后台等它的结果并把连接中止。
	abandonLoser := func() {
		go func() {
			lost := <-results
			if lost.conn != nil {
				abortConn(lost.conn)
			}
		}()
	}
	// settleLoser 在取消对手路之前先短等一下它的结果（最多 loserSettle）：它的失败原因/证书
	// 告警（OnFPMismatch）要能落到 failed 与调用方手里；到点还没结果就取消并后台收尸。
	settleLoser := func() {
		if received >= 2 {
			return
		}
		t := time.NewTimer(loserSettle)
		defer t.Stop()
		select {
		case lost := <-results:
			received++
			if lost.conn != nil {
				abortConn(lost.conn)
				failed[lost.transport] = errTCPAlsoConnected
			} else if lost.err != nil {
				failed[lost.transport] = lost.err
			}
			cancel()
		case <-t.C:
			cancel()
			abandonLoser()
		}
	}
	for received < 2 {
		var r dialResult
		if tcpConn != nil {
			select {
			case r = <-results:
			case <-graceC:
				// 宽限到：QUIC 还没握手完，用已经连上的 TCP，后台中止它。
				cancel()
				abandonLoser()
				return tcpConn, TransportTCP, failed[TransportQUIC], nil
			case <-ctx.Done():
				cancel()
				// 仅当调用方主动取消 parent 时才放弃已连通的 TCP；若只是内部 dialTimeout 到期，
				// 则交出健康的 TCP 连接，不白白丢弃已连上的传输。
				if parent.Err() != nil {
					tcpConn.Close()
					abandonLoser()
					return nil, "", nil, parent.Err()
				}
				abandonLoser()
				return tcpConn, TransportTCP, failed[TransportQUIC], nil
			}
		} else {
			r = <-results
		}
		received++
		if r.err != nil {
			if errors.Is(r.err, proto.ErrBlocked) {
				// relay 已明确拒绝本机：封禁与传输无关，换另一路也一样被拒。立即结束，
				// 并收尾另一路（它可能稍后也握手成功）。
				cancel()
				if tcpConn != nil {
					tcpConn.Close()
				}
				if received < 2 {
					abandonLoser()
				}
				return nil, "", nil, r.err
			}
			failed[r.transport] = r.err
			errs = append(errs, fmt.Errorf("%s: %w", r.transport, r.err))
			if tcpConn != nil {
				// TCP 已经连上了，另一路（QUIC）失败：用 TCP。
				cancel()
				return tcpConn, TransportTCP, failed[TransportQUIC], nil
			}
			continue
		}
		switch r.transport {
		case TransportQUIC:
			settleLoser()
			if tcpConn != nil {
				// TCP 在之前已经连通且进入宽限等待：显式标记 errTCPAlsoConnected，
				// 避免 logTransport 见 failed[TCP]==nil 误报「TCP 不可达，已改用 QUIC」。
				failed[TransportTCP] = errTCPAlsoConnected
				tcpConn.Close()
			}
			return r.conn, TransportQUIC, failed[TransportTCP], nil
		case TransportTCP:
			if failed[TransportQUIC] != nil || received == 2 {
				// QUIC 已经失败（或运气极好地两路同帧到达、TCP 先被读出），直接用 TCP。
				cancel()
				return r.conn, TransportTCP, failed[TransportQUIC], nil
			}
			// QUIC 还在飞：给它一个短宽限。
			tcpConn = r.conn
			graceTimer = time.NewTimer(quicGrace)
			graceC = graceTimer.C
		}
	}
	return nil, "", nil, errors.Join(errs...)
}

// dialOneFunc 是 dialRelayAddr 拨每一路用的函数，测试替换它来观察拨了哪几路。
var dialOneFunc = dialOne

func dialOne(ctx context.Context, addr, kind string, tlsConfig *tls.Config) (net.Conn, error) {
	if kind == TransportQUIC {
		// relay 对被封 IP 的 QUIC 连接在它那边握手完成后才带原因关闭，那时这边的握手早已
		// 完成，封禁通常由 quictransport.Conn 的读写识别；但关闭也可能赶在开流之前到。
		qc, err := quic.DialAddr(ctx, addr, quictransport.TLSConfig(tlsConfig), quictransport.ClientConfig())
		if err != nil {
			return nil, err
		}
		stream, err := qc.OpenStreamSync(ctx)
		if err != nil {
			_ = qc.CloseWithError(0, "")
			if quictransport.IsBlockedClose(err) {
				return nil, proto.ErrBlocked
			}
			return nil, err
		}
		return quictransport.NewClientConn(qc, stream), nil
	}
	dialer := &net.Dialer{}
	if tlsConfig == nil {
		// 明文 relay（仅内网/测试）被封时不回任何信号，无从识别。
		return dialer.DialContext(ctx, "tcp", addr)
	}
	conn, err := (&tls.Dialer{NetDialer: dialer, Config: tlsConfig}).DialContext(ctx, "tcp", addr)
	if err != nil {
		// relay 对被封 IP 的 TCP 连接不做 TLS 握手，回一条 TLS 致命 alert access_denied。
		if isTLSAccessDenied(err) {
			return nil, proto.ErrBlocked
		}
		return nil, err
	}
	return conn, nil
}

// isTLSAccessDenied 报告 err 是否是对端发来的 TLS 致命 alert access_denied(49)。
// crypto/tls 把收到的 alert 包成 &net.OpError{Op: "remote error", Err: alert}，alert
// 类型未导出，只能比对它的文本。
func isTLSAccessDenied(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "remote error" && op.Err != nil &&
		op.Err.Error() == "tls: access denied"
}

// abortConn 关闭竞速中输掉、从未使用过的连接。QUIC 直接中止，不让 relay 看到一条空流。
func abortConn(conn net.Conn) {
	if qc, ok := conn.(*quictransport.Conn); ok {
		qc.Abort()
		return
	}
	conn.Close()
}

// logTransport 只在实际走了 QUIC、传输与上次不同、或者先拨了 QUIC 最后却是 TCP 时打一行：TCP 是常态，每次重连都打
// 只会刷屏。otherErr 是没被选用的另一路的失败原因（见 dialRelay）。
func logTransport(addr, transport, previous string, otherErr error) {
	switch {
	case transport == TransportQUIC && previous != TransportQUIC:
		tcpErr := otherErr
		if tcpErr == nil && tcpStalled(addr) {
			// 是因为 TCP 收不到数据才先拨的 QUIC，记下的时候已经说过了；说「TCP 不可达」是错的。
			return
		}
		if errors.Is(tcpErr, errTCPAlsoConnected) {
			// 两路都连上了，竞速选了 QUIC：不能说 TCP 不可达。
			log.Printf("relay %s 的 TCP 与 QUIC 均可达，已改用 QUIC（UDP）连接", addr)
			return
		}
		if tcpErr == nil || tcpUnreachable(tcpErr) {
			log.Printf("relay %s 的 TCP 不可达，已改用 QUIC（UDP）连接", addr)
		} else {
			log.Printf("relay %s 的 TCP 连接失败（%v），已改用 QUIC（UDP）连接", addr, tcpErr)
		}
	case transport == TransportTCP && tcpStalled(addr):
		// 记着这个地址的 TCP 收不到数据、先拨的 QUIC，连上的却还是 TCP（UDP 也不通）：要说清楚，不然重试提示里的
		// 「优先用 QUIC」看着像是没起作用，这条 TCP 也可能还是收不到数据。
		if otherErr != nil {
			log.Printf("relay %s 的 QUIC（UDP）连不上（%v），仍用 TCP 连接", addr, otherErr)
		} else {
			log.Printf("relay %s 的 QUIC（UDP）没能先连上，仍用 TCP 连接", addr)
		}
	case transport == TransportTCP && previous == TransportQUIC:
		log.Printf("relay %s 已恢复走 TCP 连接", addr)
	}
}

// tcpUnreachable 报告 TCP 失败是不是「连不上」：拨号阶段就失败（拒绝、不可达）或超时。
// 连上之后被对端关闭、重置、TLS 握手失败都不算——那时说「不可达」会把排查引向网络。
// 例如 relay 给被封连接回提示的名额占满时会直接关连接，客户端回落 QUIC 后才收到封禁。
func tcpUnreachable(err error) bool {
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return true
	}
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout())
}
