package relay

import (
	"crypto/rand"
	"encoding/base32"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/remote-assist/tool/internal/logger"
	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/quictransport"
	"github.com/remote-assist/tool/pkg/relayext"
)

var (
	ErrSessionNotFound  = errors.New("session not found")
	ErrCodeExpired      = errors.New("code expired")
	ErrCodeInvalid      = errors.New("invalid code")
	ErrSessionHasHelper = errors.New("session already has helper")
	ErrCodeTaken        = errors.New("code already in use")
	ErrSessionClosing   = errors.New("session manager is shutting down")
)

// helpDisconnectDebounce Help 断连去抖窗口：这段时间内重连回来的算网络抖动，不清 Help
// 槽也不惊动 share。窗口过完还没回来才判定为真断开。
// 用 var 而非 const 只为让测试调到毫秒级；运行期不改。
var helpDisconnectDebounce = 5 * time.Second

// 同 ClientID 多进程互踢检测：shareConflictWindow 内顶掉「仍在线」的 share 超过
// shareConflictMaxReplaces 次，即判定为两个进程在抢同一身份。
const shareConflictMaxReplaces = 3

// shareConflictWindow / shareConflictCooldown 用 var 只为让测试调到毫秒级；运行期不改。
// 冷却期内一律拒绝顶替在线 share，每次被拒的尝试都会顺延；在线 share 真正断开时
// 冲突状态清零（见 DisconnectClient），后来者可直接接管。
var (
	shareConflictWindow   = time.Minute
	shareConflictCooldown = 10 * time.Minute
)

// Conn 连接接口
type Conn interface {
	io.ReadWriteCloser
	RemoteAddr() string
}

// 连接状态：确保每连接只执行一次注册(register 或 join)，业务消息必须在注册后。
const (
	connStateNew   = ""      // 初始状态，等待首次 register 或 join
	connStateShare = "share" // 已注册为 Share
	connStateHelp  = "help"  // 已注册为 Help
)

// ClientConn 客户端连接
type ClientConn struct {
	ID       string
	Type     string // "share" or "help"
	ClientID string // 持久化客户端ID
	Version  string // 客户端版本（已 sanitizePeerString）
	Host     string // 客户端身份串 "user@host 系统 架构"（已 sanitizePeerString；旧客户端为空）
	// supportsUpdateNotice 在 register/join 时读取；发布会话前写入，relay 配对路径读取。
	supportsUpdateNotice bool
	// 协助码固定相关：register 首帧写入（同 supportsUpdateNotice 的并发约束）。
	supportsStickyCode bool
	requestCode        string
	reuseToken         string // register 首帧写入：share 回传的复用令牌（持有证明），见 reuse.go
	// directoryPos register/join 首帧写入：客户端缓存的节点列表位置；nil 表示没声明 directory_serial（旧客户端）。
	directoryPos *directoryPosition
	// ConnectedAt 连接接入 relay 的时刻。serveConn 构造时写入、发布进会话前不再改动，可无锁读。
	ConnectedAt time.Time
	Conn        Conn
	Send        chan []byte
	writeMu     sync.Mutex // 串行化对 Conn 的并发写：转发对端消息、心跳 echo、P2P 推送等可能来自不同 goroutine，无锁并发 Write 会交错撕裂单行 JSON 帧

	// joinFailures 本连接累计的 Join 失败次数（含限流拒绝）。仅由该连接的读循环 goroutine
	// 单线程访问，无需加锁。达到 maxJoinFailures 即关闭连接；一次成功 Join 后清零。
	joinFailures int
	// realJoinFailures 只计"协助码无效/过期/不存在"这类真失败（不含限流拒绝），用于黑名单计分。
	realJoinFailures int
	remoteIP         string
	// deviceKey 本次 join 的黑名单设备键（见 Server.joinDeviceKey），每次 join 开头重算；空 = 按 IP 计分。
	// 只由读循环 goroutine 访问。
	deviceKey string

	// eventOutcome/eventDetail 是这条连接截至断开的最高级结果（见 setConnOutcome）。只由读
	// 循环 goroutine 在 serveConn 生命周期内读写，断开投递也在同一个 goroutine，无锁。
	eventOutcome string
	eventDetail  string

	// keepHelp register 首帧写入：share 声明 P2P 直连在它掉线期间一直通着的那个协助端连接
	// （proto.RegisterRequest.KeepHelp，即对方的 helpTag），复用会话时据此保留配对。
	keepHelp string
	// helpTag 协助端连接的标识，join 时生成（发布进会话之前），随 SessionReady.HelpTag 发给
	// share。单独随机生成而不复用连接 ID：连接 ID 是 relay 内部的路由键，不外发。
	helpTag string
	// dgramConn 本连接的数据报收发能力（仅 QUIC 且两端开了 RFC 9221 时非 nil）。serveConn 构造
	// ClientConn 时写入，之后只读；供 relay 2.0 在会话两端之间转发数据报。
	dgramConn quictransport.DatagramConn
	// dgramReady = register/join 首帧声明了 CapQuicDatagram && dgramConn 支持数据报。
	// 用原子：数据报转发循环在 serveConn 一开始就已启动，会与读循环 goroutine 里写它并发
	// （连接在注册前后只要对端发来数据报就会走到读分支），普通 bool 会构成数据竞态。
	dgramReady atomic.Bool
	// dgramPeer 当前配对的对端路由快照（配对/换代/断连时由 SessionManager 在 sm.mu 下维护）：
	// 供 serveDgramLoop 每包无锁直接转发，消除高频视频数据报对全局 SessionManager.mu 的争用。
	dgramPeer atomic.Pointer[dgramPeerTarget]
	// lastUpdateFingerprint 最近一次向该连接下发的 UpdateInfo 指纹（含注册/加入响应与心跳增量推送）。
	// 仅由该连接的读循环 goroutine 读写，用于避免每次心跳重复发送未变化的 UpdateInfo。
	lastUpdateFingerprint string
}

// dgramPeerTarget 是数据报转发热路径的不可变对端快照。
type dgramPeerTarget struct {
	peer      *ClientConn
	traffic   *trafficCounters
	fromShare bool
}

// syncSessionDgramPeersLocked 根据会话当前的 Share/Help 绑定状态同步两端的无锁数据报路由。
// 调用方须持有 sm.mu.Lock()。
func syncSessionDgramPeersLocked(session *TunnelSession) {
	if session == nil {
		return
	}
	if !session.closed && session.Share != nil && session.Help != nil && session.pendingHelpID == "" {
		session.Share.dgramPeer.Store(&dgramPeerTarget{
			peer:      session.Help,
			traffic:   session.traffic,
			fromShare: true,
		})
		session.Help.dgramPeer.Store(&dgramPeerTarget{
			peer:      session.Share,
			traffic:   session.traffic,
			fromShare: false,
		})
		return
	}
	if session.Share != nil {
		session.Share.dgramPeer.Store(nil)
	}
	if session.Help != nil {
		session.Help.dgramPeer.Store(nil)
	}
}

// TunnelSession 隧道会话
type TunnelSession struct {
	ID               string
	Code             string
	Share            *ClientConn
	Help             *ClientConn
	CreatedAt        time.Time
	ExpiresAt        time.Time
	ClientID         string // 持久化客户端ID
	CreatorIP        string // 创建会话时的计费 IP；Share 断开后仍用于释放 per-IP 配额。开启 IPv6 聚合时为 /64 前缀（计费键），不一定是原始地址
	countedByIP      bool   // 是否实际占用了 per-IP 配额（DisableSourceIPLimits 时为 false）
	SharePublicAddr  string // Share 端公网地址
	SharePrivateAddr string // Share 端内网地址
	ShareNATType     string // Share 端 NAT 类型
	HelpPublicAddr   string // Help 端公网地址
	HelpPrivateAddr  string // Help 端内网地址
	HelpNATType      string // Help 端 NAT 类型
	// ShareSTUN/HelpSTUN 与 *STUNMs：两端上报的实际采用 STUN 服务器与发现耗时
	// （已校验，见 UpdatePeerAddr）。
	ShareSTUN   string
	ShareSTUNMs int64
	HelpSTUN    string
	HelpSTUNMs  int64
	// SharePublicGuessed/HelpPublicGuessed：对应公网地址是 relay 按 TCP 来源 IP 推测的
	// （客户端通告里为空，即 STUN 全部无应答），见 handlePeerAddrAdvertise。随地址一起清空。
	SharePublicGuessed bool
	HelpPublicGuessed  bool
	P2PEnabled         bool // 是否启用 P2P

	// activeP2PTS 当前这对连接首次上报 P2P 打通的时刻（Unix 秒）；nil = 没上报。
	// 随数据面换代清零（ActivateDataPlane 重新配对、断连、协助端更换、share 复用、回滚）。
	activeP2PTS *int64
	// activeP2PPath 客户端上报的 P2P 路径（proto.P2PPath*，旧客户端为空）。activeP2PUDP 是首次
	// 上报时该会话已经经 relay 中转的 UDP 字节，作为给旧客户端推断 UDP 中继的基线（见
	// p2pPathLocked）。二者随 activeP2PTS 一起清零。
	activeP2PPath string
	activeP2PUDP  uint64

	// activeSince/activeShareID/activeHelpID 是当前配对时段：ActivateDataPlane 记录起始
	// 时刻与两端连接 ID，数据面退出就绪时经 deactivateDataPlaneLocked 产出已结束的时段
	// （会话事件的 span），随后清零。
	activeSince   int64
	activeShareID string
	activeHelpID  string

	// 会话事件（扩展接口）：revision 每会话单调递增，消费方按它取新；closedTS 与
	// closeReason 在会话删除时填写；IP/Host/Version 是当前一代两端的快照（复用/换协助
	// 端时更新，避免读到旧连接的）；joinCount 累计协助端加入次数；advertEvents 限制本
	// 代由地址通告触发的事件数（通告由客户端控制、可以反复发）。codeFP 是协助码的进程内
	// 指纹（创建时算一次，事件里不出现明文）。这些字段只在 sm.mu 下读写。
	eventRevision     int64
	eventClosedTS     *int64
	eventCloseReason  string
	eventShareIP      string
	eventShareHost    string
	eventShareVersion string
	eventHelpIP       string
	eventHelpHost     string
	eventHelpVersion  string
	eventJoinCount    int64
	advertEvents      int
	codeFP            string

	// traffic 是该会话经 relay 中转的累计字节。只在开启计数（EnableTrafficCounters）之后新建的
	// 会话上分配，发布后不再改动；nil 表示不计数。转发热路径只对它做原子加。
	traffic *trafficCounters

	closed     bool
	mu         sync.Mutex
	shareReady bool // RegisterResponse 已发送后才允许 Help Join，防 SessionReady 抢在注册响应前到达

	// P2P 租约：share 经注册/心跳上报 P2P 直连隧道是否存活（见 UpdateP2PStatus），relay 据此维护
	// 带到期时间的租约，供会话快照显示连接方式。与协助端到 relay 的连接解耦：relay 重启后协助端
	// 连接丢失，但租约未过期时快照仍能显示 P2P。只用于快照与「share 暂时掉线」判断，
	// 不参与会话清理、断开、转发。
	p2pAlive      bool   // share 当前是否报告 P2P 存活
	p2pSince      int64  // P2P 首次建立时刻（Unix 秒），relay 重启后由重连上报恢复
	p2pLastReport int64  // 最近一次收到 p2p_alive 上报的时刻（Unix 秒）
	p2pLeaseExp   int64  // P2P 租约到期时刻（Unix 秒），超过则视为 P2P 已失效
	p2pReportedBy string // 最近一次上报的 share 连接 ID（存活与断开上报都记账，见 UpdateP2PStatus）

	// dataPlaneReady 数据面（UDP relay）是否就绪。仅 ActivateDataPlane 置 true；
	// 任何断连、Share 复用、新 Help 换代、过期/关闭都必须先置 false，配合控制面
	// 主动失效旧 UDP relay entry，保证「失效到重新激活」窗口内 relay 准入恒为 false。
	dataPlaneReady bool

	// Help 断连去抖
	helpDisconnectTimer *time.Timer // Help 断连延迟计时器
	pendingHelpID       string      // 待断连的 Help ID

	// 同 ClientID 多进程互踢检测（见 ReuseSessionByClientID）
	liveReplaces  []time.Time // 窗口内顶掉在线 share 的时刻，最多保留 shareConflictMaxReplaces+1 个
	conflictUntil time.Time   // 非零且未过期 = 处于冲突冷却期
}

// SessionManager 会话管理器
type SessionManager struct {
	sessions   map[string]*TunnelSession
	byCode     map[string]*TunnelSession
	byClientID map[string]*TunnelSession
	byConnID   map[string]*TunnelSession
	mu         sync.RWMutex

	// 活跃会话计数：防单 IP 或全局会话耗尽。仅在 CreateSession/CloseSession/CleanupExpired 修改。
	sessionCountPerIP map[string]int // 每 IP 当前活跃会话数（仅 Share 端 IP 计数）

	// onHelpCleared 在 Help 去抖计时器真正清空 Help 槽后回调，参数是同会话的 share
	// （可能为 nil 时不调）。回调一律在 sm.mu 之外执行，实现里可以做网络写。
	// 由 NewServer 在 Start 前一次性装配，此后只读。
	onHelpCleared func(share *ClientConn)

	// reconnectGrace 使用中（share、help 都在）的会话发生断开后保留的时长：有效期顺延到
	// 「断开时刻 + reconnectGrace」并恢复码映射，期间两端都能用原码/原 ClientID 回来。
	// 0 表示不宽限（过了原 TTL 的会话一断即清）。由 NewServer 在 Start 前装配，此后只读。
	reconnectGrace time.Duration

	// sticky 为 true 时协助码「在 share 在线期间恒定有效」：share 在线的会话不按 ExpiresAt（TTL）
	// 过期，TTL 退化为 share 掉线后的保留宽限（掉线时刻 + reconnectGrace）。false = 旧行为（纯 TTL）。
	// maxAge > 0 时码另有绝对寿命上限（CreatedAt + maxAge，share 在线也到期）。
	// 由 NewServer 在 Start 前装配，此后只读。
	sticky bool
	maxAge time.Duration

	// countTraffic 为 true 时，之后新建的会话各分配一组中转流量计数器（见 EnableTrafficCounters）。
	countTraffic bool

	// emitSession 会话事件的投递口（由 Server 装配，见 Server.emitSession）：事件在 sm.mu
	// 内构造、解锁后经它投递。由 NewServer 在 Start 前一次性装配，此后只读；nil 时不投递。
	emitSession func(relayext.SessionEventData)

	// retiredTraffic 收集两次采样之间结束的会话的最终累计值，供下一次流量采样并入全局
	// 增量（见 trafficReporter.collect）。只在开启采样（trackRetired）时收集，避免无人
	// 消费时无限增长。受 sm.mu 保护。
	retiredTraffic []relayext.SessionTraffic
	trackRetired   bool

	// closing 关停排空进行中：Shutdown 置位后不再接受新会话与新 join，Server 的
	// registerClient 也读它拒绝新登记。受 sm.mu 保护；正常服务期间恒为 false。
	closing bool
}

// rawClientIP 提取连接的可观测真实来源 IP（不含端口、不做 /64 限流归并），
// 使会话事件的 ShareIP/HelpIP 与 SessionView / ConnEventData 保持同一裸 IP 口径。
// 优先使用连接建立时缓存的 remoteIP；为空时回退 clientHost（测试未预填 remoteIP 场景）；
// 仍为空再使用 fallback。
func rawClientIP(c *ClientConn, fallback string) string {
	if c != nil {
		if c.remoteIP != "" {
			return c.remoteIP
		}
		if h := clientHost(c); h != "" {
			return h
		}
	}
	return fallback
}

// pastMaxAgeLocked 码是否已超过绝对寿命上限（仅 sticky 且 maxAge>0 时可能为真）。调用方须持 sm.mu。
func (sm *SessionManager) pastMaxAgeLocked(session *TunnelSession, now time.Time) bool {
	return sm.sticky && sm.maxAge > 0 && now.After(session.CreatedAt.Add(sm.maxAge))
}

// expiredLocked 统一的「会话/码是否过期」判定。sticky 下 share 在线不按 TTL 过期。调用方须持 sm.mu。
func (sm *SessionManager) expiredLocked(session *TunnelSession, now time.Time) bool {
	if sm.sticky {
		if sm.pastMaxAgeLocked(session, now) {
			return true
		}
		if session.Share != nil {
			return false
		}
	}
	return now.After(session.ExpiresAt)
}

// reportedExpiry 新建会话时应告知 share 的到期时刻（加锁版 stickyExpiryLocked）。
func (sm *SessionManager) reportedExpiry(session *TunnelSession, clientSupportsSticky bool, ttl time.Duration) time.Time {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.stickyExpiryLocked(session, clientSupportsSticky, ttl)
}

// stickyExpiryLocked 返回应告知 share 的到期时刻：零值表示「无固定到期」（仅支持 sticky 的客户端可收到）。
// 旧客户端不理解无到期，按「现在 + TTL」滚动给出（其重连仍经 ClientID 复用同一个码）。调用方须持 sm.mu。
func (sm *SessionManager) stickyExpiryLocked(session *TunnelSession, clientSupportsSticky bool, ttl time.Duration) time.Time {
	if !sm.sticky {
		return session.ExpiresAt
	}
	var capAt time.Time
	if sm.maxAge > 0 {
		capAt = session.CreatedAt.Add(sm.maxAge)
	}
	if clientSupportsSticky {
		return capAt // 无上限时为零值
	}
	exp := time.Now().Add(ttl)
	if !capAt.IsZero() && capAt.Before(exp) {
		exp = capAt
	}
	return exp
}

// NewSessionManager 创建会话管理器
func NewSessionManager() *SessionManager {
	return &SessionManager{
		sessions:          make(map[string]*TunnelSession),
		byCode:            make(map[string]*TunnelSession),
		byClientID:        make(map[string]*TunnelSession),
		byConnID:          make(map[string]*TunnelSession),
		sessionCountPerIP: make(map[string]int),
	}
}

// CreateSession 创建会话。返回 (session, error)；超出 per-IP 或全局活跃会话上限时返回 error。
// 调用方须在锁外提取 Share IP 并传入 shareIP，避免锁内调用 Conn（可能阻塞）。
func (sm *SessionManager) CreateSession(code string, share *ClientConn, ttl time.Duration, clientID, shareIP string, maxPerIP, maxTotal int) (*TunnelSession, error) {
	return sm.createSession(code, share, ttl, clientID, shareIP, maxPerIP, maxTotal, true)
}

// createPendingSession 供 Server 注册流程使用；调用 MarkShareReady 前 Help 不得 Join。
func (sm *SessionManager) createPendingSession(code string, share *ClientConn, ttl time.Duration, clientID, shareIP string, maxPerIP, maxTotal int) (*TunnelSession, error) {
	return sm.createSession(code, share, ttl, clientID, shareIP, maxPerIP, maxTotal, false)
}

func (sm *SessionManager) createSession(code string, share *ClientConn, ttl time.Duration, clientID, shareIP string, maxPerIP, maxTotal int, shareReady bool) (*TunnelSession, error) {
	return sm.createSessionOpt(code, share, ttl, clientID, shareIP, maxPerIP, maxTotal, shareReady, false)
}

// createPendingSessionExact 用调用方指定的码建会话（share 请求复用上次的码）：码已被其他有效会话
// 占用时返回 ErrCodeTaken，不覆盖；占着该码的是已过期且无 share 的残留会话时先回收再建。
// createdAt 非零时作为会话的原始签发时间（持有证明还原，复用不得重置 max-age 计时）；零值取当前时间。
func (sm *SessionManager) createPendingSessionExact(code string, share *ClientConn, ttl time.Duration, clientID, shareIP string, maxPerIP, maxTotal int, createdAt time.Time) (*TunnelSession, error) {
	return sm.createSessionOptAt(code, share, ttl, clientID, shareIP, maxPerIP, maxTotal, false, true, createdAt)
}

func (sm *SessionManager) createSessionOpt(code string, share *ClientConn, ttl time.Duration, clientID, shareIP string, maxPerIP, maxTotal int, shareReady, exact bool) (*TunnelSession, error) {
	return sm.createSessionOptAt(code, share, ttl, clientID, shareIP, maxPerIP, maxTotal, shareReady, exact, time.Time{})
}

func (sm *SessionManager) createSessionOptAt(code string, share *ClientConn, ttl time.Duration, clientID, shareIP string, maxPerIP, maxTotal int, shareReady, exact bool, createdAt time.Time) (*TunnelSession, error) {
	sm.mu.Lock()
	if sm.closing {
		sm.mu.Unlock()
		return nil, ErrSessionClosing
	}

	// 回收残留会话产生的会话事件：须在 sm.mu 之外投递，故各出口解锁后统一补发。
	var reclaimEvent *relayext.SessionEventData
	if exact {
		if prev, taken := sm.byCode[code]; taken {
			if prev.Share == nil && sm.expiredLocked(prev, time.Now()) {
				_, _, reclaimEvent, _ = sm.deleteSessionLocked(prev.ID, prev, "expired", time.Now().Unix())
			} else {
				sm.mu.Unlock()
				return nil, ErrCodeTaken
			}
		}
	}

	// 活跃会话上限检查
	total := len(sm.sessions)
	if total >= maxTotal {
		sm.mu.Unlock()
		sm.recordSession(reclaimEvent)
		return nil, errors.New("max total sessions reached")
	}
	if shareIP != "" && maxPerIP > 0 {
		perIP := sm.sessionCountPerIP[shareIP]
		if perIP >= maxPerIP {
			sm.mu.Unlock()
			sm.recordSession(reclaimEvent)
			return nil, errors.New("max sessions per IP reached")
		}
	}

	now := time.Now()
	// 唯一性由插入点保证，而不是靠"128 bit 不会撞"这句断言：sessions/byCode/byConnID
	// 三张表都是覆盖写，一旦撞键就是把另一条在线会话悄悄挤掉，没有任何日志。
	sessionID := generateSessionID()
	for {
		if _, taken := sm.sessions[sessionID]; !taken {
			break
		}
		log.Printf("Session ID collision on %s, regenerating", sessionID)
		sessionID = generateSessionID()
	}
	if prev, taken := sm.byCode[code]; taken {
		// --no-auth 下 code 是固定常量，后注册顶掉前一个是已知限制（见 proto.NoAuthCode
		// 的注释）。但至少要留一行日志，否则被顶掉的那端只会表现为莫名其妙的 invalid code。
		log.Printf("Session code %s already registered (session %s), overwriting with %s",
			code, prev.ID, sessionID)
	}
	created := now
	if !createdAt.IsZero() {
		created = createdAt
	}
	session := &TunnelSession{
		ID:          sessionID,
		Code:        code,
		Share:       share,
		CreatedAt:   created,
		ExpiresAt:   now.Add(ttl),
		ClientID:    clientID,
		CreatorIP:   shareIP,
		countedByIP: shareIP != "" && maxPerIP > 0,
		shareReady:  shareReady,
		// 会话事件：revision 从 1 起（created 就是第一条）；协助码只在创建时算一次指纹，
		// 事件里只出现指纹、不出现明文。
		eventRevision: 1,
		codeFP:        logger.CodeFingerprint(code),
		eventShareIP:  rawClientIP(share, shareIP),
	}
	if share != nil {
		session.eventShareHost = share.Host
		session.eventShareVersion = share.Version
	}
	if sm.countTraffic {
		session.traffic = &trafficCounters{}
	}

	sm.sessions[session.ID] = session
	sm.byCode[code] = session
	if clientID != "" {
		sm.byClientID[clientID] = session
	}
	if share != nil {
		sm.byConnID[share.ID] = session
	}
	// 计数：仅 Share 端 IP 计入（Help 可能很多，Share 是会话拥有者）
	if session.countedByIP {
		sm.sessionCountPerIP[shareIP]++
	}
	event := sm.sessionEventLocked(session, relayext.SessionKindCreated, nil)
	sm.mu.Unlock()
	sm.recordSession(reclaimEvent)
	sm.recordSession(event)
	return session, nil
}

// GetSessionByCode 通过协助码获取会话
func (sm *SessionManager) GetSessionByCode(code string) (*TunnelSession, error) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	session, exists := sm.byCode[code]
	if !exists {
		return nil, ErrCodeInvalid
	}
	if sm.expiredLocked(session, time.Now()) {
		return nil, ErrCodeExpired
	}
	if session.closed {
		return nil, ErrSessionNotFound
	}
	return session, nil
}

// GetSessionByClientID 通过客户端ID获取未过期的会话
func (sm *SessionManager) GetSessionByClientID(clientID string) (*TunnelSession, bool) {
	if clientID == "" {
		return nil, false
	}

	sm.mu.RLock()
	defer sm.mu.RUnlock()

	session, exists := sm.byClientID[clientID]
	if !exists {
		return nil, false
	}
	if sm.expiredLocked(session, time.Now()) || session.closed {
		return nil, false
	}
	return session, true
}

// ReuseSessionResult 是 ClientID 复用完成后的不可变快照。
type ReuseSessionResult struct {
	SessionID string
	Code      string
	ExpiresAt time.Time
	// CreatedAt 会话原始签发时间（复用不重置），用于重新签发复用令牌。
	CreatedAt time.Time
	// ReportedExpiry 应告知 share 的到期时刻（见 stickyExpiryLocked，零值=无固定到期）。
	ReportedExpiry time.Time
	OldShare       *ClientConn
	OldHelp        *ClientConn
	// KeptHelp 非 nil 时配对被保留了下来（见 keepHelpLocked），此时 OldHelp 为 nil：
	// 不要通知它重新加入。
	KeptHelp *ClientConn

	// Conflict 为 true 时（此时 ok=false）表示同 ClientID 的另一个进程正在线且两边在
	// 互踢：会话未做任何改动，调用方应拒绝新来者，且【不得】另建会话。
	// OnlineVersion/OnlineHost 是在线那个 share 的快照，用于提示用户是哪个进程。
	Conflict      bool
	OnlineVersion string
	OnlineHost    string
}

// ReuseSessionByClientID 原子查询并复用会话。调用方只能使用返回快照，不能持有内部 session 指针。
func (sm *SessionManager) ReuseSessionByClientID(clientID string, newShare *ClientConn, supportsSticky ...bool) (*ReuseSessionResult, bool) {
	sticky := len(supportsSticky) > 0 && supportsSticky[0]
	return sm.reuseSessionByClientID(clientID, newShare, sticky)
}

func (sm *SessionManager) reuseSessionByClientID(clientID string, newShare *ClientConn, supportsSticky bool) (*ReuseSessionResult, bool) {
	if clientID == "" {
		return nil, false
	}

	sm.mu.Lock()

	session, exists := sm.byClientID[clientID]
	if !exists {
		sm.mu.Unlock()
		return nil, false
	}
	now := time.Now()
	if sm.expiredLocked(session, now) || session.closed {
		sm.mu.Unlock()
		return nil, false
	}

	// 顶掉一个「仍在线」的 share：单进程重连时旧连接通常已断（relay 先收到 FIN、
	// Share 已被置 nil），只有半开连接才会走到这里，短时间内反复发生基本只可能是两个
	// 进程（如旧版 share 没退出又起了新版）在抢同一 ClientID——彼此顶掉、立刻重连，
	// 形成无退避的建连风暴，足以触发 fail2ban 封掉整个出口 IP。
	// 识别后进入冷却期：保留在线的那个，拒绝后来者。被拒者的 register 失败会走客户端
	// 的指数退避（旧版客户端同样如此），风暴随之平息。
	if old := session.Share; old != nil && old != newShare {
		if now.Before(session.conflictUntil) {
			session.conflictUntil = now.Add(shareConflictCooldown)
			result := conflictResult(session)
			sm.mu.Unlock()
			return result, false
		}
		session.liveReplaces = recordLiveReplace(session.liveReplaces, now)
		if len(session.liveReplaces) > shareConflictMaxReplaces {
			session.liveReplaces = nil
			session.conflictUntil = now.Add(shareConflictCooldown)
			log.Printf("Share client_id conflict detected in session %s: online share %s (version: %s) kept, newcomer rejected", session.ID, old.ID, old.Version)
			result := conflictResult(session)
			sm.mu.Unlock()
			return result, false
		}
	}

	keep := keepHelpLocked(session, newShare)
	result := &ReuseSessionResult{
		SessionID: session.ID,
		Code:      session.Code,
		ExpiresAt: session.ExpiresAt,
		CreatedAt: session.CreatedAt,
		OldShare:  session.Share,
	}
	if keep {
		result.KeptHelp = session.Help
	} else {
		result.OldHelp = session.Help
	}
	result.ReportedExpiry = sm.stickyExpiryLocked(session, supportsSticky, sm.reconnectGrace)

	if session.Share != nil {
		session.Share.dgramPeer.Store(nil)
		delete(sm.byConnID, session.Share.ID)
	}
	if !keep {
		if session.Help != nil {
			session.Help.dgramPeer.Store(nil)
			delete(sm.byConnID, session.Help.ID)
		}
		if session.helpDisconnectTimer != nil {
			session.helpDisconnectTimer.Stop()
			session.helpDisconnectTimer = nil
		}
		session.Help = nil
		session.pendingHelpID = ""
	}
	session.Share = newShare
	syncSessionDgramPeersLocked(session)
	// 端点地址是上一代连接通过 STUN/PeerAddrAdvertise 发布的身份凭据，不能跨
	// 网络复用到新 Share。否则旧端点可以在新会话重新激活前抢先注册 UDP relay。
	session.SharePublicAddr = ""
	session.SharePrivateAddr = ""
	session.ShareNATType = ""
	session.HelpPublicAddr = ""
	session.HelpPrivateAddr = ""
	session.HelpNATType = ""
	session.ShareSTUN, session.ShareSTUNMs = "", 0
	session.HelpSTUN, session.HelpSTUNMs = "", 0
	session.SharePublicGuessed, session.HelpPublicGuessed = false, false
	// share 换代：上一代数据面与配对时段作废；会话事件里的 share 身份换成新连接（保持真实来源 IP）。
	span := deactivateDataPlaneLocked(session, "share_replaced", time.Now().Unix())
	session.eventShareIP = rawClientIP(newShare, "")
	session.eventShareHost = newShare.Host
	session.eventShareVersion = newShare.Version
	session.advertEvents = 0
	session.shareReady = false
	sm.byConnID[newShare.ID] = session

	session.eventRevision++
	event := sm.sessionEventLocked(session, relayext.SessionKindReused, span)
	sm.mu.Unlock()
	sm.recordSession(event)
	return result, true
}

// maxKeepHelpLen RegisterRequest.KeepHelp 的长度上限。合法值是 helpTag（26 个字符），
// 超长的当作没声明，不存进连接状态。
const maxKeepHelpLen = 64

// keepHelpLocked share 重连复用会话时，是否保留现有的协助端配对。调用方须持 sm.mu。
//
// 只在 share 明确声明了「我和这个协助端连接之间的 P2P 直连一直通着」（keepHelp 等于它
// 收到的 SessionReady.HelpTag），且这个协助端连接仍在线（没在断连去抖中）、没被别人替换时
// 才保留。此时踢掉它没有任何好处：工具调用正走着 P2P，它重新加入还得再证明一遍身份。
//
// 必须核对是哪一个连接，不能只看「有协助端在线」：share 掉线前后可能已经换了人（新协助端
// 在旧的断连去抖窗口内加入，而那条 SessionReady 没送到 share），这时 share 的直连属于旧
// 协助端，保留配对就成了把新协助端配给一条它不知道的隧道。
func keepHelpLocked(session *TunnelSession, newShare *ClientConn) bool {
	help := session.Help
	return newShare.keepHelp != "" && help != nil && session.pendingHelpID == "" &&
		help.helpTag == newShare.keepHelp
}

func conflictResult(session *TunnelSession) *ReuseSessionResult {
	return &ReuseSessionResult{
		SessionID:     session.ID,
		Conflict:      true,
		OnlineVersion: session.Share.Version,
		OnlineHost:    session.Share.Host,
	}
}

// recordLiveReplace 追加一次顶替记录，丢弃窗口外的旧记录，并把长度封顶在
// shareConflictMaxReplaces+1，防止单个会话的记录无限增长。
func recordLiveReplace(times []time.Time, now time.Time) []time.Time {
	cutoff := now.Add(-shareConflictWindow)
	kept := times[:0]
	for _, t := range times {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	kept = append(kept, now)
	if over := len(kept) - (shareConflictMaxReplaces + 1); over > 0 {
		kept = kept[over:]
	}
	return kept
}

// MarkShareReady 在 RegisterResponse 写出后发布 Share。expectedShareID 防并发复用误发布旧连接。
func (sm *SessionManager) MarkShareReady(sessionID, expectedShareID string) bool {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	session, ok := sm.sessions[sessionID]
	if !ok || session.closed || session.Share == nil || session.Share.ID != expectedShareID {
		return false
	}
	session.shareReady = true
	return true
}

// JoinSessionResult 是 Join 写入 Help 后的不可变 Share 快照。
type JoinSessionResult struct {
	SessionID    string
	Share        *ClientConn
	ShareID      string
	ShareVersion string
	ShareHost    string
}

// JoinSession 协助端加入会话。
func (sm *SessionManager) JoinSession(code string, help *ClientConn) (*JoinSessionResult, error) {
	sm.mu.Lock()

	if sm.closing {
		sm.mu.Unlock()
		return nil, ErrSessionClosing
	}

	session, exists := sm.byCode[code]
	if !exists {
		sm.mu.Unlock()
		return nil, ErrCodeInvalid
	}
	if sm.expiredLocked(session, time.Now()) {
		sm.mu.Unlock()
		return nil, ErrCodeExpired
	}
	if session.closed {
		sm.mu.Unlock()
		return nil, ErrSessionNotFound
	}
	// 如果当前 Help 正在 pending 断连中，允许新 Help 替换
	if session.Help != nil && session.pendingHelpID == "" {
		sm.mu.Unlock()
		return nil, ErrSessionHasHelper
	}
	if session.Share == nil || !session.shareReady {
		sm.mu.Unlock()
		return nil, ErrSessionNotFound
	}

	// 取消挂起的断连计时器
	if session.helpDisconnectTimer != nil {
		session.helpDisconnectTimer.Stop()
		session.helpDisconnectTimer = nil
		session.pendingHelpID = ""
		log.Printf("Help disconnect debounce cancelled for session %s (new help joined)", session.ID)
	}

	if session.Help != nil {
		session.Help.dgramPeer.Store(nil)
		delete(sm.byConnID, session.Help.ID)
	}
	session.Help = help
	syncSessionDgramPeersLocked(session)
	// 新 help 的地址通告等它自己上报。不清空的话 UDP 中继仍把上一位 help 的 IP 当作会话成员，
	// 同网判断也会拿它的内网地址去算。
	session.HelpPublicAddr, session.HelpPrivateAddr, session.HelpNATType = "", "", ""
	// STUN 来源与推测标志同样等新 help 自己上报，不能把上一位 help 的记到它头上。
	session.HelpSTUN, session.HelpSTUNMs = "", 0
	session.HelpPublicGuessed = false
	// help 换代：上一代数据面与配对时段作废；会话事件里的 help 身份换成新连接。
	span := deactivateDataPlaneLocked(session, "help_gone", time.Now().Unix())
	session.eventHelpIP = rawClientIP(help, "")
	session.eventHelpHost = help.Host
	session.eventHelpVersion = help.Version
	session.eventJoinCount++
	session.advertEvents = 0
	sm.byConnID[help.ID] = session

	session.eventRevision++
	event := sm.sessionEventLocked(session, relayext.SessionKindJoined, span)
	sm.mu.Unlock()
	sm.recordSession(event)
	return &JoinSessionResult{
		SessionID:    session.ID,
		Share:        session.Share,
		ShareID:      session.Share.ID,
		ShareVersion: session.Share.Version,
		ShareHost:    session.Share.Host,
	}, nil
}

// HelperHost 返回指定协助码当前协助端的来源 IP；不存在或协助端处于待断开（可被顶替）
// 时返回 ok=false。调用方只用它判断「同源地址再次加入」，不对外暴露。
func (sm *SessionManager) HelperHost(code string) (string, bool) {
	sm.mu.RLock()
	session, exists := sm.byCode[code]
	var help *ClientConn
	if exists && session.Help != nil && session.pendingHelpID == "" {
		help = session.Help
	}
	sm.mu.RUnlock()
	if help == nil {
		return "", false
	}
	// RemoteAddr 在连接生命周期内不变，放到锁外读取，避免与所有会话读路径互斥。
	return clientHost(help), true
}

// RollbackJoin 回滚 JoinSession 的副作用：清除 session.Help 绑定。
// 用于 ActivateDataPlane 失败后清理已绑定的 Help，避免留下不一致状态。
func (sm *SessionManager) RollbackJoin(sessionID string, helpID string) {
	sm.mu.Lock()

	session, exists := sm.sessions[sessionID]
	if !exists {
		sm.mu.Unlock()
		return
	}
	// 只清除与预期 helpID 匹配的 Help（避免误清已被新 Join 替换的 Help）
	if session.Help != nil && session.Help.ID == helpID {
		session.Help.dgramPeer.Store(nil)
		delete(sm.byConnID, helpID)
		session.Help = nil
		syncSessionDgramPeersLocked(session)
		span := deactivateDataPlaneLocked(session, "help_gone", time.Now().Unix())
		session.eventRevision++
		event := sm.sessionEventLocked(session, relayext.SessionKindDeactivated, span)
		sm.mu.Unlock()
		sm.recordSession(event)
		return
	}
	sm.mu.Unlock()
}

// ActivateDataPlane 在调用方已失效旧 UDP relay entry 后，重新确认会话仍为期望的
// Share/Help 配对且无 pending 断连，然后标记数据面就绪。必须「先失效旧 entry，再激活」。
// 返回 false 表示激活窗口内会话状态已变化，调用方应放弃本次配对。
func (sm *SessionManager) ActivateDataPlane(sessionID, expectedShareID, expectedHelpID string) bool {
	sm.mu.Lock()

	session, ok := sm.sessions[sessionID]
	if !ok || session.closed {
		sm.mu.Unlock()
		return false
	}
	if session.Share == nil || session.Help == nil {
		sm.mu.Unlock()
		return false
	}
	if session.Share.ID != expectedShareID || session.Help.ID != expectedHelpID {
		sm.mu.Unlock()
		return false
	}
	if session.pendingHelpID != "" {
		sm.mu.Unlock()
		return false
	}
	session.dataPlaneReady = true
	// 当前配对时段开始；上一代连接的 P2P 上报不作数，等这一代重新上报。
	session.activeSince = time.Now().Unix()
	session.activeShareID = expectedShareID
	session.activeHelpID = expectedHelpID
	session.activeP2PTS = nil
	session.activeP2PPath = ""
	session.activeP2PUDP = 0

	session.eventRevision++
	span := &relayext.SpanRecord{SessionID: session.ID, ActiveTS: session.activeSince, ShareConnID: expectedShareID, HelpConnID: expectedHelpID}
	event := sm.sessionEventLocked(session, relayext.SessionKindActivated, span)
	sm.mu.Unlock()
	sm.recordSession(event)
	return true
}

// IsPaired 报告会话当前是否仍由这一对连接配对（未关闭、share 与 help 未换、help 无待定断连）。
func (sm *SessionManager) IsPaired(sessionID, shareID, helpID string) bool {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	session, ok := sm.sessions[sessionID]
	return ok && !session.closed && session.Share != nil && session.Help != nil &&
		session.Share.ID == shareID && session.Help.ID == helpID && session.pendingHelpID == ""
}

// IsActiveDataSession 报告某会话的数据面（UDP relay）当前是否就绪，供 STUN relay 层做准入校验。
// 只有控制面两端在线、无 pending 断连且已 ActivateDataPlane 时才返回 true。
func (sm *SessionManager) IsActiveDataSession(sessionID string) bool {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	session, ok := sm.sessions[sessionID]
	if !ok {
		return false
	}
	return !session.closed &&
		session.Share != nil &&
		session.shareReady &&
		session.Help != nil &&
		session.pendingHelpID == "" &&
		session.dataPlaneReady
}

// IsActiveDataSource 在 IsActiveDataSession 之上追加来源校验：srcIP 必须是该会话某一端
// 已知的地址。供 STUN/UDP relay 做准入。
//
// 为什么需要：只问「会话是否活跃」等于把 UDP relay 的槽位做成先到先得——任何拿到
// sessionID 的第三方抢先发一个包就能占住一端，之后合法端的数据全被转给它（中间人），
// 或者占满两槽把会话变黑洞。sessionID 会被主动喷洒到对端公网 IP 的一批端口上，并非秘密。
//
// 只比 IP 不比端口：对称 NAT 下每个目的地对应不同的外部端口，45f72ff 里「按 IP 重匹配、
// 更新端口」正是为此而加，比端口会把它打回原形。收紧到 IP 已经挡掉全部离路径攻击者，
// 剩下的同 IP（同一 NAT 出口）攻击面需要 relay-token 才能覆盖，那要改 relay 头部格式。
func (sm *SessionManager) IsActiveDataSource(sessionID string, srcIP net.IP) bool {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	session, ok := sm.sessions[sessionID]
	if !ok {
		return false
	}
	if session.closed ||
		session.Share == nil || !session.shareReady ||
		session.Help == nil || session.pendingHelpID != "" ||
		!session.dataPlaneReady {
		return false
	}
	if srcIP == nil {
		return false
	}
	return sessionKnowsIPLocked(session, srcIP)
}

// sessionKnowsIPLocked 判断 srcIP 是否属于会话任一端。调用方须持 sm.mu（读锁即可）。
//
// 三个来源都算数：STUN 反射得到的公网地址、对端自报的私网地址（两端同 LAN 时 relay
// 看到的就是它），以及 relay 自己观测到的 TCP 源 IP。最后一个不依赖对端自报，是通告
// 尚未到达时唯一可用的凭据，handlePeerAddrAdvertise 的公网地址回退用的也是它。
func sessionKnowsIPLocked(session *TunnelSession, srcIP net.IP) bool {
	candidates := []string{
		session.SharePublicAddr, session.SharePrivateAddr,
		session.HelpPublicAddr, session.HelpPrivateAddr,
	}
	if session.Share != nil && session.Share.Conn != nil {
		candidates = append(candidates, session.Share.Conn.RemoteAddr())
	}
	if session.Help != nil && session.Help.Conn != nil {
		candidates = append(candidates, session.Help.Conn.RemoteAddr())
	}
	for _, c := range candidates {
		if hostMatchesIP(c, srcIP) {
			return true
		}
	}
	return false
}

// hostMatchesIP 比较 "host:port"（或裸 host）里的 IP 与 srcIP。解析不出 IP 的一律不匹配：
// 通告字段是对端自报的，允许域名只会把校验变成可绕过的摆设。
func hostMatchesIP(hostPort string, srcIP net.IP) bool {
	if hostPort == "" {
		return false
	}
	host, _, err := net.SplitHostPort(hostPort)
	if err != nil {
		host = hostPort
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.Equal(srcIP)
}

// decrementSessionCountLocked 减少 shareIP 的会话计数。调用方须持 sm.mu。
func (sm *SessionManager) decrementSessionCountLocked(shareIP string) {
	if shareIP == "" {
		return
	}
	if cur, ok := sm.sessionCountPerIP[shareIP]; ok {
		if cur <= 1 {
			delete(sm.sessionCountPerIP, shareIP)
		} else {
			sm.sessionCountPerIP[shareIP] = cur - 1
		}
	}
}

// deleteSessionLocked 从所有索引移除 session，并且只释放一次配额；同时结束会话：数据面
// 退出就绪、填 closedTS/closeReason、产出 closed 会话事件（调用方解锁后投递）。
// 调用方须持 sm.mu。
func (sm *SessionManager) deleteSessionLocked(sessionID string, expected *TunnelSession, reason string, now int64) (share, help *ClientConn, event *relayext.SessionEventData, deleted bool) {
	session, ok := sm.sessions[sessionID]
	if !ok || session != expected {
		return nil, nil, nil, false
	}
	span := deactivateDataPlaneLocked(session, reason, now)
	session.closed = true
	session.eventClosedTS = &now
	session.eventCloseReason = reason
	session.eventRevision++
	event = sm.sessionEventLocked(session, relayext.SessionKindClosed, span)
	if session.helpDisconnectTimer != nil {
		session.helpDisconnectTimer.Stop()
		session.helpDisconnectTimer = nil
	}
	if session.Share != nil {
		share = session.Share
		share.dgramPeer.Store(nil)
		if sm.byConnID[share.ID] == session {
			delete(sm.byConnID, share.ID)
		}
	}
	if session.Help != nil {
		help = session.Help
		help.dgramPeer.Store(nil)
		if sm.byConnID[help.ID] == session {
			delete(sm.byConnID, help.ID)
		}
	}
	delete(sm.sessions, sessionID)
	if sm.trackRetired && session.traffic != nil {
		b := session.traffic.load()
		sm.retiredTraffic = append(sm.retiredTraffic, relayext.SessionTraffic{SessionID: session.ID,
			Bytes: relayext.TrafficBytes{TCPUp: b.TCPUp, TCPDown: b.TCPDown, UDPUp: b.UDPUp, UDPDown: b.UDPDown}})
	}
	if sm.byCode[session.Code] == session {
		delete(sm.byCode, session.Code)
	}
	if session.ClientID != "" && sm.byClientID[session.ClientID] == session {
		delete(sm.byClientID, session.ClientID)
	}
	if session.countedByIP {
		sm.decrementSessionCountLocked(session.CreatorIP)
		session.countedByIP = false
	}
	return share, help, event, true
}

// CloseSession 关闭会话
func (sm *SessionManager) CloseSession(sessionID string) {
	sm.mu.Lock()
	session := sm.sessions[sessionID]
	share, help, event, _ := sm.deleteSessionLocked(sessionID, session, "expired", time.Now().Unix())
	sm.mu.Unlock()
	sm.recordSession(event)
	if share != nil && share.Conn != nil {
		share.Conn.Close()
	}
	if help != nil && help.Conn != nil {
		help.Conn.Close()
	}
}

// closingActive 报告是否处于关停排空：置位后不再接受新会话与新 join，Server 的
// registerClient 以此拒绝新登记。
func (sm *SessionManager) closingActive() bool {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.closing
}

// Shutdown 进入关停排空：置位 closing（此后新会话、新 join、新连接登记一律拒绝），
// 并结束、删除所有会话——各产出一条 closed（close_reason="shutdown"）的最终事件
// （由调用方随 FinalBatch 直写）、摘除码映射、停掉断连计时器、留下流量最终值。返回
// 仍在会话中的客户端连接（由调用方统一关闭）与被删除的会话 ID（调用方据此失效
// UDP relay entry）。只应被 Server 的关停流程调用；未登记排空的关停不会走到这里，
// closing 恒为 false，对外行为与现在相同。会话已删，连接关闭后 serveConn 的清理
// 路径查不到会话，自然跳过各自的记账。
func (sm *SessionManager) Shutdown(now int64) (clients []*ClientConn, sessionIDs []string, finalEvents []relayext.SessionEventData) {
	sm.mu.Lock()
	sm.closing = true
	clients = make([]*ClientConn, 0, 2*len(sm.sessions))
	sessionIDs = make([]string, 0, len(sm.sessions))
	finalEvents = make([]relayext.SessionEventData, 0, len(sm.sessions))
	for id, session := range sm.sessions {
		share, help, event, deleted := sm.deleteSessionLocked(id, session, "shutdown", now)
		if !deleted {
			continue
		}
		sessionIDs = append(sessionIDs, id)
		finalEvents = append(finalEvents, *event)
		if share != nil {
			clients = append(clients, share)
		}
		if help != nil {
			clients = append(clients, help)
		}
	}
	sm.mu.Unlock()
	return clients, sessionIDs, finalEvents
}

// GetActiveSessions 获取活跃会话数
func (sm *SessionManager) GetActiveSessions() int {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return len(sm.sessions)
}

// DisconnectResult contains info about a disconnected client's session
type DisconnectResult struct {
	PeerToNotify *ClientConn // The other side to notify (if any)
	SessionID    string
	WasShare     bool // true if the disconnected client was the share side
	// ResetDataPlane 为 true 时，调用方须在 SessionManager 解锁后失效 SessionID 的 UDP relay entry。
	ResetDataPlane bool
}

// DisconnectClient clears a client from its session when the connection drops.
// For help clients: clears session.Help so a new helper can rejoin.
// For share clients: returns the help client so the server can notify it.
func (sm *SessionManager) DisconnectClient(clientID string) *DisconnectResult {
	sm.mu.Lock()

	session := sm.byConnID[clientID]
	if session == nil {
		sm.mu.Unlock()
		return nil
	}
	if session.Help != nil && session.Help.ID == clientID {
		delete(sm.byConnID, clientID)
		session.Help.dgramPeer.Store(nil)
		// 数据面立即失效：Help 断连后旧 UDP relay 状态不得在去抖窗口内残留。
		// P2P 上报属于这一代连接：断开即作废，不留到下一次换代才清。
		span := deactivateDataPlaneLocked(session, "help_gone", time.Now().Unix())
		// 宽限必须在去抖开始时就生效：过了原 TTL 的会话码映射已删，若等去抖回调再恢复，
		// 去抖本该兜住的秒级抖动反而用原码回不来。
		if session.Share != nil {
			sm.graceAfterInUseLocked(session, time.Now())
		}
		session.eventRevision++
		event := sm.sessionEventLocked(session, relayext.SessionKindDeactivated, span)
		// Help 断连去抖：延迟 5 秒再清除，防止网络抖动导致不必要的重连
		session.pendingHelpID = clientID
		syncSessionDgramPeersLocked(session)
		session.helpDisconnectTimer = time.AfterFunc(helpDisconnectDebounce, func() {
			sm.mu.Lock()
			var share *ClientConn
			if session.Help != nil && session.Help.ID == session.pendingHelpID {
				session.Help.dgramPeer.Store(nil)
				session.Help = nil
				session.pendingHelpID = ""
				syncSessionDgramPeersLocked(session)
				// 去抖窗口过完仍没等回协助端，这才是真断开：把 share 从「等隧道数据」
				// 里叫醒，否则它会一直挂在读上，直到 2 分钟读超时或会话过期才回过神。
				share = session.Share
				log.Printf("Cleared helper from session %s (after debounce)", session.ID)
			}
			sm.mu.Unlock()
			// 通知必须在锁外：sendMsg 是带 30s 超时的同步网络写，攥着 sm.mu 写等于
			// 让一个慢读客户端冻住整张会话表。
			if share != nil && sm.onHelpCleared != nil {
				sm.onHelpCleared(share)
			}
		})
		log.Printf("Help disconnect debounce started for session %s (%s)", session.ID, helpDisconnectDebounce)
		result := &DisconnectResult{SessionID: session.ID, ResetDataPlane: true}
		sm.mu.Unlock()
		sm.recordSession(event)
		return result
	}
	if session.Share != nil && session.Share.ID == clientID {
		delete(sm.byConnID, clientID)
		session.Share.dgramPeer.Store(nil)
		// 数据面先失效再清 Share；调用方解锁后失效旧 UDP entry。
		span := deactivateDataPlaneLocked(session, "share_gone", time.Now().Unix())
		session.shareReady = false
		help := session.Help
		if help != nil || sm.sticky {
			// sticky：无论有没有 help，share 掉线都按「掉线时刻 + 宽限」保留码，宽限内同 ClientID 重连复用原码。
			sm.graceAfterInUseLocked(session, time.Now())
		}
		session.Share = nil
		syncSessionDgramPeersLocked(session)
		// 在线者真正离开：互踢已经结束（被顶掉一方的断开在上面 byConnID 查不到，走不到
		// 这里），清掉冲突状态。否则接管者在冷却期内遇到一次半开重连会被误判为冲突，
		// 直到读超时清掉死连接前都注册不上。
		session.liveReplaces = nil
		session.conflictUntil = time.Time{}
		session.eventRevision++
		event := sm.sessionEventLocked(session, relayext.SessionKindDeactivated, span)
		log.Printf("Share disconnected from session %s", session.ID)
		result := &DisconnectResult{
			PeerToNotify:   help, // 可能为 nil
			SessionID:      session.ID,
			WasShare:       true,
			ResetDataPlane: true,
		}
		sm.mu.Unlock()
		sm.recordSession(event)
		return result
	}
	sm.mu.Unlock()
	return nil
}

// graceAfterInUseLocked 在使用中会话（share、help 都在）发生断开时调用：保证码在断开后
// 至少还有一个 reconnectGrace（有效期取 max(原值, now+reconnectGrace)），并恢复码映射。
// 原 TTL 之内断开同样顺延——用户要的是「断开后这段时间码不变」，不是「生成后这段时间」；
// 续期只发生在真有人连着用的会话上。使用中的会话过了原 TTL 只删码映射不清理（见
// CleanupExpired），没有这一步的话任何一端抖断一下，下一轮清理就会删掉会话，重连只能
// 拿到新码。码映射只在空闲时恢复：no-auth 下码恒为 NoAuthCode，不能抢别的会话的条目。
// 调用方须持 sm.mu。
func (sm *SessionManager) graceAfterInUseLocked(session *TunnelSession, now time.Time) {
	if sm.reconnectGrace <= 0 || session.closed {
		return
	}
	if sm.pastMaxAgeLocked(session, now) {
		return // 已超绝对寿命上限：不再续命
	}
	if until := now.Add(sm.reconnectGrace); sm.sticky || until.After(session.ExpiresAt) {
		// sticky 下 ExpiresAt 只在 share 离线时有意义，直接按掉线时刻重置；legacy 只增不减。
		session.ExpiresAt = until
	}
	if _, taken := sm.byCode[session.Code]; !taken {
		sm.byCode[session.Code] = session
	}
	log.Printf("Session %s in use disconnected, code kept until %s", session.ID, session.ExpiresAt.Format(time.RFC3339))
}

// CleanupExpired 清理过期会话
// 如果会话有活跃的 help 连接（正在使用中），跳过清理，只移除协助码映射防止新连接加入
func (sm *SessionManager) CleanupExpired() []string {
	sm.mu.Lock()

	now := time.Now()
	var expired []string
	var toClose []*ClientConn
	var events []*relayext.SessionEventData
	for id, session := range sm.sessions {
		if sm.expiredLocked(session, now) {
			// 移除协助码映射，防止新的 help 通过过期码加入。
			// 与 deleteSessionLocked 一致做指针复核：no-auth 下 code 恒为 NoAuthCode，
			// 后注册的 B 会顶掉 A 在 byCode 里的映射，此时 A 过期若无条件 delete，
			// 抹掉的其实是指向 B 的条目——B 在线且未过期却从此 ErrCodeInvalid，且无日志可循。
			if sm.byCode[session.Code] == session {
				delete(sm.byCode, session.Code)
			}

			// 如果会话正在使用中（share 和 help 都在），保持连接
			if session.Share != nil && session.Help != nil {
				continue
			}

			share, help, event, deleted := sm.deleteSessionLocked(id, session, "expired", now.Unix())
			if deleted {
				expired = append(expired, id)
				events = append(events, event)
				if share != nil {
					toClose = append(toClose, share)
				}
				if help != nil {
					toClose = append(toClose, help)
				}
			}
		}
	}
	sm.mu.Unlock()
	for _, event := range events {
		sm.recordSession(event)
	}
	for _, client := range toClose {
		if client.Conn != nil {
			client.Conn.Close()
		}
	}
	return expired
}

// generateSessionID 生成会话ID。保留时间戳段便于排障，随机段是 128 bit（见 idRandomBytes）。
func generateSessionID() string {
	return "ses_" + time.Now().Format("20060102150405") + "_" + randomToken(idRandomBytes)
}

// PeerAddrUpdate contains the result of a peer address update
type PeerAddrUpdate struct {
	Peer        *ClientConn
	IsShareSide bool
	SameNetwork bool   // 两端是否在同一网络
	NATType     string // 本端 NAT 类型（透传给对端）
}

// UpdatePeerAddr 记录一端的地址通告（公网/内网地址、NAT 类型，以及已由调用方校验过的
// 实际采用 STUN 服务器与发现耗时；publicGuessed 表示公网地址是 relay 按 TCP 来源 IP 推测的），
// 返回需要转告的对端信息。
func (sm *SessionManager) UpdatePeerAddr(clientID string, publicAddr, privateAddr, natType, stunServer string, stunMs int64, publicGuessed bool) *PeerAddrUpdate {
	sm.mu.Lock()

	session := sm.byConnID[clientID]
	if session == nil {
		sm.mu.Unlock()
		return nil
	}
	var result *PeerAddrUpdate
	changed := false
	if session.Share != nil && session.Share.ID == clientID {
		changed = session.ShareNATType != natType || session.ShareSTUN != stunServer
		session.SharePublicAddr = publicAddr
		session.SharePrivateAddr = privateAddr
		session.ShareNATType = natType
		session.ShareSTUN, session.ShareSTUNMs = stunServer, stunMs
		session.SharePublicGuessed = publicGuessed
		if session.Help != nil {
			sameNet := detectSameNetwork(
				session.Share.Conn.RemoteAddr(), session.Help.Conn.RemoteAddr(),
				session.SharePrivateAddr, session.HelpPrivateAddr,
			)
			result = &PeerAddrUpdate{Peer: session.Help, IsShareSide: true, SameNetwork: sameNet, NATType: natType}
		}
	} else if session.Help != nil && session.Help.ID == clientID {
		changed = session.HelpNATType != natType || session.HelpSTUN != stunServer
		session.HelpPublicAddr = publicAddr
		session.HelpPrivateAddr = privateAddr
		session.HelpNATType = natType
		session.HelpSTUN, session.HelpSTUNMs = stunServer, stunMs
		session.HelpPublicGuessed = publicGuessed
		if session.Share != nil {
			sameNet := detectSameNetwork(
				session.Share.Conn.RemoteAddr(), session.Help.Conn.RemoteAddr(),
				session.SharePrivateAddr, session.HelpPrivateAddr,
			)
			result = &PeerAddrUpdate{Peer: session.Share, IsShareSide: false, SameNetwork: sameNet, NATType: natType}
		}
	} else {
		sm.mu.Unlock()
		return nil
	}
	// 地址通告由客户端控制、可以反复发：NAT/STUN 有变化才算「状态变化」发事件，且每代
	// 有条数上限，超限后只更新内存，随下一次会话事件一并带出。
	var event *relayext.SessionEventData
	if changed && session.advertEvents < maxAdvertSessionEvents {
		session.advertEvents++
		session.eventRevision++
		event = sm.sessionEventLocked(session, relayext.SessionKindAddr, nil)
	}
	sm.mu.Unlock()
	sm.recordSession(event)
	return result
}

// detectSameNetwork 检测两端是否在同一网络：只认同一公网出口 IP（同一 NAT 后面）。
//
// 客户端收到 same_network=true 会走 LAN 快速通道：只打私网地址、跳过公网打洞、端口预测和
// UDP 中继（旧版客户端同样如此），所以这里宁可漏判也不能误判。曾经「私网 IP 同 /16」也算
// 同网，但企业内网、跨地域办公室普遍复用 10.x / 172.16.x 段（实测苏州 10.11.115.x 与合肥
// 10.11.24.x 出口不同、私网互不可达），误判后连公网打洞的机会都没了。私网同段由客户端
// 自行判断，只用来加快私网打洞，不跳过公网（见 p2p.planHolePunch）。
// sharePrivate / helpPrivate 保留在签名里供调用方原样传入，当前不参与判定。
func detectSameNetwork(shareRemote, helpRemote string, sharePrivate, helpPrivate string) bool {
	shareHost, _, _ := net.SplitHostPort(shareRemote)
	helpHost, _, _ := net.SplitHostPort(helpRemote)
	return shareHost != "" && shareHost == helpHost
}

// FindPeer finds the paired client for a given client ID
func (sm *SessionManager) FindPeer(clientID string) *ClientConn {
	sm.mu.RLock()
	defer sm.mu.RUnlock()

	session := sm.byConnID[clientID]
	if session == nil {
		return nil
	}
	if session.Share != nil && session.Share.ID == clientID {
		return session.Help
	}
	if session.Help != nil && session.Help.ID == clientID {
		return session.Share
	}
	return nil
}

// p2pLeaseDuration P2P 租约有效期：share 心跳每 30s 上报一次，租约设为 2 分钟
// （约 4 个心跳间隔），允许丢 1-2 拍心跳后仍保持 P2P 状态，之后自动失效。
const p2pLeaseDuration = 2 * time.Minute

// UpdateP2PStatus 更新会话的 P2P 租约。由 register / heartbeat 处理路径调用，
// alive 是 share 端报告的 P2P 隧道是否存活。按墙钟（now.Unix()）记账。
// 只有该会话当前 share 连接的上报生效：byConnID 里也登记着协助端连接，
// 被顶替的旧 share 连接的迟到上报同样不得当作现役 share 的状态。
func (sm *SessionManager) UpdateP2PStatus(shareConnID string, alive bool, now time.Time) {
	sm.mu.Lock()
	session := sm.byConnID[shareConnID]
	if session == nil || session.Share == nil || session.Share.ID != shareConnID {
		sm.mu.Unlock()
		return
	}
	nowUnix := now.Unix()
	if alive {
		if !session.p2pAlive || nowUnix > session.p2pLeaseExp {
			// 首次报告存活，或租约已过期后重新存活：起始时间重新计，
			// 不沿用上一段早已失效的直连时间。
			session.p2pSince = nowUnix
		}
		session.p2pAlive = true
		session.p2pLastReport = nowUnix
		session.p2pLeaseExp = nowUnix + int64(p2pLeaseDuration.Seconds())
		session.p2pReportedBy = shareConnID
	} else {
		// share 报告 P2P 已断开：立即清租约，快照不再显示 P2P。
		session.p2pAlive = false
		session.p2pLeaseExp = 0
		// 断开上报同样记账到本代连接：换代后旧代的 reportedBy 残留会让直连判定
		// 把本代的诚实上报当成「从未上报」，退回旧推断逃过中继计时。
		session.p2pReportedBy = shareConnID
	}
	// 事件的版本号递增点：租约变化并入下一次会话事件（本函数不单独发事件）。
	session.eventRevision++
	sm.mu.Unlock()
}

// p2pInferUDPBytes 旧客户端不报路径时，首次上报 P2P 之后 relay 又为该会话中转的 UDP 达到
// 这个量就判为 UDP 中继。直连打通后两端不再经 relay 的 UDP 端口发包，上报之后只剩确认包和
// 另一端收尾的少量中继测试包（远小于 4KB）；真走 UDP 中继时光保活几分钟就超过它，传点东西
// 更是立刻超过。（打洞阶段在上报之前发的中继测试包可达十几 KB，但它们在基线 activeP2PUDP
// 里，不计入。）
const p2pInferUDPBytes = 4 * 1024

// p2pPathLocked 返回当前 P2P 隧道的路径：客户端上报了就用上报值，否则按 relay 自己中转的 UDP
// 推断（见 p2pInferUDPBytes）；无法判断返回空。调用方持有 sm.mu。
func (session *TunnelSession) p2pPathLocked() string {
	if session.activeP2PPath != "" {
		return session.activeP2PPath
	}
	// 当前这对连接还没上报 p2p_connected 就没有基线：会话累计的 UDP（如上一代打洞时的中继
	// 测试包）不能拿来推断。没开启计数时累计恒为 0，不会推断。
	if session.activeP2PTS == nil {
		return ""
	}
	if session.traffic.load().udpTotal() >= session.activeP2PUDP+p2pInferUDPBytes {
		return proto.P2PPathUDPRelay
	}
	return ""
}

// SessionRelayState 查询指定配对是否仍活跃，以及当前是否处于 P2P 直连状态。
// 活跃含两种形态：数据面就绪的常规配对，与 share 重连保留协助端的配对（数据面不复活，
// 只剩直连与其断开后的 TCP 控制隧道回落，见 ReuseSessionResult.KeptHelp）。
func (sm *SessionManager) SessionRelayState(sessionID, shareID, helpID string) (active bool, p2pDirect bool) {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	session := sm.sessions[sessionID]
	if session == nil || session.pendingHelpID != "" {
		return false, false
	}
	if session.Share == nil || session.Help == nil ||
		session.Share.ID != shareID || session.Help.ID != helpID {
		return false, false
	}
	return true, session.p2pDirectLocked(time.Now().Unix())
}

// p2pDirectLocked 当前这对连接是否正走 P2P 直连。调用方须持 sm.mu。
//   - kept-help 配对（数据面未复活）：本代 share 上报过 P2P 状态（v1.4.0+ 注册/心跳带
//     p2p_alive）时以租约为准，直连断开（p2p_alive=false）或 share 失联（租约过期）
//     都视为回落中继；没有上报能力（v1.3.x）时只能信任注册时「直连一直通着」的声明
//     （声明本身也是自报的软约束，协议上无法对老版本做持续校验），无法感知中途断开。
//   - 常规配对：这一代必须有 p2p_connected 上报才谈得上直连；share 上报过状态时再以
//     租约校验（这一代 p2p_connected 之前、租约残留期间不得按直连豁免计时）；
//     没上报能力的维持原推断。
//
// udp_relay 路径的数据面仍经 relay 中转，一律不算直连。
func (session *TunnelSession) p2pDirectLocked(nowUnix int64) bool {
	if session.p2pPathLocked() == proto.P2PPathUDPRelay {
		return false
	}
	leaseValid := session.p2pReportedBy == session.Share.ID &&
		session.p2pAlive && nowUnix <= session.p2pLeaseExp
	if !session.dataPlaneReady {
		if session.p2pReportedBy == session.Share.ID {
			return leaseValid
		}
		return true
	}
	if session.activeP2PTS == nil {
		return false
	}
	if session.p2pReportedBy == session.Share.ID {
		return leaseValid
	}
	return true
}

// MarkP2PConnected 记录当前这对连接里有一端报告打通了 P2P 隧道。path 为已校验的路径
// （proto.P2PPath*，旧客户端为空）。首次上报定下 P2P 时间；之后的上报只在路径仍未知时补上
// 路径，已知路径不改写。当前配对不再有效（数据面未就绪、协助端在断线防抖中、或上报者不在这对
// 连接里）时忽略：换代后旧一代迟到的上报不得当作这一代的 P2P。
func (sm *SessionManager) MarkP2PConnected(clientID string, now int64, path string) {
	sm.mu.Lock()
	session := sm.byConnID[clientID]
	if session == nil || !session.dataPlaneReady || session.pendingHelpID != "" {
		sm.mu.Unlock()
		return
	}
	if session.Share == nil || session.Help == nil ||
		(clientID != session.Share.ID && clientID != session.Help.ID) {
		sm.mu.Unlock()
		return
	}
	if session.activeP2PTS != nil {
		if session.activeP2PPath != "" || path == "" {
			sm.mu.Unlock()
			return
		}
		session.activeP2PPath = path
	} else {
		session.activeP2PTS = &now
		session.activeP2PPath = path
		// 推断基线：上报之前已中转的 UDP（打洞阶段的中继测试包）不计入；没有计数器时为 0。
		session.activeP2PUDP = session.traffic.load().udpTotal()
	}

	session.eventRevision++
	span := &relayext.SpanRecord{
		SessionID:   session.ID,
		ActiveTS:    session.activeSince,
		P2PTS:       session.activeP2PTS,
		P2PPath:     session.activeP2PPath,
		ShareConnID: session.activeShareID,
		HelpConnID:  session.activeHelpID,
	}
	event := sm.sessionEventLocked(session, relayext.SessionKindP2P, span)
	sm.mu.Unlock()
	sm.recordSession(event)
}

func randomString(n int) string {
	const charset = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, n)
	for i := range b {
		num, err := rand.Int(rand.Reader, big.NewInt(int64(len(charset))))
		if err != nil {
			panic("crypto/rand failed: " + err.Error())
		}
		b[i] = charset[num.Int64()]
	}
	return string(b)
}

// idRandomBytes 连接 ID / 会话 ID 随机部分的字节数。
//
// 这两个 ID 不只是日志标识：连接 ID 是 byConnID 的唯一路由键（FindPeer/UpdatePeerAddr
// 全靠它决定把 tunnel_data、tool_resp 投给谁），会话 ID 还兼作 P2P 打洞与 UDP relay 的
// 准入凭据。原先的 randomString(6)/randomString(8) 只有 36^6≈2^31 / 36^8≈2^41，碰撞后
// 两条互不相干的会话会共用一个路由键，数据被投错人。128 bit 把碰撞从"打满几小时就有
// 期望命中"变成不可能。
const idRandomBytes = 16

// randomToken 返回 n 字节 crypto/rand 的小写 base32（无填充）。
// base32 而非 hex：同样的熵少 20% 字符，且字符集与既有 ID 一样是小写字母数字。
func randomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("crypto/rand failed: " + err.Error())
	}
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
}

// maxAdvertSessionEvents 限制每代会话（share 复用或新 help 加入即换代）由地址通告触发的
// 会话事件条数。通告由客户端控制、可以反复发：正常会话两端各一两次，超过上限后只更新
// 内存，状态随下一次会话事件一并带出。
const maxAdvertSessionEvents = 8

// deactivateDataPlaneLocked 数据面退出就绪（断连、换代、回滚、删除）的唯一入口：置回
// 未就绪、结束当前配对时段并清掉这一代连接的 P2P 上报。dataPlaneReady 曾为 true 且存在
// 配对时段时返回已结束的时段（随会话事件投递），否则返回 nil。调用方须持 sm.mu。
func deactivateDataPlaneLocked(session *TunnelSession, reason string, now int64) *relayext.SpanRecord {
	if session == nil {
		return nil
	}
	wasReady := session.dataPlaneReady
	session.dataPlaneReady = false
	if !wasReady || session.activeSince == 0 {
		session.activeSince = 0
		session.activeShareID, session.activeHelpID = "", ""
		session.activeP2PTS = nil
		session.activeP2PPath, session.activeP2PUDP = "", 0
		return nil
	}
	span := &relayext.SpanRecord{
		SessionID:      session.ID,
		ActiveTS:       session.activeSince,
		DeactiveTS:     &now,
		DeactiveReason: reason,
		P2PTS:          session.activeP2PTS,
		P2PPath:        session.activeP2PPath,
		ShareConnID:    session.activeShareID,
		HelpConnID:     session.activeHelpID,
	}
	session.activeSince = 0
	session.activeShareID, session.activeHelpID = "", ""
	session.activeP2PTS = nil
	session.activeP2PPath, session.activeP2PUDP = "", 0
	return span
}

// sessionEventLocked 构造会话当前状态的整份事件（在 sm.mu 内构造）。kind 是本次变化的
// 类型；span 为 nil 表示本次变化没有配对时段信息。shareID/helpID 按 byConnID 复核：
// 已从表中摘除（断开、被顶替）的连接不再计入。
func (sm *SessionManager) sessionEventLocked(session *TunnelSession, kind string, span *relayext.SpanRecord) *relayext.SessionEventData {
	if session == nil {
		return nil
	}
	shareID, helpID := "", ""
	if session.Share != nil && sm.byConnID[session.Share.ID] == session {
		shareID = session.Share.ID
	}
	if session.Help != nil && sm.byConnID[session.Help.ID] == session {
		helpID = session.Help.ID
	}
	var bytes *relayext.TrafficBytes
	if session.traffic != nil {
		b := session.traffic.load()
		bytes = &relayext.TrafficBytes{TCPUp: b.TCPUp, TCPDown: b.TCPDown, UDPUp: b.UDPUp, UDPDown: b.UDPDown}
	}
	return &relayext.SessionEventData{
		Kind: kind,
		Session: relayext.SessionRecord{
			SessionID:     session.ID,
			CodeFP:        session.codeFP,
			CreatedTS:     session.CreatedAt.Unix(),
			ClosedTS:      session.eventClosedTS,
			CloseReason:   session.eventCloseReason,
			ShareConnID:   shareID,
			HelpConnID:    helpID,
			Revision:      session.eventRevision,
			ShareIP:       session.eventShareIP,
			ShareClientID: session.ClientID,
			ShareHost:     session.eventShareHost,
			ShareVersion:  session.eventShareVersion,
			ShareNAT:      session.ShareNATType,
			HelpIP:        session.eventHelpIP,
			HelpHost:      session.eventHelpHost,
			HelpVersion:   session.eventHelpVersion,
			HelpNAT:       session.HelpNATType,
			ShareSTUN:     session.ShareSTUN,
			HelpSTUN:      session.HelpSTUN,
			JoinCount:     session.eventJoinCount,
			Bytes:         bytes,
		},
		Span: span,
	}
}

// recordSession 在 sm.mu 之外投递一条会话事件；nil 直接忽略。投递口未装配（扩展接口
// 未开启）时是空操作。
func (sm *SessionManager) recordSession(event *relayext.SessionEventData) {
	if event == nil {
		return
	}
	if sm.emitSession != nil {
		sm.emitSession(*event)
	}
}
