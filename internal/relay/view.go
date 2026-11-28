package relay

import (
	"net"
	"sort"
	"time"

	"github.com/remote-assist/tool/pkg/relayext"
)

// 线上类型以 relayext 为准，relay 用类型别名引用同一份定义，避免两处漂移。
type (
	SessionView    = relayext.SessionView
	PeerView       = relayext.PeerView
	RelayBytesView = relayext.RelayBytesView
)

// 会话快照的连接方式常量。
const (
	ConnModeWaiting = relayext.ConnModeWaiting
	ConnModeRelay   = relayext.ConnModeRelay
	ConnModeP2P     = relayext.ConnModeP2P
)

// peerView 把一端连接复制成快照里的对端块。调用方持 sm.mu（读锁）：
// 会话上的地址字段稳定，ClientConn 的身份字段发布后不变。
func peerView(c *ClientConn, publicAddr, privateAddr, nat string) PeerView {
	v := PeerView{
		ConnID:      c.ID,
		ClientID:    c.ClientID,
		Host:        c.Host,
		Version:     c.Version,
		PublicAddr:  publicAddr,
		PrivateAddr: privateAddr,
		NAT:         nat,
	}
	if !c.ConnectedAt.IsZero() {
		v.ConnectedAt = c.ConnectedAt.Unix()
	}
	if c.Conn != nil {
		v.Addr = c.Conn.RemoteAddr()
	}
	return v
}

// hostOnly 取 "ip:port" 里的 IP；没有端口（SplitHostPort 出错）时原样返回。
func hostOnly(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return host
}

// Snapshot 取所有 share 在线的会话快照。锁内只复制标量、不做 I/O 与日志；
// 不持有任何指向 relay 内部结构的指针。
//
// share 已掉线的会话（Share == nil）不在这里：relay 会把会话和码保留到 TTL，share 可以
// 用原码重连（ReuseSession/GetSessionByClientID），但 share 不在的会话不是一条活跃连接，
// 不能以幽灵行的形式出现在快照里。share 重连后重新出现；否则 CleanupExpired 到 TTL 删除。
func (sm *SessionManager) Snapshot() []SessionView {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.snapshotLocked()
}

// SnapshotWithShareAway 在同一把锁下一起取 Snapshot 与 share 暂时掉线但协助端仍连着的会话
// （见 shareAwayLocked）。分两次取时，share 恰好在两次之间掉线或回来的会话会两边都漏掉或重复，
// 外部工具据此判断「会话是否仍在使用」时就会出错。
func (sm *SessionManager) SnapshotWithShareAway() (views, away []SessionView) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.snapshotLocked(), sm.shareAwayLocked()
}

// snapshotLocked 见 Snapshot；调用方持有 sm.mu。
func (sm *SessionManager) snapshotLocked() []SessionView {
	sampledAt := time.Now().UnixMilli()
	views := make([]SessionView, 0, len(sm.sessions))
	for _, session := range sm.sessions {
		if session.Share == nil {
			continue
		}
		v := SessionView{
			SessionID:   session.ID,
			Code:        session.Code,
			ShareNAT:    session.ShareNATType,
			HelpOnline:  session.Help != nil && session.pendingHelpID == "",
			CreatedAt:   session.CreatedAt.Unix(),
			ExpiresAt:   session.ExpiresAt.Unix(),
			SampledAtMS: sampledAt,
			ConnMode:    ConnModeWaiting,
		}
		// 只做原子读取，不碰转发热路径；四项之间不保证同一时刻。没开启计数（traffic 为 nil）或
		// 还没有流量时保持零值。
		if tb := session.traffic.load(); !tb.isZero() {
			v.RelayBytes = tb.view()
		}
		// P2P 租约优先：租约有效时，即使协助端到 relay 的连接已不在（relay 重启后协助端
		// 不重连），快照仍显示 P2P。否则回落到按协助端连接判断的旧逻辑。
		// sampledAt 是毫秒、p2pLeaseExp 是 Unix 秒：直接比较时租约分支永远不成立。
		if session.p2pAlive && sampledAt/1000 <= session.p2pLeaseExp {
			v.ConnMode = ConnModeP2P
			v.P2PSince = session.p2pSince
			// 当前这对连接上报过 p2p_connected 时以上报时刻为准：更早，且属于这一代连接。
			// 只有租约、没有上报（relay 重启后）时路径未知——存活位不区分直连与 UDP 中继。
			if session.activeP2PTS != nil {
				v.P2PSince = *session.activeP2PTS
			}
		} else if v.HelpOnline {
			v.ConnMode = ConnModeRelay
			// 旧逻辑：activeP2PTS 在数据面就绪且未失效时非 nil
			if session.activeP2PTS != nil {
				v.ConnMode = ConnModeP2P
				v.P2PSince = *session.activeP2PTS
			}
		}
		if v.ConnMode == ConnModeP2P {
			v.P2PPath = session.p2pPathLocked()
		}
		share := session.Share
		v.ShareVersion = share.Version
		v.ShareHost = share.Host
		if share.Conn != nil {
			v.ShareIP = hostOnly(share.Conn.RemoteAddr())
		}
		v.Share = peerView(share, session.SharePublicAddr, session.SharePrivateAddr, session.ShareNATType)
		v.Share.STUNServer, v.Share.STUNMs = session.ShareSTUN, session.ShareSTUNMs
		v.Share.PublicAddrGuessed = session.SharePublicGuessed
		if help := session.Help; help != nil {
			v.HelpVersion = help.Version
			v.HelpHost = help.Host
			if help.Conn != nil {
				v.HelpIP = hostOnly(help.Conn.RemoteAddr())
			}
			hv := peerView(help, session.HelpPublicAddr, session.HelpPrivateAddr, session.HelpNATType)
			hv.STUNServer, hv.STUNMs = session.HelpSTUN, session.HelpSTUNMs
			hv.PublicAddrGuessed = session.HelpPublicGuessed
			v.Help = &hv
			v.HelpReconnecting = session.pendingHelpID != ""
			if share.Conn != nil && help.Conn != nil {
				v.SameNetwork = detectSameNetwork(
					share.Conn.RemoteAddr(), help.Conn.RemoteAddr(),
					session.SharePrivateAddr, session.HelpPrivateAddr,
				)
			}
		}
		views = append(views, v)
	}
	// 稳定排序：sm.sessions 是 map，遍历顺序随机，外部工具按固定周期取快照时行顺序会跳。
	// 按创建时间、再按会话 ID 升序。
	sort.Slice(views, func(i, j int) bool {
		if views[i].CreatedAt != views[j].CreatedAt {
			return views[i].CreatedAt < views[j].CreatedAt
		}
		return views[i].SessionID < views[j].SessionID
	})
	return views
}

// shareAwayLocked 列出 share 暂时掉线、协助端仍连着的会话：Snapshot 为了不显示幽灵行跳过了
// share 不在的会话，判断「会话是否仍在使用」不能漏掉这些。只填会话本身与协助端一侧的字段
// （share 不在线，没有 share 信息）。调用方持有 sm.mu。
func (sm *SessionManager) shareAwayLocked() []SessionView {
	sampledAt := time.Now().UnixMilli()
	nowSec := sampledAt / 1000
	var views []SessionView
	for _, session := range sm.sessions {
		if session.Share != nil || session.closed {
			continue
		}
		// share 掉线前报过的 P2P 租约未过期：协助端不在 relay 上也算仍在用
		// （relay 重启后两端都没回 relay、P2P 直连还通的会话不能丢）。
		p2pLease := session.p2pAlive && nowSec <= session.p2pLeaseExp
		if session.Help == nil && !p2pLease {
			continue
		}
		v := SessionView{
			SessionID:   session.ID,
			Code:        session.Code,
			CreatedAt:   session.CreatedAt.Unix(),
			ExpiresAt:   session.ExpiresAt.Unix(),
			SampledAtMS: sampledAt,
		}
		if p2pLease {
			v.ConnMode, v.P2PSince = ConnModeP2P, session.p2pSince
		}
		if help := session.Help; help != nil {
			v.HelpOnline = session.pendingHelpID == ""
			v.HelpReconnecting = session.pendingHelpID != ""
			v.HelpVersion = help.Version
			v.HelpHost = help.Host
			if help.Conn != nil {
				v.HelpIP = hostOnly(help.Conn.RemoteAddr())
			}
			v.Help = &PeerView{}
			*v.Help = peerView(help, session.HelpPublicAddr, session.HelpPrivateAddr, session.HelpNATType)
			v.Help.STUNServer, v.Help.STUNMs = session.HelpSTUN, session.HelpSTUNMs
			v.Help.PublicAddrGuessed = session.HelpPublicGuessed
		}
		views = append(views, v)
	}
	sort.Slice(views, func(i, j int) bool {
		if views[i].CreatedAt != views[j].CreatedAt {
			return views[i].CreatedAt < views[j].CreatedAt
		}
		return views[i].SessionID < views[j].SessionID
	})
	return views
}
