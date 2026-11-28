package relay

import (
	"net"
	"sync/atomic"
)

// 每会话中转流量计数。
//
// 计数点：TCP 隧道数据（handleTunnelData）与工具通道帧（forwardToPeer）在成功找到对端并
// 转发之后，按转发的载荷字节计；UDP 中转（p2p.STUNServer）按转发的数据包载荷字节计。方向按
// 发送方区分：share（被协助端）发出记上行，help（协助端）发出记下行。P2P 直连不经过 relay，
// 不在其内。
//
// 热路径约束：每帧只在所属会话的计数器上做一次原子加，不加锁、不分配内存，也没有所有连接
// 共用的全局计数器（多核同时转发时争用同一缓存行会把单帧开销放大数倍）。计数器只在开启
// 计数（SessionManager.EnableTrafficCounters）之后新建的会话上分配；没开启时 session.traffic
// 为 nil，各计数点只多一次 nil 判断（计数器方法对 nil 接收者安全）。

// trafficBytes 是一组经 relay 中转的字节数。Up = share 端（被协助端）发出，Down = help 端
// （协助端）发出。
type trafficBytes struct {
	TCPUp, TCPDown, UDPUp, UDPDown uint64
}

// isZero 报告是否没有任何字节。
func (b trafficBytes) isZero() bool { return b == trafficBytes{} }

// udpTotal 是两个方向的 UDP 中转字节之和。
func (b trafficBytes) udpTotal() uint64 { return b.UDPUp + b.UDPDown }

// view 转成会话快照里的 relay_bytes：Up、Down 是 TCP 与 UDP 合计，其余四项是原始计数。
func (b trafficBytes) view() RelayBytesView {
	return RelayBytesView{
		Up: b.TCPUp + b.UDPUp, Down: b.TCPDown + b.UDPDown,
		TCPUp: b.TCPUp, TCPDown: b.TCPDown, UDPUp: b.UDPUp, UDPDown: b.UDPDown,
	}
}

// trafficCounters 是一个会话的无锁中转字节计数器。nil 接收者安全（直接忽略 / 读到零值）。
type trafficCounters struct {
	tcpUp, tcpDown, udpUp, udpDown atomic.Uint64
}

// addTCP 记一笔 TCP 隧道 / 工具通道的转发字节；fromShare 为 true 记上行，否则记下行。
func (c *trafficCounters) addTCP(fromShare bool, n int) {
	if c == nil || n <= 0 {
		return
	}
	if fromShare {
		c.tcpUp.Add(uint64(n))
	} else {
		c.tcpDown.Add(uint64(n))
	}
}

// addUDP 记一笔 UDP 中转的转发字节；方向同 addTCP。
func (c *trafficCounters) addUDP(fromShare bool, n int) {
	if c == nil || n <= 0 {
		return
	}
	if fromShare {
		c.udpUp.Add(uint64(n))
	} else {
		c.udpDown.Add(uint64(n))
	}
}

// load 读取当前累计值。四项分别原子读，彼此之间不保证取自同一时刻。
func (c *trafficCounters) load() trafficBytes {
	if c == nil {
		return trafficBytes{}
	}
	return trafficBytes{TCPUp: c.tcpUp.Load(), TCPDown: c.tcpDown.Load(), UDPUp: c.udpUp.Load(), UDPDown: c.udpDown.Load()}
}

// EnableTrafficCounters 让之后新建的会话各带一组中转流量计数器。默认关闭，且没有关闭的入口：
// 须在开始服务（Serve）之前调用一次，此后不再改变；开启之前已建的会话不会补上计数器。
func (sm *SessionManager) EnableTrafficCounters() {
	sm.mu.Lock()
	sm.countTraffic = true
	sm.mu.Unlock()
}

// trafficCountersEnabled 报告是否已开启计数。
func (sm *SessionManager) trafficCountersEnabled() bool {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.countTraffic
}

// EnableTrafficCounters 见 SessionManager.EnableTrafficCounters。
func (s *Server) EnableTrafficCounters() {
	s.sessions.EnableTrafficCounters()
}

// findPeerTraffic 与 FindPeer 相同，在同一次加锁里额外返回会话的计数器（可能为 nil）与
// 发送方是否为 share，供转发点记账用，不另起第二次查找。
func (sm *SessionManager) findPeerTraffic(clientID string) (*ClientConn, *trafficCounters, bool) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	session := sm.byConnID[clientID]
	if session == nil {
		return nil, nil, false
	}
	if session.Share != nil && session.Share.ID == clientID {
		return session.Help, session.traffic, true
	}
	if session.Help != nil && session.Help.ID == clientID {
		return session.Share, session.traffic, false
	}
	return nil, nil, false
}

// UDP 中转里一端在会话中的角色（见 udpRelaySink）。
const (
	roleUnknown int8 = 0
	roleShare   int8 = 1
	roleHelp    int8 = 2
)

// udpRelaySink 为 UDP 中转里新登记（或换了端口）的一端判定角色，并返回这一端的计数入口。
// 只在登记 / 换端口时调用一次，之后每包只调用返回的闭包：闭包内只有一次原子加，不加锁、
// 不分配内存。
//
// 判定顺序：地址（IP+端口）精确匹配 → 仅 IP 匹配。两端在同一出口 IP 后面时 IP 无法区分，
// 按另一端已判定的角色（otherRole）取相反方向；另一端也未知时记为 share（这种组合几乎总会
// 走 P2P 直连，几乎不会有 UDP 中转流量）。
//
// 没有开启计数（会话没有计数器）、会话不存在或已关闭、来源为空时返回 nil sink，STUN 服务器
// 对这一端之后的包完全不走计数分支。
func (s *Server) udpRelaySink(sessionID string, from *net.UDPAddr, otherRole int8) (func(int), int8) {
	if from == nil {
		return nil, roleUnknown
	}
	s.sessions.mu.RLock()
	session := s.sessions.sessions[sessionID]
	if session == nil || session.closed || session.traffic == nil {
		s.sessions.mu.RUnlock()
		return nil, roleUnknown
	}
	shareAddrs := []string{session.SharePublicAddr, session.SharePrivateAddr}
	helpAddrs := []string{session.HelpPublicAddr, session.HelpPrivateAddr}
	if session.Share != nil && session.Share.Conn != nil {
		shareAddrs = append(shareAddrs, session.Share.Conn.RemoteAddr())
	}
	if session.Help != nil && session.Help.Conn != nil {
		helpAddrs = append(helpAddrs, session.Help.Conn.RemoteAddr())
	}
	ctr := session.traffic
	s.sessions.mu.RUnlock()

	exact := from.String()
	matches := func(addrs []string) (exactHit, ipHit bool) {
		for _, a := range addrs {
			if a == "" {
				continue
			}
			if a == exact {
				exactHit = true
			}
			if hostMatchesIP(a, from.IP) {
				ipHit = true
			}
		}
		return
	}
	shareExact, shareIP := matches(shareAddrs)
	helpExact, helpIP := matches(helpAddrs)
	opposite := roleShare
	if otherRole == roleShare {
		opposite = roleHelp
	}
	var role int8
	switch {
	case shareExact && !helpExact:
		role = roleShare
	case helpExact && !shareExact:
		role = roleHelp
	case shareIP && !helpIP:
		role = roleShare
	case helpIP && !shareIP:
		role = roleHelp
	default:
		role = opposite
	}
	fromShare := role == roleShare
	return func(n int) { ctr.addUDP(fromShare, n) }, role
}
