package relay

import (
	"context"
	"sync"
	"time"

	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/quictransport"
)

// relay 2.0 的 QUIC 数据报转发（工具协议 v3 的桌面流数据报通道）。
//
// 数据报只在两种情况下转发：
//   - 来源连接与对端连接都是开启 RFC 9221 数据报的 QUIC 连接（dgramConn != nil 且
//     SupportsDatagram()）；
//   - 两端都在 register/join 里声明了 proto.CapQuicDatagram（dgramReady）。
//
// 不满足任一条时不会走到这段（客户端也拿不到 SessionReady/JoinResponse.Datagram=true，
// 根本不会发数据报）。内容由两端端到端 AEAD 保护，relay 不解析、不改写，只做：
// 长度上限、per-conn 令牌桶（**超限静默丢弃，绝不断连**，数据报语义本来可丢，不能把丢包
// 放大成会话中断）、按会话找对端并 SendDatagram。

const (
	// maxRelayDgramSize 单条数据报的上限：QUIC 会话流帧的桌面分片是 28B 头 + 1000B 载荷 =
	// 1028B，留出余量到 1200B；更大的当作异常直接丢弃，避免转发放大或打满对端队列。
	maxRelayDgramSize = 1200

	// 令牌桶默认值（每连接）：约 8 MiB/s（64 Mbps）、16 MiB 突发；包数 6000/s、突发 12000。
	// 覆盖 4K 24 Mbps 60fps + 25% FEC 的峰值（~3750 包/s、~3.75 MiB/s；关键帧还要突发几百包）
	// 并留余量，同时挡住失控客户端。
	dgramRateBytes  = 8 << 20
	dgramBurstBytes = 16 << 20
	dgramRatePPS    = 6000
	dgramBurstPPS   = 12000

	// 全局数据报转发上限（跨所有连接共享）：防止单 IP/多连接把整台 relay 带宽与 CPU 打满。
	dgramGlobalRateBytes  = 64 << 20
	dgramGlobalBurstBytes = 128 << 20
	dgramGlobalRatePPS    = 48000
	dgramGlobalBurstPPS   = 96000

	// 未就绪连接（未完成 register/join 或未声明 CapQuicDatagram）持续发数据报达到此阈值
	// 即视为协议违规并断开连接，避免未认证连接在数据报循环空转消耗 CPU。
	dgramUnreadyMaxDrops = 64
)

// relayCaps 返回本 relay 的能力通告（放进 RegisterResponse/JoinResponse/SessionReady）。
func relayCaps() []string {
	return []string{proto.RelayCapDgramFwd}
}

// clientDeclaresDgram 检查客户端声明的能力集是否含 CapQuicDatagram。扫描长度有上限，
// 客户端自报的数组不能无界遍历。
func clientDeclaresDgram(caps []string) bool {
	const maxScan = 32
	for i, c := range caps {
		if i >= maxScan {
			break
		}
		if c == proto.CapQuicDatagram {
			return true
		}
	}
	return false
}

// sessionDatagramReady 汇总本会话是否满足转发条件：两端连接都声明了 quic_datagram 且
// 实际支持 QUIC 数据报。nil 连接一律按不支持处理。
func sessionDatagramReady(a, b *ClientConn) bool {
	return a != nil && b != nil && a.dgramReady.Load() && b.dgramReady.Load()
}

// dgramLimiter 简单的双维度令牌桶（字节 + 包数），支持单连接无锁用或经 dgramGlobalLimiter 加锁共享。
type dgramLimiter struct {
	rateBytes  float64
	burstBytes float64
	ratePPS    float64
	burstPPS   float64
	last       time.Time
	tokensByte float64
	tokensPPS  float64
}

func newDgramLimiter(now time.Time) *dgramLimiter {
	return newDgramLimiterWith(now, dgramRateBytes, dgramBurstBytes, dgramRatePPS, dgramBurstPPS)
}

func newDgramLimiterWith(now time.Time, rateBytes, burstBytes, ratePPS, burstPPS float64) *dgramLimiter {
	return &dgramLimiter{
		rateBytes:  rateBytes,
		burstBytes: burstBytes,
		ratePPS:    ratePPS,
		burstPPS:   burstPPS,
		last:       now,
		tokensByte: burstBytes,
		tokensPPS:  burstPPS,
	}
}

// allow 报告这一包（n 字节）能否放行；先按经过时间补充令牌再扣。
func (l *dgramLimiter) allow(n int, now time.Time) bool {
	dt := now.Sub(l.last).Seconds()
	if dt > 0 {
		l.tokensByte += dt * l.rateBytes
		if l.tokensByte > l.burstBytes {
			l.tokensByte = l.burstBytes
		}
		l.tokensPPS += dt * l.ratePPS
		if l.tokensPPS > l.burstPPS {
			l.tokensPPS = l.burstPPS
		}
		l.last = now
	}
	if l.tokensPPS < 1 || l.tokensByte < float64(n) {
		return false
	}
	l.tokensPPS--
	l.tokensByte -= float64(n)
	return true
}

type dgramGlobalLimiter struct {
	mu  sync.Mutex
	lim *dgramLimiter
}

func newDgramGlobalLimiter(now time.Time) *dgramGlobalLimiter {
	return &dgramGlobalLimiter{
		lim: newDgramLimiterWith(now, dgramGlobalRateBytes, dgramGlobalBurstBytes, dgramGlobalRatePPS, dgramGlobalBurstPPS),
	}
}

func (g *dgramGlobalLimiter) allow(n int, now time.Time) bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	ok := g.lim.allow(n, now)
	g.mu.Unlock()
	return ok
}

// serveDgramLoop 是单个 QUIC 连接的数据报接收 → 转发循环。ctx 取消或连接关闭时退出。
func (s *Server) serveDgramLoop(ctx context.Context, client *ClientConn, dc quictransport.DatagramConn) {
	lim := newDgramLimiter(time.Now())
	unreadyDrops := 0
	for {
		b, err := dc.ReceiveDatagram(ctx)
		if err != nil {
			return
		}
		now := time.Now()
		// 限速置于 dgramReady 之前，防止未注册连接绕过限速以无上限速率轰炸打满 CPU。
		if !lim.allow(len(b), now) {
			// 超速静默丢弃：不断连、不回错误（数据报语义本就可丢，断连会把丢包放大成会话中断）。
			s.dgramDrop.Add(1)
			continue
		}
		// 未就绪检查置于尺寸过滤之前，防止未注册连接通过发空包/超大包绕过 64 次断连阈值。
		if !client.dgramReady.Load() {
			s.dgramDrop.Add(1)
			unreadyDrops++
			if unreadyDrops >= dgramUnreadyMaxDrops {
				if client.Conn != nil {
					_ = client.Conn.Close()
				}
				return
			}
			continue
		}
		if len(b) == 0 || len(b) > maxRelayDgramSize {
			s.dgramDrop.Add(1)
			continue
		}
		if !s.dgramGlobalLim.allow(len(b), now) {
			s.dgramDrop.Add(1)
			continue
		}
		target := client.dgramPeer.Load()
		if target == nil || target.peer == nil || !target.peer.dgramReady.Load() || target.peer.dgramConn == nil {
			s.dgramDrop.Add(1)
			continue
		}
		if err := target.peer.dgramConn.SendDatagram(b); err != nil {
			s.dgramDrop.Add(1)
			continue
		}
		target.traffic.addUDP(target.fromShare, len(b))
		s.dgramFwd.Add(1)
	}
}
