package relay

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/remote-assist/tool/internal/crypto"
	"github.com/remote-assist/tool/internal/directory"
	"github.com/remote-assist/tool/internal/logger"
	"github.com/remote-assist/tool/internal/p2p"
	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/quictransport"
	"github.com/remote-assist/tool/internal/ratelimit"
	"github.com/remote-assist/tool/internal/relay/blocklist"
	"github.com/remote-assist/tool/pkg/relayext"
)

// 服务端加固默认值（防资源耗尽型 DoS / slowloris / 超大消息）
const (
	// maxMessageSize 单条消息上限。最大单条来自 read_file 响应：单次最多 1 MiB 原始字节
	// (readFileMaxChunk)，内层 JSON 把 []byte base64(×4/3)，AEADSealJSON 再对整段密文
	// base64(×4/3) 二次膨胀 ≈ 1.86 MiB + 信封；与 MCP 端 scanner 上限对齐取 4 MiB（约 2x 余量）。
	// 注意：maxMessageSize 与 readFileMaxChunk 强耦合，调大任一方需同步复核另一方。
	maxMessageSize = 4 << 20 // 4 MiB
	// readIdleTimeout 读空闲超时。客户端每 30s 发心跳，2 分钟（≈4 个心跳周期）内
	// 无任何消息即判定为僵尸 / slowloris 连接并断开。
	readIdleTimeout = 2 * time.Minute
	// writeTimeout 单次写超时，挡写端 slowloris：对端慢读撑满发送缓冲会让 Write 无限
	// 阻塞、卡死转发方的读循环 goroutine；超时即按失败关闭连接。
	writeTimeout = 30 * time.Second
	// maxConnsTotal 全局并发连接数上限。
	maxConnsTotal = 2000
	// maxConnsPerIP 单 IP 并发连接数上限，挡住单机海量建连。公网 relay 下企业出口/CGNAT
	// 会让多用户共用同一源 IP，故放宽到 128（全局 DoS 由 maxConnsTotal 兜底），避免误伤共享 NAT。
	maxConnsPerIP = 128

	// maxJoinFailures 单连接 Join 失败（含限流拒绝）达到此次数后关闭连接，挡协助码枚举爆破。
	maxJoinFailures = 5

	// Join 尝试限流：per-IP 挡连接循环爆破，global 兜底保护 relay。数值取宽松默认，
	// 正常协助端每会话只 Join 一次；共享 NAT 由 burst 提供余量，LAN/NoAuth 可整体旁路。
	joinRatePerIP   = 5
	joinBurstPerIP  = 20
	joinRateGlobal  = 200
	joinBurstGlobal = 400

	// rejectAuditSampleN 限流拒绝的审计日志采样率：每 N 次写一条，避免攻击下刷爆日志。
	rejectAuditSampleN = 1000

	// 拒绝原因观测（G13）默认值：5 分钟窗口内单一原因达到 200 次即告警。取保守值，
	// 正常协助流量几乎不会触发；真被枚举/爆破时能及早出现在告警日志里。只告警不封禁。
	rejectWindowSecondsDefault        = 300
	rejectReasonAlarmThresholdDefault = 200

	// Create(注册)尝试限流：挡高频注册、会话创建爆破。
	createRatePerIP   = 2
	createBurstPerIP  = 10
	createRateGlobal  = 100
	createBurstGlobal = 200

	// 活跃会话数上限：防单 IP 或全局会话耗尽。
	maxActiveSessionsPerIP = 10
	maxActiveSessionsTotal = 5000

	// Heartbeat 限流：防心跳风暴（客户端正常 30s 一次，允许一定突发）
	heartbeatRatePerIP   = 10  // 每秒 10 次（正常是 0.033 次/秒）
	heartbeatBurstPerIP  = 20  // 允许突发 20 次
	heartbeatRateGlobal  = 500 // 全局每秒 500 次
	heartbeatBurstGlobal = 1000

	// Tunnel data 限流：防数据洪水（单位：消息数/秒，不是字节数）
	tunnelDataRatePerConn  = 100  // 单连接每秒 100 条消息
	tunnelDataBurstPerConn = 200  // 允许突发 200 条
	tunnelDataRateGlobal   = 5000 // 全局每秒 5000 条消息
	tunnelDataBurstGlobal  = 10000

	// 工具通道限流：单位是 KiB/s，按 payload 实际大小计费。
	//
	// 为什么不能沿用 Tunnel data 那套"条数/秒"：exec stream=true 的 chunkSink 是管道读到
	// 多少发多少（单帧上限 32 KiB），cat 一个大日志轻松超过 100 帧/秒——按条数限流会把
	// 一次完全正常的输出判成洪水。按字节算才对得上"占用了多少带宽"这件事。
	//
	// toolMinFrameCostKiB 是每帧的最低计费：按字节计费之后，海量小帧的字节数很低，
	// 但每帧都是一次 JSON 解析 + 转发，CPU 开销与大小无关。给个地板价把帧率一起压住
	// （16 MiB/s ÷ 16 KiB = 1024 帧/秒，远高于任何正常用法，也远低于洪水）。
	toolRateKiBPerConn  = 16384  // 单连接 16 MiB/s
	toolBurstKiBPerConn = 32768  // 允许突发 32 MiB
	toolRateKiBGlobal   = 131072 // 全局 128 MiB/s
	toolBurstKiBGlobal  = 262144 // 允许突发 256 MiB
	toolMinFrameCostKiB = 16     // 每帧地板价

	// 工具通道超速时读循环最多让路多久。单帧最大 4 MiB、速率 16 MiB/s，补满一帧只要
	// 250ms，所以正常情况永远碰不到这个上限——它只是防"限额配得离谱"时无限等待。
	toolThrottleMaxWait = 2 * time.Second
	toolThrottleStep    = 20 * time.Millisecond

	// 低频控制消息限流：PeerAddrAdvertise / P2PConnected。
	controlRatePerConn  = 2
	controlBurstPerConn = 5
	controlRateGlobal   = 1000
	controlBurstGlobal  = 2000

	// tlsHandshakeTimeout 显式 TLS 握手的超时。握手失败要单独计入黑名单（tls_handshake），
	// 不能再像以前那样混在读循环的 Read error 里；超时给足慢链路余量。
	tlsHandshakeTimeout = 30 * time.Second
)

// 限流器 idle 参数
const (
	limiterIdle    = 10 * time.Minute
	limiterMaxKeys = 8192
)

// Config 服务器配置
type Config struct {
	ListenAddr  string
	TLSCertFile string
	TLSKeyFile  string
	// CodeTTL 默认 30m。sticky 模式（默认）下它是「share 掉线后码的保留宽限」，share 在线期间码一直有效；
	// LegacyCodeExpiry=true 时恢复旧语义：从签发起算的硬 TTL。
	CodeTTL time.Duration
	// CodeMaxAge >0 给码设绝对寿命上限（从签发起算，share 在线也到期）；0=不限（默认）。legacy 模式忽略。
	CodeMaxAge time.Duration
	// StateDir 非空时把复用令牌的签名密钥落盘（文件 reuse-secret），relay 重启后原持有者仍能凭令牌取回原码。
	// 空（默认）= 密钥只在内存，relay 重启后不允许任何 request_code 复用（所有 share 拿新码）：
	// 无状态可验证时宁可换码，也不让第三方凭泄露的码抢占。
	StateDir string
	// LegacyCodeExpiry 关闭「码在 share 在线期间恒定有效」，回到纯 TTL 过期。
	LegacyCodeExpiry bool
	CodeLength       int
	AuditLogFile     string
	UseTLS           bool
	STUNListenAddr   string // STUN server listen address (empty to disable)
	// QUICListenAddr 额外在 UDP 上监听 QUIC（空=关闭）。TCP 被丢弃回程时给新版客户端兜底，
	// 必须同时开 TLS。通常与 ListenAddr 同端口号（如 :8443），客户端不需要额外配置。
	QUICListenAddr string
	NoAuth         bool // true: use fixed proto.NoAuthCode instead of random code generation (LAN-only, no auth)
	// DisableSourceIPLimits 旁路所有按来源 IP 计费的限制（零值=启用，安全默认）。
	// 仅用于无法恢复真实源 IP 的 SNAT 部署；per-connection 与 global 限制始终生效。
	DisableSourceIPLimits bool
	// AggregateIPv6Limits 把按来源计费的限流键从 IPv6 地址换成它的 /64 前缀，
	// 阻止同一个 /64 内轮换地址绕过连接数/速率/并发会话限制。默认关闭：
	// 合并计数会让共享同一 /64 的无关用户互相拖累，须由运维确认后显式开启。
	// 只影响 IPv6；IPv4 与特殊前缀（Teredo/NAT64/链路本地）行为不变。
	AggregateIPv6Limits bool
	Limits              Limits
	// Blocklist 内置 IP 黑名单（nil = 停用）。DisableSourceIPLimits 时强制停用：源 IP
	// 不可信，封一个等于封全部。
	Blocklist *blocklist.List
	// DeviceBlocklist 设备黑名单（键空间 blocklist.DeviceKeyer；nil = 不按设备计分，join 失败照旧记到 IP）。
	// 随 Blocklist 一起停用：旧版 help 的设备键要用来源 IP，防轮换设备标识的兜底也记在 IP 名单上。
	DeviceBlocklist *blocklist.List
	// BlocklistVerifyAfter 配对持续多久后才把两端记为"成功加入"（授予 7 天握手类计分豁免）。
	// 零值 = 10 分钟。只在测试里调小。
	BlocklistVerifyAfter time.Duration
	// Update 随注册/加入响应下发的新版本软提示；LatestVersion 为空时不下发。
	Update                 proto.UpdateInfo
	UpdateInfoFile         string
	UpdateInfoPollInterval time.Duration
	// ClientUpdateSync 开启客户端版本自动拉取（无看板节点也可独立自动跟踪最新 Release 与 SHA256SUMS）。
	ClientUpdateSync       bool
	ClientUpdateAuto       bool          // 配合 ClientUpdateSync 默认开启 auto_update
	ClientUpdateInterval   time.Duration // 自动拉取间隔（默认 10m）
	ClientUpdateSources    []string      // 自定义上游拉取源列表（空=内置多源回退链）
	clientUpdateHTTPClient *http.Client  // 仅测试注入
	clientUpdateAllowHTTP  bool          // 仅测试注入：允许 httptest http:// 源
	// MinClientVersion 最低推荐客户端版本（空=不启用低版本中继限时）。低于此版本的客户端
	// 首次注册/连接会收到醒目升级提醒；不禁止 P2P，但走中继转发时单次限时 OutdatedRelayLimit
	// （默认 30m），超时主动断开并记入 OutdatedCooldown 冷却。dev 构建默认放行。
	MinClientVersion   string
	OutdatedRelayLimit time.Duration
	// OutdatedCooldown 冷却时长；OutdatedCooldownSet 为 false 时零值走默认 5m，
	// 显式设为 0 或负数表示不冷却（只断开，不限制重连）。
	OutdatedCooldown time.Duration
	// OutdatedCooldownSet 为 true 时 OutdatedCooldown 显式生效（允许 0/负值＝不冷却）；
	// 为 false 时零值走默认 5 分钟。
	OutdatedCooldownSet   bool
	outdatedCheckInterval time.Duration    // 仅测试注入，零值使用默认 10s
	outdatedNow           func() time.Time // 仅测试注入，零值使用 time.Now
	// AdvertiseSTUN 随注册/加入响应下发给新版客户端的 STUN 服务器（host:port，--advertise-stun），
	// 客户端把它们加入公网地址发现的竞速候选。用于本机 3478 对外不通（如云安全组未放行 UDP）
	// 的部署：让客户端改用别处可达的 STUN。为空不下发。
	AdvertiseSTUN []string
	// DirectoryURL 非空时开启节点模式（--directory-url，https）：定时拉取签名节点列表，用本机 TLS 证书指纹在列表里
	// 找到自己，按节点前缀发码、按节点状态接受注册，并把列表转发给声明了能力的客户端。见 directory.go。
	// 要求 StateDir（列表与防回滚状态存在 <StateDir>/directory.json）和 TLS 证书文件，不能与 NoAuth 同用。
	// 为空时行为与没有这个功能时完全一样。
	DirectoryURL string
	// DirectoryRefresh 拉取 DirectoryURL 的间隔，默认 5m，不得小于 1m。
	DirectoryRefresh time.Duration

	// 应急 Web / WSS 入口（可选，默认关闭）：
	//   - EnableWeb：在主 ListenAddr 上同端口识别 HTTP/WSS 请求（无需额外放行端口）；
	//   - WebListenAddr：独立监听 Web/WSS 端口（如 :8444 或 127.0.0.1:8080）；
	//   - WebPlain：仅对 WebListenAddr 生效，明文 HTTP/WS（供 Nginx/Caddy 反代 TLS 终结）；
	//   - WebAssetsDir：可选外部资产目录，优先于内嵌资源提供 remote_help.wasm / wasm_exec.js；
	//   - WebAllowedOrigins：允许跨域连接 /ws 的前端 Origin 白名单（如 Cloudflare Pages 域名，留空则严格同源）。
	EnableWeb         bool
	WebListenAddr     string
	WebPlain          bool
	WebAssetsDir      string
	WebAllowedOrigins []string

	// 以下只供测试注入，零值即生产行为。
	directoryRoots  *directory.Roots // nil = directory.BuiltinRoots()
	directoryNow    func() time.Time // nil = time.Now
	directoryClient *http.Client     // nil = 只跟随 https 跳转的默认客户端
}

// maxAdvertiseSTUN 限制下发条数：每条都会让客户端多开一条 NAT 映射、多发几个包。
const maxAdvertiseSTUN = 4

// ValidateAdvertiseSTUN 校验 --advertise-stun：最多 maxAdvertiseSTUN 项，每项规则与客户端
// 过滤下发列表时相同（p2p.CheckSTUNServer），写了客户端会丢弃的项在启动时就报错。
func ValidateAdvertiseSTUN(servers []string) error {
	if len(servers) > maxAdvertiseSTUN {
		return fmt.Errorf("at most %d STUN servers can be advertised, got %d", maxAdvertiseSTUN, len(servers))
	}
	for _, s := range servers {
		if err := p2p.CheckSTUNServer(s); err != nil {
			return err
		}
	}
	return nil
}

// defaultBlocklistVerifyAfter 配对持续这么久才算"成功客户端"：扫描器拿自己注册的码 join
// 自己可以立刻成功，但要持续占着一个会话 10 分钟的成本高得多。
const defaultBlocklistVerifyAfter = 10 * time.Minute

// Server 中转服务器
type Server struct {
	config     *Config
	sessions   *SessionManager
	codes      *CodeManager
	clients    map[string]*ClientConn
	clientsMu  sync.RWMutex
	stunServer *p2p.STUNServer
	quicAddr   atomic.Value // net.Addr，QUIC 监听地址（未开启为空）
	webAddr    atomic.Value // net.Addr，独立应急 Web/WSS 监听地址（未开启为空）

	connMu    sync.Mutex     // 保护 connTotal / connPerIP
	connTotal int            // 当前全局连接数
	connPerIP map[string]int // 每 IP 当前连接数

	joinLimiterPerIP  *ratelimit.KeyedLimiter // per-IP Join 尝试限流（自带并发安全）
	joinLimiterGlobal *ratelimit.Bucket       // 全局 Join 尝试限流（自带并发安全）
	rejectSampleCtr   uint64                  // 限流拒绝审计采样计数（原子）
	dgramFwd          atomic.Uint64           // 转发的 QUIC 数据报条数（relay 2.0）
	dgramDrop         atomic.Uint64           // 丢弃的 QUIC 数据报条数（超限/无对端/超速等）
	dgramGlobalLim    *dgramGlobalLimiter     // 全局 QUIC 数据报转发限速桶
	// rejectWin 按拒绝原因做内存滑动窗口计数，超阈值只告警不封禁（G13 拒绝原因观测）。
	rejectWin *rejectWindow

	createLimiterPerIP  *ratelimit.KeyedLimiter // per-IP Create(注册)尝试限流
	createLimiterGlobal *ratelimit.Bucket       // 全局 Create 尝试限流

	heartbeatLimiterPerIP  *ratelimit.KeyedLimiter // per-IP Heartbeat 限流
	heartbeatLimiterGlobal *ratelimit.Bucket       // 全局 Heartbeat 限流

	tunnelDataLimiterPerConn *ratelimit.KeyedLimiter // per-connection Tunnel data 限流
	tunnelDataLimiterGlobal  *ratelimit.Bucket       // 全局 Tunnel data 限流
	controlLimiterPerConn    *ratelimit.KeyedLimiter // per-connection 控制消息限流
	controlLimiterGlobal     *ratelimit.Bucket       // 全局控制消息限流
	toolLimiterPerConn       *ratelimit.KeyedLimiter // per-connection 工具通道限流（KiB/s）
	toolLimiterGlobal        *ratelimit.Bucket       // 全局工具通道限流（KiB/s）
	logSampleCtr             uint64                  // TCP 高频拒绝日志采样计数
	blockedSampleCtr         uint64                  // 黑名单拒绝日志独立采样，不污染限流拒绝计数
	p2pSampleCtr             uint64                  // P2P 协商信息独立采样，避免污染拒绝计数
	toolThrottleSampleCtr    uint64                  // 工具通道节流独立采样：节流是背压不是拒绝，同样不该污染拒绝计数
	limits                   Limits
	updateInfoValue          atomic.Value
	updateInfoBase           proto.UpdateInfo
	updateInfoFile           string
	updateInfoPollInterval   time.Duration
	updateInfoFileMu         sync.Mutex
	updateInfoFileState      updateInfoFileState
	clientUpdate             *clientUpdateManager
	// reuse 复用令牌签名器（持有证明），NewServer 装配后只读。
	reuse                *reuseSigner
	outdatedCooldown     *outdatedCooldownTracker
	outdatedCooldownTTL  time.Duration
	outdatedStart        chan struct{} // 首次 StartWithContextReady 时关闭；watcher 在此之后才登记，避免早退
	blocklist            *blocklist.List
	deviceBlocklist      *blocklist.List // 非 nil 时 blocklist 也非 nil
	deviceFallback       deviceFallback
	blocklistVerifyAfter time.Duration
	verifyMu             sync.Mutex
	pendingVerify        map[string]*pendingVerify // sessionID -> 待验证配对
	verifyByConn         map[string]string         // 连接 ID -> 其参与的待验证会话
	listenAddr           atomic.Value              // net.Addr，accept 循环开始前写入
	blockedNotice        chan struct{}             // 给被封 TCP 连接回 alert 的协程名额，见 noticeBlocked
	stopCh               chan struct{}             // 服务停止时关闭，通知后台监督协程（低版本中继计时）退出
	outdatedActive       atomic.Int32              // watcher 生命周期信号量：Add 后必 Done，保证不与 shutdown 竞争
	// connWG 计数在途的连接处理协程：TCP accept 进来的（dispatchConn）、QUIC 接入的
	// （acceptQUICConn）、给被封连接回 alert 的（noticeBlocked）。关停排空时等它们全部
	// 退出，保证之后不再有协程写客户端连接。
	connWG sync.WaitGroup
	// extHost 扩展接口宿主（SetExtHost 登记，Start 前只写）。nil 表示未开启；
	// StartWithContextReady 在全部监听建立后 Open 一次，成功才装配 sink 与关停排空。
	extHost ExtHost
	// trafficReporter 分钟流量采样器：装配点（ExtHost.Open 成功且开了计数）创建，之后只读。
	trafficReporter *trafficReporter
	// eventSink 事件接收端。只在 StartWithContextReady 的装配点（ExtHost.Open 成功后）
	// 写一次，此后只读；写发生在任何会投递事件的协程启动之前，投递点的并发读无竞态。
	eventSink EventSink
	// shutdownHook 关停排空入口，扩展接口 Open 成功后由装配点登记（生产）或测试登记
	// （setShutdownHook）；nil 表示未启用，Serve 收尾不排空，行为与现在相同。final 是
	// 关停时构造的最终事件批次。装配点写、之后只读。
	shutdownHook func(context.Context, FinalBatch)
	// directory 节点模式的列表（--directory-url）；nil 表示未开启，行为与没有这个功能时一样。NewServer 装配后只读。
	directory *nodeDirectory
	// startedAt 是 Server 创建时刻，用于进程指标的 uptime。写一次后只读。
	startedAt time.Time
	// joinPause 暂停新 join 的状态（PauseJoins / ResumeJoins / JoinsPaused），见 join_pause.go。
	joinPause joinPauseState
}

// NewServer 创建服务器
func NewServer(cfg *Config) (*Server, error) {
	if cfg.CodeTTL == 0 {
		cfg.CodeTTL = 30 * time.Minute
	}
	if cfg.CodeLength == 0 {
		cfg.CodeLength = defaultCodeLength
	}
	if cfg.AuditLogFile != "" {
		if err := logger.InitAuditLogger(cfg.AuditLogFile); err != nil {
			log.Printf("Warning: failed to init audit log: %v", err)
		}
	}
	limits := normalizeLimits(cfg.Limits)
	if err := ValidateLimits(limits); err != nil {
		return nil, fmt.Errorf("invalid relay limits: %w", err)
	}
	cfg.Limits = limits
	if cfg.UpdateInfoPollInterval <= 0 {
		cfg.UpdateInfoPollInterval = 5 * time.Second
	}
	if err := ValidateAdvertiseSTUN(cfg.AdvertiseSTUN); err != nil {
		return nil, fmt.Errorf("invalid advertise STUN: %w", err)
	}
	if len(cfg.WebAllowedOrigins) > 0 {
		normalized, err := ValidateWebOrigins(cfg.WebAllowedOrigins)
		if err != nil {
			return nil, fmt.Errorf("invalid web allowed origins: %w", err)
		}
		cfg.WebAllowedOrigins = normalized
	}
	if cfg.UpdateInfoFile != "" && !filepath.IsAbs(cfg.UpdateInfoFile) {
		return nil, fmt.Errorf("update info file must be an absolute path: %s", cfg.UpdateInfoFile)
	}
	signer, err := newReuseSigner(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	var nodeDir *nodeDirectory
	if cfg.DirectoryURL != "" {
		// 在 newReuseSigner 之后：它负责建好 StateDir。
		if nodeDir, err = newNodeDirectory(cfg); err != nil {
			return nil, err
		}
	}
	limiterIdleDuration := time.Duration(limits.LimiterIdleSeconds) * time.Second

	baseUpdate := normalizeUpdateInfo(cfg.Update)
	cfg.Update = baseUpdate
	srv := &Server{
		config:                   cfg,
		sessions:                 NewSessionManager(),
		codes:                    NewCodeManager(cfg.CodeLength),
		clients:                  make(map[string]*ClientConn),
		connPerIP:                make(map[string]int),
		joinLimiterPerIP:         ratelimit.NewKeyedLimiter(limits.JoinRatePerIP, limits.JoinBurstPerIP, limits.LimiterMaxKeys, limiterIdleDuration),
		joinLimiterGlobal:        ratelimit.NewBucket(limits.JoinRateGlobal, limits.JoinBurstGlobal),
		createLimiterPerIP:       ratelimit.NewKeyedLimiter(limits.CreateRatePerIP, limits.CreateBurstPerIP, limits.LimiterMaxKeys, limiterIdleDuration),
		createLimiterGlobal:      ratelimit.NewBucket(limits.CreateRateGlobal, limits.CreateBurstGlobal),
		heartbeatLimiterPerIP:    ratelimit.NewKeyedLimiter(limits.HeartbeatRatePerIP, limits.HeartbeatBurstPerIP, limits.LimiterMaxKeys, limiterIdleDuration),
		heartbeatLimiterGlobal:   ratelimit.NewBucket(limits.HeartbeatRateGlobal, limits.HeartbeatBurstGlobal),
		tunnelDataLimiterPerConn: ratelimit.NewKeyedLimiter(limits.DataRatePerConnection, limits.DataBurstPerConnection, limits.LimiterMaxKeys, limiterIdleDuration),
		tunnelDataLimiterGlobal:  ratelimit.NewBucket(limits.DataRateGlobal, limits.DataBurstGlobal),
		controlLimiterPerConn:    ratelimit.NewKeyedLimiter(limits.ControlRatePerConnection, limits.ControlBurstPerConnection, limits.LimiterMaxKeys, limiterIdleDuration),
		controlLimiterGlobal:     ratelimit.NewBucket(limits.ControlRateGlobal, limits.ControlBurstGlobal),
		toolLimiterPerConn:       ratelimit.NewKeyedLimiter(limits.ToolRateKiBPerConnection, limits.ToolBurstKiBPerConnection, limits.LimiterMaxKeys, limiterIdleDuration),
		toolLimiterGlobal:        ratelimit.NewBucket(limits.ToolRateKiBGlobal, limits.ToolBurstKiBGlobal),
		dgramGlobalLim:           newDgramGlobalLimiter(time.Now()),
		rejectWin:                newRejectWindow(time.Duration(limits.RejectWindowSeconds)*time.Second, limits.RejectReasonAlarmThreshold),
		limits:                   limits,
		updateInfoFile:           cfg.UpdateInfoFile,
		updateInfoPollInterval:   cfg.UpdateInfoPollInterval,
		updateInfoBase:           baseUpdate,
		outdatedCooldown:         newOutdatedCooldownTracker(),
		outdatedCooldownTTL:      outdatedCooldownTTL(cfg),
		outdatedStart:            make(chan struct{}),
		blocklist:                cfg.Blocklist,
		deviceBlocklist:          cfg.DeviceBlocklist,
		blocklistVerifyAfter:     cfg.BlocklistVerifyAfter,
		pendingVerify:            make(map[string]*pendingVerify),
		verifyByConn:             make(map[string]string),
		blockedNotice:            make(chan struct{}, blockedNoticeMax),
		stopCh:                   make(chan struct{}),
	}
	if srv.blocklistVerifyAfter <= 0 {
		srv.blocklistVerifyAfter = defaultBlocklistVerifyAfter
	}
	// 会话事件的 ShareIP / HelpIP 始终保持真实来源 IP（与 SessionView / ConnEventData 同一口径），
	// 不与限流计费键（CreatorIP，开启 IPv6 聚合时为 /64）混用。
	srv.updateInfoValue.Store(baseUpdate)
	if srv.updateInfoFile != "" {
		if err := srv.reloadUpdateInfoFile(); err != nil {
			log.Printf("update info file not loaded: %v (keeping configured announcement)", err)
		}
	}
	srv.clientUpdate = newClientUpdateManager(srv, cfg)
	// Help 去抖计时器真正清掉 Help 槽时，把 share 从「等隧道数据」里叫醒。
	// 复用既有的 PEER_DISCONNECTED 码：share 端 waitAndHandleTunnel 已经认它
	// （share.go 的 MsgError 分支 → ErrPeerDisconnected → Run 打印「协助码仍有效」
	// 并等待新协助端），只是此前 relay 从不在 Help 断连时发，那条路径一直是死代码。
	// 在 Start 之前装好，之后只读不写，无并发。
	srv.sessions.onHelpCleared = srv.notifyShareHelpGone
	srv.sessions.emitSession = srv.emitSession
	// 断线宽限与协助码 TTL 一致：使用中断开后，原码再保留一个 TTL。
	srv.sessions.reconnectGrace = cfg.CodeTTL
	srv.sessions.sticky = !cfg.LegacyCodeExpiry
	srv.sessions.maxAge = cfg.CodeMaxAge
	srv.reuse = signer
	if cfg.Blocklist != nil {
		if cfg.DisableSourceIPLimits {
			// SNAT/负载均衡后所有连接看起来都来自 LB，按源 IP 封禁等于封全部。
			log.Printf("WARNING: IP blocklist disabled: source IP is not trusted (--trust-source-ip=false)")
			srv.blocklist = nil
		} else {
			cfg.Blocklist.SetOnManualBan(srv.closeConnsFromIP)
		}
	}
	if srv.blocklist == nil && srv.deviceBlocklist != nil {
		// 没有 IP 名单就没有兜底：轮换设备标识的爆破谁也封不到。旧版 help 的设备键也要用来源 IP。
		log.Printf("WARNING: device blocklist disabled together with the IP blocklist")
		srv.deviceBlocklist = nil
	}
	if srv.blocklist != nil {
		// 兜底分记在 IP 名单上，零头的过期跟它的计分窗口走：窗口外的零头 IP 名单本来也不会再算。
		srv.deviceFallback.idle = srv.blocklist.Config().Window
	}
	srv.directory = nodeDir
	srv.startedAt = time.Now()
	return srv, nil
}

// notifyShareHelpGone 在 SessionManager 解锁后被调用，可安全做同步网络写。
func (s *Server) notifyShareHelpGone(share *ClientConn) {
	s.sendError(share, proto.ErrCodePeerDisconnected, "协助端已断开连接")
}

// Start starts the server (backward compatible)
func (s *Server) Start() error {
	return s.StartWithContext(context.Background())
}

// StartWithContext starts the server with context for graceful shutdown
func (s *Server) StartWithContext(ctx context.Context) error {
	return s.StartWithContextReady(ctx, nil)
}

// StartWithContextReady starts the server and calls onReady after all listeners
// are established, immediately before the accept loop begins.
func (s *Server) StartWithContextReady(ctx context.Context, onReady func()) error {
	// Start STUN server if configured
	if s.config.STUNListenAddr != "" {
		var err error
		// 注入数据面准入校验：STUN relay 只为控制面就绪的会话创建/刷新 UDP 状态。
		s.stunServer, err = p2p.NewSTUNServerWithValidatorAndLimits(s.config.STUNListenAddr, s.sessions.IsActiveDataSource, s.limits.UDP)
		if err != nil {
			log.Printf("Warning: failed to start STUN server: %v", err)
		} else {
			log.Printf("STUN server listening on %s", s.stunServer.LocalAddr())
			// 只在开启了计数时接入：没开启时 STUN 服务器完全不走计数分支。
			if s.sessions.trafficCountersEnabled() {
				s.stunServer.SetRelayTrafficResolver(s.udpRelaySink)
			}
			defer s.stunServer.Close()
		}
	}

	var listener net.Listener
	var err error
	var tlsConfig *tls.Config

	if s.config.UseTLS && s.config.TLSCertFile != "" && s.config.TLSKeyFile != "" {
		tlsConfig, err = crypto.NewTLSConfig(s.config.TLSCertFile, s.config.TLSKeyFile)
		if err != nil {
			return fmt.Errorf("failed to create TLS config: %w", err)
		}
		listener, err = tls.Listen("tcp", s.config.ListenAddr, tlsConfig)
	} else {
		listener, err = net.Listen("tcp", s.config.ListenAddr)
	}

	if err != nil {
		return err
	}
	// Accept 循环退出（return）后执行；defer 后进先出，QUIC 的收尾 defer 会先于它
	// 关闭 QUIC 并等 serveQUIC 退出。
	defer s.shutdown()

	var qln *quicListener
	var quicDone chan struct{}
	if s.config.QUICListenAddr != "" {
		qln, err = s.listenQUIC(tlsConfig)
		if err != nil {
			listener.Close()
			return fmt.Errorf("failed to start QUIC listener: %w", err)
		}
		s.quicAddr.Store(qln.Addr())
		log.Printf("QUIC listening on %s (udp)", qln.Addr())
		quicDone = make(chan struct{})
		// defer 后进先出：Accept 循环退出后先关 QUIC 并等 serveQUIC 退出，再做后续收尾
		// （shutdown 里的 connWG 排空）。serveQUIC 会 connWG.Add，不能让它与排空并发。
		defer func() {
			qln.Close()
			<-quicDone
		}()
	}

	// 扩展接口装配：TCP 与 QUIC 监听全部成功之后、开始接受任何连接（TCP accept 循环
	// 与 QUIC 的 serveQUIC 都在其后）之前 Open 一次——事件要先于连接产生。Open 成功
	// 才装 sink、启动分钟流量采样并登记关停收尾；未登记宿主或 Open 失败时保持关闭：
	// 不装 sink、不登记关停，行为与没有扩展接口时完全相同。
	if s.extHost != nil {
		if err := s.extHost.Open(ctx); err != nil {
			log.Printf("ext api disabled: %v", err)
		} else {
			s.eventSink = s.extHost.Sink()
			// EnableTrafficCounters 必须 Start 前调用：这里开了计数才装配采样器，之后
			// 新建会话都带计数器。
			if s.sessions.trafficCountersEnabled() {
				s.trafficReporter = newTrafficReporter()
				s.sessions.trackRetired = true
				go s.trafficLoop(ctx)
			}
			s.setShutdownHook(s.extShutdown)
		}
	}
	if quicDone != nil {
		go func() {
			defer close(quicDone)
			s.serveQUIC(ctx, qln)
		}()
	}

	if s.config.WebListenAddr != "" {
		stopWeb, err := s.startWebListener(ctx, tlsConfig)
		if err != nil {
			listener.Close()
			return fmt.Errorf("failed to start web listener: %w", err)
		}
		defer stopWeb()
	}
	if s.config.EnableWeb {
		log.Printf("Emergency Web/WSS enabled on shared listener %s (paths: /, /ws)", s.config.ListenAddr)
	}

	s.listenAddr.Store(listener.Addr())
	log.Printf("Server starting on %s", s.config.ListenAddr)
	log.Printf("Relay limits: %s", s.limits.JSON())
	go s.cleanupLoop(ctx)
	go s.updateInfoLoop(ctx)
	go s.clientUpdate.loop(ctx)
	go s.directoryLoop(ctx)
	// 向低版本中继计时协程发出「服务已启动」信号。必须在进入 Accept 循环前关闭：
	// 之后才可能产生会话，watcher 因此在 shutdown 之前登记，不会与关停竞争。
	close(s.outdatedStart)

	// Close listener when context is cancelled。QUIC 监听由上面的收尾 defer 统一关闭：
	// 它还承担「等 serveQUIC 退出」的职责，不在这里提前关掉了事。
	go func() {
		<-ctx.Done()
		log.Printf("Shutting down server...")
		close(s.stopCh)
		listener.Close()
	}()
	if onReady != nil {
		onReady()
	}

	for {
		conn, err := listener.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				log.Printf("Server stopped")
				return nil
			default:
				log.Printf("Accept error: %v", err)
				continue
			}
		}
		s.dispatchConn(conn)
	}
}

// shutdownTotalDeadline 关停排空的总预算：排空、事件收尾与扩展接口停止的全部工作都要
// 在它之内完成，剩余时间留给进程退出前的名单保存等动作。用 var 只为让测试临时调短；
// 运行期不改。
var shutdownTotalDeadline = 20 * time.Second

// shutdown 在 Accept 循环退出后执行（StartWithContextReady 的 defer，晚于 QUIC 收尾）。
// 未登记关停排空时不做任何事：扩展接口关闭时关停就是「关监听、Serve 返回」，与现在
// 完全相同。
//
// 登记了排空时按固定顺序收尾（任何一步超时都不跳过后续收尾）：
//  1. 置 closing（拒绝新会话、新 join、新登记），结束并删除所有会话（产出各会话的
//     最终事件），失效 UDP relay entry，关闭所有客户端连接；
//  2. 带 deadline 排空 connWG，等在途连接处理协程退出；
//  3. 构造 FinalBatch（各会话最终事件 + 最后不足一分钟的流量样本）交给关停钩子：
//     宿主封口常规投递、排空队列、直写 final、补 dropped、追加 relay_stopping；
//     排空超时后残留协程的迟到投递由宿主按「已封口」计数，不再产生序号。
func (s *Server) shutdown() {
	if s.shutdownHook == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTotalDeadline)
	defer cancel()

	sessions, sessionIDs, finalEvents := s.sessions.Shutdown(time.Now().Unix())
	if s.stunServer != nil {
		for _, id := range sessionIDs {
			s.stunServer.InvalidateRelaySession(id)
		}
	}
	s.closeAllClients(sessions)
	// 等低版本中继计时协程全部退出，保证之后不再有人写客户端连接。
	for s.outdatedActive.Load() > 0 && ctx.Err() == nil {
		time.Sleep(5 * time.Millisecond)
	}
	s.drainConnWG(ctx)
	// 最后不足一分钟的流量样本并入 FinalBatch：直写路径，不占常规投递的队列。
	final := FinalBatch{Sessions: finalEvents, Traffic: s.collectFinalTraffic(time.Now())}
	s.shutdownHook(ctx, final)
}

// closeAllClients 关闭已登记的客户端连接与会话中的连接（两者有交集，重复关闭无害）。
func (s *Server) closeAllClients(inSessions []*ClientConn) {
	s.clientsMu.RLock()
	clients := make([]*ClientConn, 0, len(s.clients)+len(inSessions))
	for _, client := range s.clients {
		clients = append(clients, client)
	}
	s.clientsMu.RUnlock()
	clients = append(clients, inSessions...)
	for _, client := range clients {
		if client != nil && client.Conn != nil {
			_ = client.Conn.Close()
		}
	}
}

// drainConnWG 等待在途连接处理协程退出。超时不无限等：残留协程持有的连接已被关闭，
// 它们的写入只会失败丢弃，收尾照常往下走。
func (s *Server) drainConnWG(ctx context.Context) {
	drained := make(chan struct{})
	go func() {
		s.connWG.Wait()
		close(drained)
	}()
	select {
	case <-drained:
	case <-ctx.Done():
		log.Printf("connection drain did not finish: %v", ctx.Err())
	}
}

// setShutdownHook 登记关停排空钩子：生产在装配点（扩展接口 Open 成功）登记，测试
// 直接登记。必须 Start 前或在装配点（Accept 循环开始前）调用；登记后 Accept 循环退出的
// 收尾会执行关停排空，未登记则完全不排空。
func (s *Server) setShutdownHook(hook func(context.Context, FinalBatch)) {
	s.shutdownHook = hook
}

// dispatchConn 处理 TCP Accept 到的连接。QUIC 的对应入口是 acceptQUICConn：两者占连接
// 名额的时机不同（QUIC 要先占名额再等流），但黑名单、连接名额一样不少，之后都汇入 serveConn。
func (s *Server) dispatchConn(conn net.Conn) {
	// 黑名单准入：在任何握手/读取之前同步查表（O(1) 读锁），被封交给 rejectBlocked
	// （TLS 端口回 access_denied alert，明文端口直接关闭）。
	if s.blocklist != nil && !s.blocklist.CheckAccept(remoteHost(conn)) {
		s.rejectBlocked(conn)
		return
	}
	// Add 在 accept 循环（父协程）里做，Done 在连接处理退出时做；Accept 循环退出后不再
	// 有 Add，关停排空的 Wait 才安全。
	s.connWG.Add(1)
	go func() {
		defer s.connWG.Done()
		s.handleConn(conn)
	}()
}

// QUICAddr 返回 QUIC 实际监听地址（未开启或尚未启动时为 nil），供测试拿到随机端口。
func (s *Server) QUICAddr() net.Addr {
	if a, ok := s.quicAddr.Load().(net.Addr); ok {
		return a
	}
	return nil
}

// remoteHost 取连接对端 IP（去端口）。
func remoteHost(conn net.Conn) string {
	addr := conn.RemoteAddr().String()
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return host
}

// rejectBlocked 拒绝被黑名单拦下的 TCP 连接。故意不打 "New connection" 日志（否则又会喂给
// fail2ban 之类按日志行数封禁的规则），拒绝日志独立采样。TLS 端口上回「访问受限」alert 的
// 活交给 noticeBlocked 在后台做，accept 循环不等；接不了的立即静默关闭。
func (s *Server) rejectBlocked(conn net.Conn) {
	s.recordBlocked(remoteHost(conn))
	if !s.noticeBlocked(conn) {
		_ = conn.Close()
	}
}

// recordBlocked 记一次黑名单拒绝（连接结果事件 + 采样日志），TCP 与 QUIC 共用。
func (s *Server) recordBlocked(host string) {
	s.emitConn(host, relayext.ConnOutcomeRejected, "blocked")
	s.noteReject("blocked")
	n := atomic.AddUint64(&s.blockedSampleCtr, 1)
	if sampleHit(n, s.limits.RejectAuditSampleEvery) {
		log.Printf("Connection rejected from %s: IP is blocklisted (blocked_sample_total=%d, sample_every=%d)", host, n, s.limits.RejectAuditSampleEvery)
	}
}

// flagViolation 向黑名单上报一次异常行为（各类事件的分值见 blocklist.Kind 与 kindWeight）。
func (s *Server) flagViolation(client *ClientConn, kind blocklist.Kind, detail string) {
	if s.blocklist == nil || client == nil {
		return
	}
	ip := client.remoteIP
	if ip == "" {
		ip = clientHost(client)
	}
	s.flagViolationIP(ip, kind, detail)
}

func (s *Server) flagViolationIP(ip string, kind blocklist.Kind, detail string) {
	if s.blocklist == nil {
		return
	}
	if s.blocklist.RecordViolation(ip, kind, detail) {
		log.Printf("IP %s auto-banned by blocklist (last violation: %s/%s)", ip, kind, detail)
	}
}

// observeClient 记录一次成功注册/加入，供识别该 IP 背后是不是自己人。
//
// verified：配对（help 持有效协助码加入 share）持续了 blocklistVerifyAfter 且两端不在同一个键下，
// 见 scheduleVerifyPairing。注册不需要任何凭据，仅注册或刚加入的观察只做识别展示，不授予计分豁免。
func (s *Server) observeClient(client *ClientConn, role string, verified bool) {
	if s.blocklist == nil || client == nil {
		return
	}
	ip := client.remoteIP
	if ip == "" {
		ip = clientHost(client)
	}
	s.blocklist.ObserveClient(ip, blocklist.ClientInfo{Role: role, Version: client.Version, Host: client.Host, ClientID: client.ClientID, Verified: verified})
}

// scheduleVerifyPairing 配对持续 blocklistVerifyAfter 后，若仍是同一对连接，把两端记为成功客户端
// （授予"近期成功加入"豁免、判定显示已配对）。
//
// 自配对不授予：share 与 help 在同一个键（IPv4 地址 / IPv6 /64）下时，扫描器用自己注册的码加入自己
// 就能两端都"成功"，白嫖 7 天豁免。正常协助两端几乎总在不同出口；同一出口下的真实用户仍可通过
// 白名单放行。
func (s *Server) scheduleVerifyPairing(sessionID string, share, help *ClientConn) {
	if s.blocklist == nil || share == nil || help == nil {
		return
	}
	shareIP, helpIP := clientIP(share), clientIP(help)
	shareKey, err1 := blocklist.KeyOf(shareIP)
	helpKey, err2 := blocklist.KeyOf(helpIP)
	if err1 != nil || err2 != nil || shareKey == helpKey {
		s.cancelVerifyPairing(sessionID) // 换成了自配对的 help：旧的待验证也作废
		return
	}
	// 闭包只捕获值，不持有 *ClientConn：连接断开后其 TLS 缓冲、发送通道不被计时器延长寿命。
	shareInfo := blocklist.ClientInfo{Role: connStateShare, Version: share.Version, Host: share.Host, ClientID: share.ClientID, Verified: true}
	helpInfo := blocklist.ClientInfo{Role: connStateHelp, Version: help.Version, Host: help.Host, ClientID: help.ClientID, Verified: true}
	shareID, helpID := share.ID, help.ID
	pv := &pendingVerify{shareID: shareID, helpID: helpID}
	pv.timer = time.AfterFunc(s.blocklistVerifyAfter, func() {
		s.verifyMu.Lock()
		current := s.pendingVerify[sessionID] == pv
		if current {
			s.removePendingLocked(sessionID, pv)
		}
		s.verifyMu.Unlock()
		if !current || !s.sessions.IsPaired(sessionID, shareID, helpID) {
			return // 已被取代/取消，或配对已结束、换了对端
		}
		s.blocklist.ObserveClient(helpIP, helpInfo)
		s.blocklist.ObserveClient(shareIP, shareInfo)
	})
	// 同一会话只保留一个待验证计时器：换 help 时停掉旧的。
	s.verifyMu.Lock()
	if old := s.pendingVerify[sessionID]; old != nil {
		old.timer.Stop()
		s.removePendingLocked(sessionID, old)
	}
	s.pendingVerify[sessionID] = pv
	s.verifyByConn[shareID] = sessionID
	s.verifyByConn[helpID] = sessionID
	s.verifyMu.Unlock()
}

// pendingVerify 一个会话待验证的配对。
type pendingVerify struct {
	timer           *time.Timer
	shareID, helpID string
}

func (s *Server) removePendingLocked(sessionID string, pv *pendingVerify) {
	delete(s.pendingVerify, sessionID)
	for _, id := range []string{pv.shareID, pv.helpID} {
		if s.verifyByConn[id] == sessionID {
			delete(s.verifyByConn, id)
		}
	}
}

func (s *Server) cancelVerifyPairing(sessionID string) {
	s.verifyMu.Lock()
	defer s.verifyMu.Unlock()
	if pv := s.pendingVerify[sessionID]; pv != nil {
		pv.timer.Stop()
		s.removePendingLocked(sessionID, pv)
	}
}

// cancelVerifyForConn 连接断开时停掉它参与的待验证计时器（配对已不可能持续）。
func (s *Server) cancelVerifyForConn(connID string) {
	s.verifyMu.Lock()
	sessionID, ok := s.verifyByConn[connID]
	s.verifyMu.Unlock()
	if ok {
		s.cancelVerifyPairing(sessionID)
	}
}

// pendingVerifyCount 待验证计时器数（测试与观测用）。
func (s *Server) pendingVerifyCount() int {
	s.verifyMu.Lock()
	defer s.verifyMu.Unlock()
	return len(s.pendingVerify)
}

func clientIP(c *ClientConn) string {
	if c.remoteIP != "" {
		return c.remoteIP
	}
	return clientHost(c)
}

// closeConnsFromIP 手动封禁时断开该键（IPv4 地址或 IPv6 /64）下的所有现有连接
// （自动封禁不调用）。
func (s *Server) closeConnsFromIP(ip string) {
	s.clientsMu.RLock()
	var victims []*ClientConn
	for _, c := range s.clients {
		if key, err := blocklist.KeyOf(c.remoteIP); err == nil && key == ip {
			victims = append(victims, c)
		}
	}
	s.clientsMu.RUnlock()
	for _, c := range victims {
		if c.Conn != nil {
			_ = c.Conn.Close()
		}
	}
	if len(victims) > 0 {
		log.Printf("Closed %d live connection(s) from manually banned IP %s", len(victims), ip)
	}
}

// classifyHandshakeErr 把握手错误分成"真垃圾"（计分）与"对端中止"（只记事件），并给出稳定 detail。
//
// 从严原则：只有对端发来非 TLS 数据或畸形 TLS 记录/消息才算垃圾（白名单匹配，见 tlsGarbageMarkers）。
// 对端主动发 alert（证书过期、换证书、TOFU 指纹不匹配、客户端时钟错）、EOF（TCP 健康检查、连上就断）、
// 超时、连接重置、本端因手动封禁关闭连接，以及合法但不兼容的 TLS 客户端（版本/套件/ALPN 不匹配）
// 和其他未识别的错误，都可能是正常客户端，一律只记事件不计分——误伤正常用户正是本功能要避免的。
func classifyHandshakeErr(err error) (blocklist.Kind, string) {
	var ne net.Error
	var rhe tls.RecordHeaderError
	msg := err.Error()
	switch {
	case errors.As(err, &rhe):
		return blocklist.KindTLSGarbage, "not_tls"
	case isTLSGarbage(msg):
		return blocklist.KindTLSGarbage, "bad_handshake"
	case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
		return blocklist.KindTLSAborted, "eof"
	case errors.Is(err, net.ErrClosed):
		return blocklist.KindTLSAborted, "closed"
	case isRemoteAlert(err, msg):
		return blocklist.KindTLSAborted, "alert"
	case errors.As(err, &ne) && ne.Timeout():
		return blocklist.KindTLSAborted, "timeout"
	case errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE) ||
		strings.Contains(msg, "connection reset") || strings.Contains(msg, "forcibly closed"):
		return blocklist.KindTLSAborted, "reset"
	default:
		return blocklist.KindTLSAborted, "other"
	}
}

// tlsGarbageMarkers crypto/tls 对畸形记录/消息给出的错误文本（不导出类型，只能按文本匹配）。
var tlsGarbageMarkers = []string{
	"tls: oversized record",
	"tls: unsupported SSLv2 handshake",
	"tls: unexpected message",
	"tls: error decoding message",
	"tls: bad record MAC",
	"tls: record overflow",
	"tls: handshake message of length",
}

func isTLSGarbage(msg string) bool {
	for _, m := range tlsGarbageMarkers {
		if strings.Contains(msg, m) {
			return true
		}
	}
	return false
}

// isRemoteAlert 判断是否对端发来的 TLS alert。crypto/tls 把收到的 alert 包成
// net.OpError{Op: "remote error"}，Error() 形如 "remote error: tls: bad certificate"。
func isRemoteAlert(err error, msg string) bool {
	var oe *net.OpError
	if errors.As(err, &oe) && oe.Op == "remote error" {
		return true
	}
	var ae tls.AlertError
	if errors.As(err, &ae) {
		return true
	}
	return strings.HasPrefix(msg, "remote error: tls:")
}

// acquireConnSlot 连接准入：未超限则占一个名额并返回 true；超限返回 false，调用方应关闭连接。
func (s *Server) acquireConnSlot(ip string) bool {
	ok, _ := s.acquireConnSlotWithReason(ip)
	return ok
}

// acquireConnSlotWithReason 与 acquireConnSlot 相同，拒绝时附带原因（rate_limited_global /
// rate_limited_ip），供连接结果事件区分拒绝来源。
func (s *Server) acquireConnSlotWithReason(ip string) (bool, string) {
	key := s.limitKey(ip)
	s.connMu.Lock()
	defer s.connMu.Unlock()
	if s.connTotal >= s.limits.MaxConnectionsTotal {
		return false, "rate_limited_global"
	}
	if !s.sourceIPLimitsDisabled() && s.connPerIP[key] >= s.limits.MaxConnectionsPerIP {
		return false, "rate_limited_ip"
	}
	s.connTotal++
	s.connPerIP[key]++
	return true, ""
}

// sourceIPLimitsDisabled 保持 Server 零值安全：nil config 与配置零值都表示启用限制。
func (s *Server) sourceIPLimitsDisabled() bool {
	return s.config != nil && s.config.DisableSourceIPLimits
}

// limitKey 返回按来源计费的限制键（连接数、加入/注册/心跳速率、并发会话数）。
//
// 默认就是原样返回 host：一个 IPv6 地址在当前实现里被视为一个来源。开启
// AggregateIPv6Limits 后才把 IPv6 归并到它的 /64 前缀——IPv6 客户端几乎总是握着
// 一整个 /64，轮换地址即可逐个绕过按地址的限制，只有归并到前缀才拦得住。
//
// 归并**默认关闭**不是保守过度：一个 /64 背后可能就是一整个园区或运营商的一个小区，
// 合并计数会让互不相关的正常用户互相拖累（10 并发会话、5/s 的加入速率一起分享）。
// 由运维在确认自己的用户分布后显式开启。
//
// 开启后同一口径的限制桶键同步变成 /64：连接槽 connPerIP 与并发会话
// sessionCountPerIP 都以它计数，acquire/release 必须用同一个键，否则会漏计。
// 代价是会话事件与审计里的 ShareIP 字段变成 /64 前缀（原始地址仍在 remoteIP）。
//
// 解析失败时回退原值：这里不能因为 IP 解析问题放行（那等于关掉限流），也不能因此
// 拒绝（那会让一个解析失败把正常用户挡在门外）。
func (s *Server) limitKey(host string) string {
	if s.config == nil || !s.config.AggregateIPv6Limits {
		return host
	}
	if key, err := blocklist.KeyOf(host); err == nil && key != "" {
		return key
	}
	return host
}

// updateInfo 返回要下发的新版本提示；是否启用由 cmd/relay 的 resolveUpdateInfo 一处决定，
// 未启用时为零值（字段 omitempty，不上线）。
func (s *Server) updateInfo() proto.UpdateInfo {
	if v := s.updateInfoValue.Load(); v != nil {
		return v.(proto.UpdateInfo)
	}
	return proto.UpdateInfo{}
}

func (s *Server) logSampled(format string, args ...interface{}) {
	n := atomic.AddUint64(&s.logSampleCtr, 1)
	if sampleHit(n, s.limits.RejectAuditSampleEvery) {
		args = append(args, n, s.limits.RejectAuditSampleEvery)
		log.Printf(format+" (sample_total=%d, sample_every=%d)", args...)
	}
}

func (s *Server) logP2PSampled(format string, args ...interface{}) {
	n := atomic.AddUint64(&s.p2pSampleCtr, 1)
	if sampleHit(n, s.limits.RejectAuditSampleEvery) {
		args = append(args, n, s.limits.RejectAuditSampleEvery)
		log.Printf(format+" (p2p_sample_total=%d, sample_every=%d)", args...)
	}
}

// logToolThrottleSampled 与 logP2PSampled 同理：工具通道节流是正常的背压（帧一条没丢，
// 只是慢了一拍），不是拒绝。混进 logSampleCtr 会让 sample_total 的差值不再等于"期间被拒
// 绝的消息数"，运维按文档去推算就会推错。
func (s *Server) logToolThrottleSampled(format string, args ...interface{}) {
	n := atomic.AddUint64(&s.toolThrottleSampleCtr, 1)
	if sampleHit(n, s.limits.RejectAuditSampleEvery) {
		args = append(args, n, s.limits.RejectAuditSampleEvery)
		log.Printf(format+" (tool_throttle_sample_total=%d, sample_every=%d)", args...)
	}
}

func sampleHit(n, every uint64) bool {
	return every <= 1 || (n-1)%every == 0
}

func (s *Server) allowDataMessage(client *ClientConn) bool {
	if s.tunnelDataLimiterPerConn != nil && !s.tunnelDataLimiterPerConn.Allow(client.ID) {
		s.logSampled("Data message rate limited (per-conn) from %s", client.ID)
		return false
	}
	if s.tunnelDataLimiterGlobal != nil && !s.tunnelDataLimiterGlobal.Allow() {
		s.logSampled("Data message rate limited (global) from %s", client.ID)
		return false
	}
	return true
}

// allowToolMessage 按 payload 字节数给工具通道计费，超速时**压住这条连接的读循环**
// 而不是丢帧。
//
// relay 的转发是同步的：读一条、转一条。不读就等于不收，TCP 窗口自然收敛，背压一路
// 传回发送端——发送端被压慢，一个字节都不丢。这正是丢帧唯一该被替换掉的原因：payload
// 是 AEAD 的、每帧独立 nonce，中间少掉一帧不影响后续解密，两端谁都发现不了，用户拿到
// 的是一份被悄悄挖空、却仍标着成功的输出。
//
// 只有等到 toolThrottleMaxWait 还拿不到额度才返回 false（调用方回 RATE_LIMITED 并断连）。
// 按默认限额这条路走不到：单帧最大 4 MiB，16 MiB/s 补满只需 250ms。它是配置离谱时的兜底，
// 保证读循环不会真的卡死。
//
// 每只桶一帧只扣一次：per-conn 扣成功后用 perConnPaid 记住，后面即使还在等 global 也不再
// 重扣。否则全局被别人打满时，本连接每 20ms 重试一次就白扣一次自己的额度——等 global 恢复，
// 自己的桶反倒先空了，成了"被别人的流量拖垮"。这类跨连接的放大效应正是 per-conn 桶要防的。
func (s *Server) allowToolMessage(client *ClientConn, payloadBytes int) bool {
	cost := float64((payloadBytes + 1023) / 1024)
	if cost < toolMinFrameCostKiB {
		cost = toolMinFrameCostKiB
	}
	deadline := time.Now().Add(toolThrottleMaxWait)
	perConnPaid := s.toolLimiterPerConn == nil
	throttled := false
	for {
		if !perConnPaid {
			perConnPaid = s.toolLimiterPerConn.AllowN(client.ID, cost)
		}
		if perConnPaid && (s.toolLimiterGlobal == nil || s.toolLimiterGlobal.AllowN(cost)) {
			return true
		}
		if !throttled {
			// 每次调用只记一条：按重试次数记会让采样计数器随睡眠粒度浮动，失去可比性。
			throttled = true
			s.logToolThrottleSampled("Tool channel throttled from %s", client.ID)
		}
		if !time.Now().Before(deadline) {
			s.logSampled("Tool channel rate limit exceeded past throttle window from %s", client.ID)
			return false
		}
		time.Sleep(toolThrottleStep)
	}
}

func (s *Server) allowControlMessage(client *ClientConn) bool {
	if s.controlLimiterPerConn != nil && !s.controlLimiterPerConn.Allow(client.ID) {
		s.logSampled("Control message rate limited (per-conn) from %s", client.ID)
		return false
	}
	if s.controlLimiterGlobal != nil && !s.controlLimiterGlobal.Allow() {
		s.logSampled("Control message rate limited (global) from %s", client.ID)
		return false
	}
	return true
}

// releaseConnSlot 连接结束时释放名额。必须与一次成功的 acquireConnSlot 严格配对调用；
// 内部对未持有名额的 ip 做自防御，避免误调用把 connTotal 推成负数、削弱限流。
func (s *Server) releaseConnSlot(ip string) {
	key := s.limitKey(ip)
	s.connMu.Lock()
	defer s.connMu.Unlock()
	cur, ok := s.connPerIP[key]
	if !ok {
		return
	}
	if cur <= 1 {
		delete(s.connPerIP, key)
	} else {
		s.connPerIP[key] = cur - 1
	}
	if s.connTotal > 0 {
		s.connTotal--
	}
}

// handleConn 处理连接
func (s *Server) handleConn(conn net.Conn) {
	clientIP := conn.RemoteAddr().String()
	host, ok := s.admitConn(clientIP)
	if !ok {
		conn.Close()
		return
	}
	defer s.releaseConnSlot(host)
	if s.config.EnableWeb {
		s.handleConnWithWeb(conn, clientIP, host)
		return
	}
	s.serveConn(conn, clientIP, host)
}

// admitConn 连接数准入：按源 IP 限流，超限拒绝（防资源耗尽型 DoS）。成功时返回 host，
// 调用方负责 releaseConnSlot(host)；失败时已记日志，调用方只需关连接。
func (s *Server) admitConn(clientIP string) (string, bool) {
	host, _, err := net.SplitHostPort(clientIP)
	if err != nil {
		host = clientIP
	}
	if acquired, rejectDetail := s.acquireConnSlotWithReason(host); !acquired {
		s.emitConn(host, relayext.ConnOutcomeRejected, rejectDetail)
		s.noteReject(rejectDetail)
		log.Printf("Connection rejected from %s: too many connections", clientIP)
		return host, false
	}
	return host, true
}

// serveConn 处理一条已占到连接名额的连接（调用方负责释放名额）。QUIC 在等流之前就
// 占名额，所以与 TCP 在这里汇合，而不是在 handleConn。
func (s *Server) serveConn(conn net.Conn, clientIP, host string) {
	clientID := generateClientID()
	if s.blocklist != nil {
		s.blocklist.ObserveConnect(host)
	}

	// Enable TCP KeepAlive to detect dead connections (unwrap TLS / WS / prefixed / admitted wrappers)
	for cur := conn; cur != nil; {
		if tcpConn, ok := cur.(*net.TCPConn); ok {
			tcpConn.SetKeepAlive(true)
			tcpConn.SetKeepAlivePeriod(30 * time.Second)
			break
		}
		unwrapper, ok := cur.(interface{ NetConn() net.Conn })
		if !ok {
			break
		}
		next := unwrapper.NetConn()
		if next == cur {
			break
		}
		cur = next
	}

	wrapped := &connWrapper{Conn: conn}
	// QUIC 且两端都开了 RFC 9221 数据报时，这条连接可收发数据报；TCP/TLS 连接不实现该接口。
	// 断言必须在 connWrapper 包一层之前做（wrapper 不实现 DatagramConn）。
	dgramConn, _ := conn.(quictransport.DatagramConn)

	client := &ClientConn{
		ID:        clientID,
		Conn:      wrapped,
		dgramConn: dgramConn,
		Send:      make(chan []byte, 100),
		remoteIP:  host,
		// 连接接入即算「被扫描过」：之后的失败/成功点按优先级推进，断开时投递最终结果。
		eventOutcome: relayext.ConnOutcomeScanned,
		ConnectedAt:  time.Now(),
	}

	// 先登记再打日志：撞键时 registerClient 会换一个 ID，日志里必须是最终生效的那个，
	// 否则运维拿着日志里的 ID 在 byConnID 里根本查不到这条连接。
	clientID, ok := s.registerClient(client)
	if !ok {
		// 关停排空期拒绝：这条连接还没进任何会话，直接关闭，不占排空时间。
		log.Printf("Connection rejected from %s: shutting down", clientIP)
		conn.Close()
		return
	}

	// 关闭手动封禁的竞态窗口：accept 处查表之后、登记进 clients 之前若被手动封禁，
	// closeConnsFromIP 扫不到这条连接，这里登记后再查一次。
	if s.blocklist != nil && s.blocklist.IsBanned(host) {
		s.clientsMu.Lock()
		delete(s.clients, clientID)
		s.clientsMu.Unlock()
		conn.Close()
		return
	}

	log.Printf("New connection from %s (client_id: %s, version: pending)", clientIP, clientID)
	logger.LogConnection(clientIP, clientID, true, "客户端已连接")

	// 数据报转发循环（relay 2.0）：只在本连接与对端都支持 QUIC 数据报时才有意义；本端不支持
	// 就不起循环。ctx 随本连接处理函数退出而取消，并用 dgramWG 确保退出排空先于 connWG Done。
	dctx, dcancel := context.WithCancel(context.Background())
	var dgramWG sync.WaitGroup
	defer func() {
		dcancel()
		dgramWG.Wait()
	}()
	if dgramConn != nil && dgramConn.SupportsDatagram() {
		dgramWG.Add(1)
		go func() {
			defer dgramWG.Done()
			s.serveDgramLoop(dctx, client, dgramConn)
		}()
	}

	defer func() {
		s.clientsMu.Lock()
		delete(s.clients, clientID)
		s.clientsMu.Unlock()
		s.cancelVerifyForConn(clientID)
		result := s.sessions.DisconnectClient(clientID)
		if result != nil {
			// 断连时主动失效旧 UDP relay entry（SessionManager 已解锁）。
			if result.ResetDataPlane && s.stunServer != nil {
				s.stunServer.InvalidateRelaySession(result.SessionID)
			}
			if result.PeerToNotify != nil {
				s.sendError(result.PeerToNotify, proto.ErrCodePeerDisconnected, "被协助端已断开连接")
			}
		}
		conn.Close()
		// 连接结果事件：取这条连接上出现过的最高级结果（读写都在读循环 goroutine，无锁）。
		s.emitConn(client.remoteIP, client.eventOutcome, client.eventDetail)
		log.Printf("Connection closed: %s", clientID)
	}()

	// 读循环：按行读。依赖写端契约——每条消息均为紧凑单行 JSON 并以 '\n' 分隔
	// （relay sendMsg = json.Marshal+'\n'；client = json.Encoder.Encode）；禁止 MarshalIndent。
	// 限制单条消息大小（maxMessageSize）并对每次读设空闲超时（readIdleTimeout），
	// 挡住超大消息 OOM 与 slowloris 僵尸连接。
	// 显式 TLS 握手：失败单独计入黑名单（扫描器往 TLS 端口发明文、连上就断都落在这里）。
	if tlsConn, ok := conn.(*tls.Conn); ok {
		_ = tlsConn.SetDeadline(time.Now().Add(tlsHandshakeTimeout))
		if err := tlsConn.Handshake(); err != nil {
			kind, detail := classifyHandshakeErr(err)
			s.flagViolationIP(host, kind, detail)
			s.logSampled("TLS handshake failed from %s: %s/%s", clientIP, kind, detail)
			return
		}
		_ = tlsConn.SetDeadline(time.Time{})
	}

	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 0, 64*1024), maxMessageSize)
	for {
		conn.SetReadDeadline(time.Now().Add(readIdleTimeout))
		if !scanner.Scan() {
			if err := scanner.Err(); err != nil {
				if errors.Is(err, bufio.ErrTooLong) {
					s.flagViolation(client, blocklist.KindProtoDecode, "oversize")
				}
				log.Printf("Read error from %s: %v", clientID, err)
			}
			return
		}
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var msg proto.Message
		if err := json.Unmarshal(line, &msg); err != nil {
			client.setConnOutcome(relayext.ConnOutcomeFailed, "proto_decode")
			s.flagViolation(client, blocklist.KindProtoDecode, "bad_json")
			log.Printf("Invalid message from %s: %v", clientID, err)
			return
		}
		if s.handleMessage(client, &msg) {
			return
		}
	}
}

// handleMessage 处理消息。返回 closeConn=true 时读循环应关闭连接。
// 状态机：每连接只能执行一次注册(register 或 join)；业务消息必须在注册后。
func (s *Server) handleMessage(client *ClientConn, msg *proto.Message) (closeConn bool) {
	switch msg.Type {
	case proto.MsgRegisterRequest:
		// register 只能在 new 状态执行一次
		if client.Type != connStateNew {
			client.setConnOutcome(relayext.ConnOutcomeFailed, "proto_state")
			s.flagViolation(client, blocklist.KindProtoState, "register_after_"+client.Type)
			log.Printf("Protocol error: register after %s from %s", client.Type, client.ID)
			return true
		}
		var req proto.RegisterRequest
		if err := proto.DecodePayload(msg, &req); err != nil {
			client.setConnOutcome(relayext.ConnOutcomeFailed, "proto_decode")
			s.flagViolation(client, blocklist.KindProtoDecode, "register_payload")
			// register payload 解码失败立即关闭
			log.Printf("Malformed register payload from %s: PROTO_DECODE", client.ID)
			return true
		}
		// 身份字段只在连接首帧写入（Type 为空 = ClientConn 尚未发布进会话）：
		// 发布后其他 goroutine 可能并发读这些字段，读循环 goroutine 的无锁
		// 重写构成数据竞态；正常客户端每个连接也只发一次 register/join。
		client.ClientID = req.ClientID
		client.Version = sanitizePeerString(req.Version)
		client.Host = sanitizePeerString(req.Host)
		client.supportsUpdateNotice = req.SupportsUpdateNotice
		client.dgramReady.Store(clientDeclaresDgram(req.Caps) && client.dgramConn != nil && client.dgramConn.SupportsDatagram())
		client.supportsStickyCode = req.SupportsStickyCode
		client.requestCode = req.RequestCode
		client.reuseToken = req.ReuseToken
		if len(req.KeepHelp) <= maxKeepHelpLen {
			client.keepHelp = req.KeepHelp
		}
		client.directoryPos = clientDirectoryPosition(req.DirectorySerial, req.DirectoryKeySerial)
		closeConn := s.handleRegister(client)
		if !closeConn && req.P2PAlive != nil && *req.P2PAlive {
			// share 重连注册时上报 P2P 存活，恢复会话的 P2P 租约（见 SessionManager.UpdateP2PStatus）。
			s.sessions.UpdateP2PStatus(client.ID, true, time.Now())
		}
		return closeConn
	case proto.MsgJoinRequest:
		// join 只能在 new 状态执行一次
		if client.Type != connStateNew {
			client.setConnOutcome(relayext.ConnOutcomeFailed, "proto_state")
			s.flagViolation(client, blocklist.KindProtoState, "join_after_"+client.Type)
			log.Printf("Protocol error: join after %s from %s", client.Type, client.ID)
			return true
		}
		var req proto.JoinRequest
		if err := proto.DecodePayload(msg, &req); err != nil {
			client.setConnOutcome(relayext.ConnOutcomeFailed, "proto_decode")
			s.flagViolation(client, blocklist.KindProtoDecode, "join_payload")
			// 畸形 payload 不走 rejectJoin：按状态机直接关闭连接。
			log.Printf("Malformed join payload from %s: PROTO_DECODE", client.ID)
			return true
		}
		client.Version = sanitizePeerString(req.Version)
		client.Host = sanitizePeerString(req.Host)
		client.supportsUpdateNotice = req.SupportsUpdateNotice
		client.dgramReady.Store(clientDeclaresDgram(req.Caps) && client.dgramConn != nil && client.dgramConn.SupportsDatagram())
		client.directoryPos = clientDirectoryPosition(req.DirectorySerial, req.DirectoryKeySerial)
		return s.handleJoin(client, req)
	case proto.MsgTunnelData, proto.MsgHeartbeat, proto.MsgPeerAddrAdvertise, proto.MsgP2PConnected,
		proto.MsgToolHello, proto.MsgToolHelloAck, proto.MsgToolReq, proto.MsgToolResp,
		proto.MsgToolStream, proto.MsgToolCancel, proto.MsgDeskReport:
		// 业务消息必须在注册后(share 或 help)
		if client.Type == connStateNew {
			client.setConnOutcome(relayext.ConnOutcomeFailed, "proto_state")
			// 老客户端（0.0.7 等）断线重连时会先发几次心跳再注册：心跳无害，只关连接不计分，
			// 否则同一 NAT 后面的几台老客户端一次重连就能把整个出口 IP 封掉。
			if msg.Type != proto.MsgHeartbeat {
				s.flagViolation(client, blocklist.KindProtoState, "before_register")
			}
			log.Printf("Protocol error: %s before register/join from %s", msg.Type, client.ID)
			return true
		}
		// 分派到各业务 handler
		switch msg.Type {
		case proto.MsgTunnelData:
			if !s.allowDataMessage(client) {
				return false
			}
			s.handleTunnelData(client, msg.Payload)
		case proto.MsgHeartbeat:
			// Heartbeat 限流：per-IP + global
			host := clientHost(client)
			if !s.sourceIPLimitsDisabled() && s.heartbeatLimiterPerIP != nil && !s.heartbeatLimiterPerIP.Allow(s.limitKey(host)) {
				s.logSampled("Heartbeat rate limited (per-IP) from %s", host)
				return false
			}
			if s.heartbeatLimiterGlobal != nil && !s.heartbeatLimiterGlobal.Allow() {
				s.logSampled("Heartbeat rate limited (global) from %s", host)
				return false
			}
			// 心跳可选携带 p2p_alive：share 的上报用来维护 P2P 租约。只对字段存在的心跳记账：
			// v1.4.0 之前的客户端不带该字段，omitempty 下 false 与「无上报能力」线上不可区分，
			// 把缺字段当「明确断开」会让老客户端的真实 P2P 直连被误判成中继而限时断开。
			// 限流通过后才解析 payload；协助端心跳不带该字段，不做任何记录。
			if client.Type == connStateShare {
				var hb proto.Heartbeat
				if err := proto.DecodePayload(msg, &hb); err == nil && hb.P2PAlive != nil {
					s.sessions.UpdateP2PStatus(client.ID, *hb.P2PAlive, time.Now())
				}
			}
			s.sendHeartbeat(client)
		case proto.MsgPeerAddrAdvertise:
			if !s.allowControlMessage(client) {
				return false
			}
			s.handlePeerAddrAdvertise(client, msg)
		case proto.MsgP2PConnected:
			if !s.allowControlMessage(client) {
				return false
			}
			s.sessions.MarkP2PConnected(client.ID, time.Now().Unix(), p2pPathFromMessage(msg))
		case proto.MsgToolHello, proto.MsgToolHelloAck,
			proto.MsgToolReq, proto.MsgToolResp,
			proto.MsgToolStream, proto.MsgToolCancel, proto.MsgDeskReport:
			// 工具通道的帧一条都不能悄悄丢：ToolResp 丢了调用方只能干等到兜底超时，
			// ToolStream 丢了输出中间被挖掉一段而两端都察觉不到（payload 是 AEAD 的，
			// 每帧独立 nonce，丢帧不影响后续解密）。这里超限就回 RATE_LIMITED 并断连，
			// 把"静默的数据损坏"换成"一次看得见的失败"。
			if !s.allowToolMessage(client, len(msg.Payload)) {
				s.sendError(client, "RATE_LIMITED", "tool channel rate limit exceeded")
				return true
			}
			s.forwardToPeer(client, msg)
		}
	default:
		client.setConnOutcome(relayext.ConnOutcomeFailed, "unknown_message")
		// 已完成注册/加入的连接发来未知类型，多半是新版客户端连旧 relay（前向兼容），不计分。
		if client.Type == connStateNew {
			s.flagViolation(client, blocklist.KindUnknownMessage, sanitizePeerString(string(msg.Type)))
		}
		log.Printf("Unknown message type: %s", msg.Type)
		return true
	}
	return false
}

// forwardToPeer 把整条消息原样转给会话对端（用于工具通道：内容已 AEAD，relay 看不见也不需要看）
func (s *Server) forwardToPeer(client *ClientConn, msg *proto.Message) {
	target, ctr, fromShare := s.sessions.findPeerTraffic(client.ID)
	if target != nil {
		sendMsg(target, msg)
		ctr.addTCP(fromShare, len(msg.Payload))
	}
}

// handleRegister 处理注册请求。返回 closeConn=true 时读循环应关闭连接。
// 状态前置条件：client.Type == connStateNew（已由 handleMessage 守卫）。
func (s *Server) handleRegister(client *ClientConn) (closeConn bool) {
	host := clientHost(client)
	// 一次注册内多处按来源计费（create 限流、并发会话数）都用同一个 host，聚合开启时
	// limitKey 要做 netip 解析；缓存一次避免重复解析。
	key := s.limitKey(host)

	// per-IP create 限流（可旁路）
	if !s.sourceIPLimitsDisabled() && s.createLimiterPerIP != nil && !s.createLimiterPerIP.Allow(key) {
		client.setConnOutcome(relayext.ConnOutcomeFailed, "create_rate_limited_ip")
		s.noteReject("create_rate_limited_ip")
		s.sendError(client, "RATE_LIMITED", "too many create attempts")
		return true
	}
	// 全局 create 限流兜底
	if s.createLimiterGlobal != nil && !s.createLimiterGlobal.Allow() {
		client.setConnOutcome(relayext.ConnOutcomeFailed, "create_rate_limited_global")
		s.noteReject("create_rate_limited_global")
		s.sendError(client, "RATE_LIMITED", "server busy")
		return true
	}

	// 节点状态（节点模式且列表里有本机时才有）。停用拒绝一切注册，且必须在按 ClientID 复用之前：
	// 复用会把会话换绑到新连接并关掉原 share 的连接，而停用不踢已建立的会话。
	view := s.nodeView()
	if view.self != nil && view.self.Status == directory.StatusDisabled {
		log.Printf("Share register rejected (node %s disabled) client_fp=%s (version: %s)", view.self.Prefix, logger.CodeFingerprint(client.ClientID), client.Version)
		client.setConnOutcome(relayext.ConnOutcomeFailed, "node_disabled")
		s.sendError(client, proto.ErrCodeNodeDisabled, "该节点已停用，请升级客户端")
		return true
	}
	// 排空只拒绝新客户端拿新码（它们会改选别的节点）；旧客户端不会迁移，拒绝它也没用。
	draining := view.self != nil && view.self.Status == directory.StatusDraining && client.directoryPos != nil

	var code string
	var expiresAt time.Time
	var reused bool
	var sessionID string
	var reuseResult *ReuseSessionResult
	var reportedExpiry time.Time
	var createdAt time.Time // 会话原始签发时间，用于签发复用令牌

	// 如果有 ClientID，尝试原子复用现有会话
	if client.ClientID != "" {
		result, ok := s.sessions.ReuseSessionByClientID(client.ClientID, client, client.supportsStickyCode)
		if !ok && result != nil && result.Conflict {
			// 不能落到下面「另建会话」：那会让两个进程各占一个协助码继续抢，还白占配额。
			log.Printf("Share register rejected (client_id conflict) client_fp=%s (version: %s, host: %s); online share version: %s",
				logger.CodeFingerprint(client.ClientID), client.Version, client.Host, result.OnlineVersion)
			// 不标记就会停在接入时的 scanned：外部工具看到的像是该出口 IP 在持续扫描，掩盖真因。
			client.setConnOutcome(relayext.ConnOutcomeFailed, "client_id_conflict")
			s.sendError(client, proto.ErrCodeClientIDConflict, fmt.Sprintf(
				"另一个使用同一身份的被协助端进程已在线（版本 %s，%s），两者正在互相顶替；请先停止其中一个进程",
				result.OnlineVersion, result.OnlineHost))
			return true
		}
		if ok {
			// 复用成功
			code = result.Code
			expiresAt = result.ExpiresAt
			reportedExpiry = result.ReportedExpiry
			reused = true
			sessionID = result.SessionID
			reuseResult = result
			createdAt = result.CreatedAt
			// Share 换绑后旧数据面已置 false，主动失效旧 UDP relay entry（在 SessionManager 解锁后）。
			if s.stunServer != nil {
				s.stunServer.InvalidateRelaySession(result.SessionID)
			}
			if result.OldShare != nil && result.OldShare != client && result.OldShare.Conn != nil {
				result.OldShare.Conn.Close()
			}
			log.Printf("Reusing existing session for client_fp=%s, code=%s (version: %s, host: %s)", logger.CodeFingerprint(client.ClientID), logger.MaskCode(code), client.Version, client.Host)
		}
	}

	// 如果没有复用到，生成新的
	if !reused {
		maxPerIP := s.limits.MaxActiveSessionsPerIP
		if s.sourceIPLimitsDisabled() {
			maxPerIP = 0
		}
		var session *TunnelSession
		var err error
		// share 请求复用上次的码（relay 重启 / 离线超宽限后重连）：码合法且空闲才复用，否则落回新码，
		// 由 share 对比 RegisterResponse.Code 发现并提示。
		// 必须出示持有证明（令牌绑定了码、ClientID 与原始签发时间）且未超 max-age 才复用，
		// 并沿用原始 CreatedAt（复用不重置 max-age 计时）；否则落回新码。
		if createdAt, ok := s.authorizeRequestedCode(client, view.prefix()); ok {
			session, err = s.sessions.createPendingSessionExact(client.requestCode, client, s.config.CodeTTL, client.ClientID, key, maxPerIP, s.limits.MaxActiveSessionsTotal, createdAt)
			if err == nil {
				code = client.requestCode
			} else if !errors.Is(err, ErrCodeTaken) {
				client.setConnOutcome(relayext.ConnOutcomeFailed, "session_limit")
				s.noteReject("session_limit")
				s.sendError(client, "SESSION_LIMIT", err.Error())
				return true
			} else {
				log.Printf("Requested code %s unavailable (taken), issuing a new one", logger.MaskCode(client.requestCode))
				session = nil
			}
		}
		if session == nil {
			if draining {
				log.Printf("Share register rejected (node %s draining) client_fp=%s (version: %s)", view.self.Prefix, logger.CodeFingerprint(client.ClientID), client.Version)
				client.setConnOutcome(relayext.ConnOutcomeFailed, "node_draining")
				s.sendError(client, proto.ErrCodeNodeDraining, "该节点正在排空，请改选其他节点")
				return true
			}
			if s.config.NoAuth {
				// --no-auth 模式：使用固定 code，省掉 code 交换
				code = proto.NoAuthCode
			} else if code, err = s.codes.GenerateWithPrefix(view.prefix()); err != nil {
				client.setConnOutcome(relayext.ConnOutcomeFailed, "code_generation_failed")
				s.sendError(client, "CODE_GEN_FAILED", err.Error())
				return true
			}
			session, err = s.sessions.createPendingSession(code, client, s.config.CodeTTL, client.ClientID, key, maxPerIP, s.limits.MaxActiveSessionsTotal)
		}
		if err != nil {
			client.setConnOutcome(relayext.ConnOutcomeFailed, "session_limit")
			s.noteReject("session_limit")
			s.sendError(client, "SESSION_LIMIT", err.Error())
			return true
		}
		expiresAt = session.ExpiresAt
		reportedExpiry = s.sessions.reportedExpiry(session, client.supportsStickyCode, s.config.CodeTTL)
		sessionID = session.ID
		createdAt = session.CreatedAt
		logger.LogCodeGenerated(code, client.ID, session.ExpiresAt)
		log.Printf("Share client registered, code=%s (version: %s, host: %s)", logger.MaskCode(code), client.Version, client.Host)
	}

	// 注册成功，设置状态为 share
	client.Type = connStateShare

	_ = expiresAt
	reuseTok := ""
	if s.sessions.sticky && !s.config.NoAuth {
		reuseTok = s.reuse.issue(code, client.ClientID, createdAt)
	}
	resp := &proto.RegisterResponse{
		Code:        code,
		ExpiresAt:   unixOrZero(reportedExpiry),
		CodeSticky:  s.sessions.sticky && !s.config.NoAuth,
		ReuseToken:  reuseTok,
		UpdateInfo:  s.updateInfoFor(client.Version),
		STUNServers: s.config.AdvertiseSTUN,
		HelpKept:    reuseResult != nil && reuseResult.KeptHelp != nil,
		Directory:   view.forwardTo(client.directoryPos),
		Caps:        relayCaps(),
		// 首次注册时还没有 help，恒 false；保留原 help 的续会话按下发的两端能力判定。
		Datagram: reuseResult != nil && reuseResult.KeptHelp != nil && sessionDatagramReady(client, reuseResult.KeptHelp),
	}
	client.lastUpdateFingerprint = updateInfoFingerprint(resp.UpdateInfo)
	if view.self != nil && client.directoryPos != nil {
		resp.NodeStatus = view.self.Status
	}

	msg, _ := proto.NewMessage(proto.MsgRegisterResponse, resp)
	sendMsg(client, msg)
	if !s.sessions.MarkShareReady(sessionID, client.ID) {
		client.setConnOutcome(relayext.ConnOutcomeFailed, "publish_failed")
		return true
	}
	client.setConnOutcome(relayext.ConnOutcomeRegistered, "")
	s.observeClient(client, connStateShare, false)

	if reuseResult != nil && reuseResult.KeptHelp != nil {
		// 配对原样保留：share 与协助端之间的 P2P 直连一直通着，协助端什么都不用做。
		// 数据面（UDP 中继）不重新激活：保留下来的只有直连，这一对不会再走 UDP 中继。
		log.Printf("Kept helper in session %s across share reconnect (P2P alive)", sessionID)
		s.scheduleVerifyPairing(sessionID, client, reuseResult.KeptHelp)
		// 按新 share 连接重启低版本中继限时监督：旧 watcher 以旧 share 连接 ID 为键，
		// 换代后 SessionRelayState 查不到配对即退出；不重启的话，这对会话之后回落
		// 中继转发（P2P 断开）就永远不受限时约束。
		shareOutdated := isOutdatedClientVersion(client.Version, s.config.MinClientVersion)
		helpOutdated := isOutdatedClientVersion(reuseResult.KeptHelp.Version, s.config.MinClientVersion)
		if (shareOutdated || helpOutdated) && s.outdatedRelayLimit() > 0 {
			go s.watchOutdatedRelayLimit(sessionID, client, reuseResult.KeptHelp, shareOutdated, helpOutdated)
		}
	}
	if reuseResult != nil && reuseResult.OldHelp != nil && reuseResult.OldHelp.Conn != nil {
		// 现有 Help 客户端无法在已建立的 relay/P2P 流程中处理换代通知。
		// 注册响应发布后再要求其重新 Join，避免 SessionReady 抢在 RegisterResponse 前到达。
		s.sendError(reuseResult.OldHelp, proto.ErrCodePeerReconnected, "被协助端连接已更新，请重新加入")
		reuseResult.OldHelp.Conn.Close()
	}

	return false
}

// handleJoin 处理加入请求。执行顺序：per-IP 限流 -> 全局限流 -> JoinSession -> 失效旧
// UDP entry -> 激活数据面 -> 下发响应。任何失败都走统一出口 rejectJoin，对外不泄露内部原因。
// 返回 closeConn=true 时读循环应关闭连接（第 MaxJoinFailures 次失败或畸形）。
func (s *Server) handleJoin(client *ClientConn, req proto.JoinRequest) (closeConn bool) {
	code := normalizeCode(req.Code)
	// 本 relay 发的码只含大写字母和数字（见 charset）。仅对声明了
	// supports_canonical_code 的 help（新版）按大写不敏感匹配并回规范码——它需要
	// relay 实际匹配上的码来派生会话密钥。绝不能无条件放行：未声明的 help（0.0.x
	// 至 v1.2.3 所有现存版本）用自己输入的码派生密钥，小写 join 一旦放行，两端密钥
	// 不一致，所有工具报认证失败且会话被占住；join 失败反而是可理解、可重试的。
	// 未声明的保持精确比对，也兼容旧 relay 时代的大小写混合码。NoAuth 的固定码是
	// 小写的 proto.NoAuthCode，保持原样。
	var canonical string
	if !s.config.NoAuth && req.SupportsCanonicalCode {
		code = strings.ToUpper(code)
		canonical = code
	}
	host := clientHost(client)

	// 被封设备最先拦下（先于限流与 JoinSession）：回「访问受限」后断开，不进会话、不再计分。
	client.deviceKey = s.joinDeviceKey(client, req.ClientID)
	if client.deviceKey != "" && !s.deviceBlocklist.CheckAccept(client.deviceKey) {
		return s.rejectBlockedDevice(client)
	}

	// 暂停期：所有 join 一律回固定标记（原因 joins_paused），判断在协助码查找之前，
	// 不论协助码对错、对端在不在都只有这一个响应，不给枚举信号；不计失败、不计封禁分。
	// 仍受 per-IP / 全局 join 限流约束，突发上限以内不断连，超出限流后回同样标记并断开，
	// 防止暂停窗口内单连接高频刷请求。
	if s.JoinsPaused() {
		rateLimited := false
		if !s.sourceIPLimitsDisabled() && s.joinLimiterPerIP != nil && !s.joinLimiterPerIP.Allow(s.limitKey(host)) {
			rateLimited = true
			s.noteReject("rate_limited_ip")
		} else if s.joinLimiterGlobal != nil && !s.joinLimiterGlobal.Allow() {
			rateLimited = true
			s.noteReject("rate_limited_global")
		}
		s.rejectJoinWithMessage(client, code, joinsPausedReason, proto.ErrJoinUnavailable)
		return rateLimited
	}

	// per-IP 限流（可旁路）：拒绝后不扣全局令牌，但仍计一次失败。
	if !s.sourceIPLimitsDisabled() && s.joinLimiterPerIP != nil && !s.joinLimiterPerIP.Allow(s.limitKey(host)) {
		return s.rejectJoin(client, code, "rate_limited_ip", true)
	}
	// 全局限流兜底。
	if s.joinLimiterGlobal != nil && !s.joinLimiterGlobal.Allow() {
		return s.rejectJoin(client, code, "rate_limited_global", true)
	}

	// 低版本中继冷却：冷却期内拒绝新的中继会话。不计 join 失败次数、不计封禁分，
	// 也不给协助码枚举信号（正常协助端拿对码也只会看到升级提示）。放在限流之后：
	// 冷却客户端刷 join 依旧受 per-IP / 全局限流约束，不会绕过防刷。
	if rem := s.cooldownRemainingForClient(client, s.outdatedClock()); rem > 0 {
		s.rejectJoinWithMessage(client, code, outdatedCooldownReason, s.outdatedCooldownMessage(client.Version, rem))
		return false
	}

	// 标识必须在 JoinSession 把连接发布进会话之前写好：发布之后 share 的重注册会在 sm.mu
	// 下读它。同一连接重试 join 时沿用第一次生成的。
	if client.helpTag == "" {
		client.helpTag = randomToken(idRandomBytes)
	}
	joinResult, err := s.sessions.JoinSession(code, client)
	if err != nil {
		// 已有协助端时，若新加入者与现有协助端来自同一来源地址（典型场景：本机 webui
		// 没断就再用 CLI 连），回一条可识别的错误，让客户端能提示「请先断开已连接的
		// 协助端」；其它来源仍走统一 rejectJoin，不泄露会话状态。
		// --trust-source-ip=false（DisableSourceIPLimits）时地址不可信：SNAT 后的不同
		// 客户端会共用一个 IP，此时返回专用错误会让「有效但已占用」与「无效码」可区分，
		// 变成协助码枚举信号，因此直接退回统一响应。
		if errors.Is(err, ErrSessionHasHelper) && !s.sourceIPLimitsDisabled() {
			if helperHost, ok := s.sessions.HelperHost(code); ok && helperHost != "" && helperHost == host {
				return s.rejectJoinWithMessage(client, code, joinRejectReason(err), proto.ErrJoinSessionBusySameAddr)
			}
		}
		return s.rejectJoin(client, code, joinRejectReason(err), false)
	}

	// 目标 share 处于低版本中继冷却期时回滚配对并提示升级（同样不计失败、不计封禁分）。
	// 被拒的是协助端：措辞要说明冷却的是被协助端。
	if rem := s.cooldownRemainingForClient(joinResult.Share, s.outdatedClock()); rem > 0 {
		s.sessions.RollbackJoin(joinResult.SessionID, client.ID)
		s.rejectJoinWithMessage(client, code, outdatedCooldownReason, s.outdatedCooldownMessageForShare(joinResult.ShareVersion, rem))
		return false
	}

	// 数据面换代：先失效旧 UDP relay entry，再激活新配对，最后才允许两端开始 P2P。
	// 保证「失效→激活」窗口内 relay 准入恒为 false，旧参与方后台包无法占槽。
	if s.stunServer != nil {
		s.stunServer.InvalidateRelaySession(joinResult.SessionID)
	}
	if !s.sessions.ActivateDataPlane(joinResult.SessionID, joinResult.ShareID, client.ID) {
		// 激活窗口内会话状态已变化（如 Share 又断开），回滚 Help 绑定。
		s.sessions.RollbackJoin(joinResult.SessionID, client.ID)
		return s.rejectJoin(client, code, "activate_failed", false)
	}

	// 只有真正 Join 成功才清零失败计数并进入 help 角色。
	client.joinFailures = 0
	client.Type = connStateHelp
	client.setConnOutcome(relayext.ConnOutcomeActivated, "")
	s.observeClient(client, connStateHelp, false)
	s.scheduleVerifyPairing(joinResult.SessionID, joinResult.Share, client)

	// JoinResponse 附带 share 端版本与身份串（已在 JoinSession 内快照，无竞态）
	resp := &proto.JoinResponse{
		Success:     true,
		SessionID:   joinResult.SessionID,
		Code:        canonical,
		PeerVersion: joinResult.ShareVersion,
		PeerHost:    s.legacyHelpUpdateHost(client, joinResult.ShareVersion, joinResult.ShareHost),
		UpdateInfo:  s.updateInfoForPair(client.Version, joinResult.ShareVersion),
		STUNServers: s.config.AdvertiseSTUN,
		// 只在加入成功时下发：失败响应保持统一，不给枚举协助码的人多一个信号。
		Directory: s.nodeView().forwardTo(client.directoryPos),
		Caps:      relayCaps(),
		Datagram:  sessionDatagramReady(joinResult.Share, client),
	}
	client.lastUpdateFingerprint = updateInfoFingerprint(resp.UpdateInfo)
	msg, _ := proto.NewMessage(proto.MsgJoinResponse, resp)
	sendMsg(client, msg)

	// SessionReady 附带 help 端版本与身份串
	ready := &proto.SessionReady{SessionID: joinResult.SessionID, PeerVersion: client.Version, PeerHost: s.legacyShareSessionReadyHost(joinResult.Share, client.Version, client.Host), HelpTag: client.helpTag, Caps: relayCaps(), Datagram: sessionDatagramReady(joinResult.Share, client)}
	// 续会话证明原样透传给 share，由它用会话密钥校验（relay 没有、也不该有这把密钥）。
	// relay 只挡畸形/超长的值；不合格就不转，share 会按新协助端处理，join 本身照常成功。
	if req.ResumeProof.WellFormed() {
		ready.ResumeProof = req.ResumeProof
	}
	readyMsg, _ := proto.NewMessage(proto.MsgSessionReady, ready)
	sendMsg(joinResult.Share, readyMsg)

	logger.LogSessionEstablished(joinResult.SessionID, code, client.ID, joinResult.ShareID)
	log.Printf("Session established: %s (share: %s %s, help: %s %s)", joinResult.SessionID, joinResult.ShareVersion, joinResult.ShareHost, client.Version, client.Host)
	shareOutdated := isOutdatedClientVersion(joinResult.ShareVersion, s.config.MinClientVersion)
	helpOutdated := isOutdatedClientVersion(client.Version, s.config.MinClientVersion)
	if (shareOutdated || helpOutdated) && s.outdatedRelayLimit() > 0 {
		go s.watchOutdatedRelayLimit(joinResult.SessionID, joinResult.Share, client, shareOutdated, helpOutdated)
	}
	return false
}

// noteReject 记一次拒绝到按原因统计的滑动窗口。超过窗口阈值时打一条告警日志（每窗口
// 每原因仅一次），**不改变任何拒绝/准入行为**——G13 只做观测，不自动封禁（封禁会误伤
// 共享 NAT 后的正常用户）。rejectWin 为 nil（测试未装配）时直接跳过。
func (s *Server) noteReject(reason string) {
	if s.rejectWin == nil {
		return
	}
	if crossed, count := s.rejectWin.note(reason); crossed {
		log.Printf("WARNING: 拒绝原因告警: reason=%q 在 %ds 窗口内累计 %d 次（阈值 %d），疑似异常/枚举/爆破；仅告警不封禁",
			reason, int(s.rejectWin.window/time.Second), count, s.rejectWin.threshold)
	}
}

// rejectJoin 是所有 Join 失败（含限流拒绝）的默认出口。对外始终返回相同的通用响应，
// 不区分内部原因，防协助码枚举；内部原因（code 指纹、来源 IP、reason 枚举）只进审计日志。
// 所有拒绝统一按 RejectAuditSampleEvery 采样写审计，避免攻击下刷爆日志。
// 累计 joinFailures，达到 MaxJoinFailures 返回 closeConn=true。
func (s *Server) rejectJoin(client *ClientConn, code, reason string, _ bool) (closeConn bool) {
	return s.rejectJoinWithMessage(client, code, reason, "join failed")
}

// rejectJoinWithMessage 与 rejectJoin 相同，但允许指定公开错误串。仅用于不泄露会话
// 状态的场景（例如同源地址重复加入）；其余调用方一律走 rejectJoin。
func (s *Server) rejectJoinWithMessage(client *ClientConn, code, reason, publicErr string) (closeConn bool) {
	// 暂停期与低版本冷却是对端的正常重试、不是异常行为：既不累计失败次数（否则重试几次就被断开），
	// 也不计入按原因统计的拒绝告警窗口（否则运维主动暂停或低版本批量重连会打出「疑似枚举/爆破」告警）。
	routineReject := reason == joinsPausedReason || reason == outdatedCooldownReason
	if !routineReject {
		client.joinFailures++
		s.noteReject(reason)
	}
	client.setConnOutcome(relayext.ConnOutcomeFailed, reason)
	// 只有协助码本身不对才计分；限流拒绝、has_helper、activate_failed 都不是对端的异常行为。
	switch reason {
	case "code_invalid", "code_expired", "not_found":
		client.realJoinFailures++
		s.flagJoinFailure(client, blocklist.KindJoinFailed, reason)
	}

	n := atomic.AddUint64(&s.rejectSampleCtr, 1)
	if sampleHit(n, s.limits.RejectAuditSampleEvery) {
		logger.Log(logger.AuditLevelWarn, "join_rejected", "join failed", map[string]interface{}{
			"code_fp":      logger.CodeFingerprint(code),
			"client_ip":    clientHost(client),
			"reason":       reason,
			"failures":     client.joinFailures,
			"sample_total": n,
			"sample_every": s.limits.RejectAuditSampleEvery,
		})
	}

	resp := &proto.JoinResponse{Success: false, Error: publicErr}
	// relay 只发全大写码（见 charset）：拒绝含小写的码时附带可操作提示，让手打小写
	// 的旧 help（0.0.7 起会原样显示 resp.Error）知道改用大写重试。只按输入本身的
	// 大小写判断，不泄露码是否存在；全大写的错码保持通用消息，不扩大提示面。
	// NoAuth 例外：唯一的合法码是小写固定码，「请用大写」是不可能满足的指引。
	if reason == "code_invalid" && !s.config.NoAuth && strings.ToUpper(code) != code {
		resp.Error = "协助码只含大写字母和数字，请用大写重试"
	}
	msg, _ := proto.NewMessage(proto.MsgJoinResponse, resp)
	sendMsg(client, msg)

	closeConn = client.joinFailures >= s.limits.MaxJoinFailures
	if closeConn && client.realJoinFailures > 0 {
		s.flagJoinFailure(client, blocklist.KindJoinFailuresExceeded, fmt.Sprintf("%d/%d", client.realJoinFailures, client.joinFailures))
	}
	return closeConn
}

// joinRejectReason 把内部 Join 错误映射为审计用的稳定 reason 枚举，绝不外泄给客户端。
func joinRejectReason(err error) string {
	switch err {
	case ErrCodeInvalid:
		return "code_invalid"
	case ErrCodeExpired:
		return "code_expired"
	case ErrSessionHasHelper:
		return "has_helper"
	case ErrSessionNotFound:
		return "not_found"
	default:
		return "unknown"
	}
}

// clientHost 提取客户端来源 IP（去端口），用于限流 key 与审计。
func clientHost(client *ClientConn) string {
	if client == nil || client.Conn == nil {
		return ""
	}
	addr := client.Conn.RemoteAddr()
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	return host
}

// handlePeerAddrAdvertise 处理对等端地址通告
func (s *Server) handlePeerAddrAdvertise(client *ClientConn, msg *proto.Message) {
	var advert proto.PeerAddrAdvertise
	if err := proto.DecodePayload(msg, &advert); err != nil {
		return
	}

	// 当 STUN 失败导致公网地址为空时，使用 TCP 连接的源 IP 作为回退
	// 注意：TCP 源 IP 是正确的，但 UDP 端口未知，所以用对端的 STUN 端口（如果有）
	publicGuessed := false
	if advert.PublicAddr == "" && client.Conn != nil {
		remoteAddr := client.Conn.RemoteAddr()
		if host, _, err := net.SplitHostPort(remoteAddr); err == nil && host != "" {
			// 使用 TCP 源 IP + 客户端私网端口（同一 NAT 下 UDP 端口可能一致）
			_, privPort, _ := net.SplitHostPort(advert.PrivateAddr)
			if privPort != "" && privPort != "0" {
				advert.PublicAddr = net.JoinHostPort(host, privPort)
				publicGuessed = true
				s.logP2PSampled("Using TCP source IP as public address fallback for %s", client.ID)
			} else {
				s.logP2PSampled("STUN fallback unavailable for %s", client.ID)
			}
		}
	}

	stunSource := sanitizeSTUNSource(advert.STUNServer)
	stunMs := int64(0)
	if stunSource != "" {
		stunMs = clampSTUNMs(advert.STUNMs)
	}
	update := s.sessions.UpdatePeerAddr(client.ID, advert.PublicAddr, advert.PrivateAddr, advert.NATType, stunSource, stunMs, publicGuessed)
	if update != nil {
		s.sendPeerAddrReady(update.Peer, advert.PublicAddr, advert.PrivateAddr, update.IsShareSide, update.SameNetwork, update.NATType)
	}
}

// p2pPathFromMessage 取出 p2p_connected 里客户端上报的路径（不可信输入）：只认两个已知值，
// 旧客户端的 {"session_id"}、解不开或未知的值都按未上报处理。
func p2pPathFromMessage(msg *proto.Message) string {
	var pc proto.P2PConnected
	if err := proto.DecodePayload(msg, &pc); err != nil {
		return ""
	}
	switch pc.Path {
	case proto.P2PPathDirect, proto.P2PPathUDPRelay:
		return pc.Path
	}
	return ""
}

// maxSTUNSourceLen 限制上报的 STUN 来源长度：要存进会话、在快照里展示与分组。
const maxSTUNSourceLen = 64

// sanitizeSTUNSource 校验客户端上报的 STUN 来源（不可信）：规则与下发给客户端的列表相同
// （p2p.CheckSTUNServer），总长不超过 maxSTUNSourceLen，统一转小写（域名不分大小写，按同一
// 来源分组）。不合法返回 ""（按未上报处理），不把任意字符串写进会话快照。
func sanitizeSTUNSource(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" || len(s) > maxSTUNSourceLen || p2p.CheckSTUNServer(s) != nil {
		return ""
	}
	return s
}

// clampSTUNMs 把上报的发现耗时截到 [0, 60s]。
func clampSTUNMs(ms int64) int64 {
	if ms < 0 {
		return 0
	}
	if ms > 60000 {
		return 60000
	}
	return ms
}

// sendPeerAddrReady 发送对等端地址就绪消息
func (s *Server) sendPeerAddrReady(client *ClientConn, publicAddr, privateAddr string, isShare bool, sameNetwork bool, peerNATType string) {
	ready := &proto.PeerAddrReady{
		PeerPublicAddr:  publicAddr,
		PeerPrivateAddr: privateAddr,
		IsShare:         isShare,
		SameNetwork:     sameNetwork,
		PeerNATType:     peerNATType,
	}
	msg, _ := proto.NewMessage(proto.MsgPeerAddrReady, ready)
	sendMsg(client, msg)
	s.logP2PSampled("Sent peer addresses to %s", client.ID)
}

// handleTunnelData 处理隧道数据
func (s *Server) handleTunnelData(client *ClientConn, payload json.RawMessage) {
	target, ctr, fromShare := s.sessions.findPeerTraffic(client.ID)
	if target != nil {
		msg, _ := proto.NewMessage(proto.MsgTunnelData, nil)
		msg.Payload = payload
		sendMsg(target, msg)
		ctr.addTCP(fromShare, len(payload))
	}
}

// sendHeartbeat 发送心跳；当已注册连接的有效升级公告发生变化时，随本次心跳附带 UpdateInfo。
func (s *Server) sendHeartbeat(client *ClientConn) {
	resp := &proto.Heartbeat{Timestamp: time.Now().Unix()}
	if client != nil && (client.Type == connStateShare || client.Type == connStateHelp) {
		info := s.updateInfoFor(client.Version)
		fp := updateInfoFingerprint(info)
		if fp != client.lastUpdateFingerprint {
			client.lastUpdateFingerprint = fp
			if info.LatestVersion != "" {
				infoCopy := info
				resp.UpdateInfo = &infoCopy
			}
		}
	}
	msg, _ := proto.NewMessage(proto.MsgHeartbeat, resp)
	sendMsg(client, msg)
}

// updateInfoFingerprint 生成 UpdateInfo 的稳定指纹，用于判断心跳是否需要增量推送新公告。
func updateInfoFingerprint(info proto.UpdateInfo) string {
	var b strings.Builder
	b.WriteString(info.LatestVersion)
	b.WriteByte('\x00')
	b.WriteString(info.DownloadURL)
	b.WriteByte('\x00')
	b.WriteString(info.ReleasePage)
	b.WriteByte('\x00')
	b.WriteString(info.DeprecatedNotice)
	b.WriteByte('\x00')
	b.WriteString(info.SHA256)
	b.WriteByte('\x00')
	if info.AutoUpdate {
		b.WriteByte('1')
	} else {
		b.WriteByte('0')
	}
	if len(info.SHA256ByPlatform) > 0 {
		keys := make([]string, 0, len(info.SHA256ByPlatform))
		for k := range info.SHA256ByPlatform {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			b.WriteByte('\x00')
			b.WriteString(k)
			b.WriteByte('=')
			b.WriteString(info.SHA256ByPlatform[k])
		}
	}
	return b.String()
}

// sendError 发送错误
func (s *Server) sendError(client *ClientConn, code, message string) {
	resp := &proto.ErrorMessage{Code: code, Message: message}
	msg, _ := proto.NewMessage(proto.MsgError, resp)
	sendMsg(client, msg)
}

// sendMsg 发送消息
func sendMsg(client *ClientConn, msg *proto.Message) {
	if client == nil || client.Conn == nil {
		return
	}
	data, err := json.Marshal(msg)
	if err != nil {
		log.Printf("Failed to marshal message: %v", err)
		return
	}
	data = append(data, '\n')
	// per-client 写锁：sendMsg 可能被多个 goroutine 并发调用（对端读循环转发、
	// 心跳 echo、P2P 地址推送…），裸 Conn.Write 并发会交错撕裂帧，对端 json 解码
	// 读到半条垃圾而丢消息。锁住「设写超时 + Write」全过程串行化。
	client.writeMu.Lock()
	defer client.writeMu.Unlock()
	// 写超时：对端慢读/半死连接撑满发送缓冲会让 Write 无限阻塞、卡死转发方读循环 goroutine
	// （写端 slowloris）。设 writeTimeout 兜底，超时按写失败关闭连接。
	if dl, ok := client.Conn.(interface{ SetWriteDeadline(time.Time) error }); ok {
		_ = dl.SetWriteDeadline(time.Now().Add(writeTimeout))
	}
	if _, err := client.Conn.Write(data); err != nil {
		log.Printf("Write failed to %s: %v, closing connection", client.ID, err)
		client.Conn.Close()
	}
}

// cleanupLoop 定期清理
func (s *Server) cleanupLoop(ctx context.Context) {
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if s.blocklist != nil {
				s.blocklist.Sweep()
			}
			if s.deviceBlocklist != nil {
				s.deviceBlocklist.Sweep()
				s.deviceFallback.prune(time.Now())
			}
			expired := s.sessions.CleanupExpired()
			for _, id := range expired {
				// 过期清理时主动失效对应 UDP relay entry。
				if s.stunServer != nil {
					s.stunServer.InvalidateRelaySession(id)
				}
				logger.LogSessionClosed(id, "expired")
			}
			if len(expired) > 0 {
				log.Printf("Cleaned up %d expired sessions", len(expired))
			}
		}
	}
}

// generateClientID 生成连接 ID。保留时间戳段便于排障，随机段是 128 bit（见 idRandomBytes）。
func generateClientID() string {
	return "cli_" + time.Now().Format("20060102150405") + "_" + randomToken(idRandomBytes)
}

// registerClient 把连接登记进 clients 表，返回最终生效的连接 ID；关停排空期间拒绝
// 登记并返回 ok=false，调用方应关闭连接。
//
// 连接 ID 是 byConnID 的唯一路由键，撞键意味着两条互不相干的会话共用一条路由——A 的
// tunnel_data / tool_resp 会被投给 B，任一方断开还会连带打掉另一方。所以唯一性在插入点
// 兜住，而不是靠 ID 长度做概率论断言。
//
// closing 检查放在 clientsMu 之内与关停流程配对：关停先在 SessionManager 里置位
// closing、随后才取 clients 列表关连接——先于检查完成登记的连接必然出现在那份列表
// 里被关掉，读到 closing 的连接在这里被拒，两种交错都不会漏。锁序固定为 clientsMu
// 之后再取 sm.mu 读锁；不存在反序（SessionManager 不持有 clientsMu）。
func (s *Server) registerClient(client *ClientConn) (string, bool) {
	s.clientsMu.Lock()
	defer s.clientsMu.Unlock()
	if s.sessions.closingActive() {
		return "", false
	}
	for {
		if _, taken := s.clients[client.ID]; !taken {
			s.clients[client.ID] = client
			return client.ID, true
		}
		log.Printf("Client ID collision on %s, regenerating", client.ID)
		client.ID = generateClientID()
	}
}

// SessionsSnapshot 返回当前所有会话的只读快照（深拷贝，无内部指针逸出），
// 供扩展接口向外部工具描述会话状态。
func (s *Server) SessionsSnapshot() []SessionView {
	return s.sessions.Snapshot()
}

// SessionsWithShareAway 同一时刻的 SessionsSnapshot 与 share 暂时掉线但协助端仍连着的会话
// （见 SessionManager.SnapshotWithShareAway）。外部工具用两者判断「会话是否仍在使用」，
// 分开取会把恰好在两次之间掉线或回来的会话数错。
func (s *Server) SessionsWithShareAway() (views, away []SessionView) {
	return s.sessions.SnapshotWithShareAway()
}

// Blocklist 返回生效的黑名单；停用（未配置或源 IP 不可信）时为 nil。
func (s *Server) Blocklist() *blocklist.List {
	return s.blocklist
}

// DeviceBlocklist 返回生效的设备黑名单（停用时为 nil）。
func (s *Server) DeviceBlocklist() *blocklist.List {
	return s.deviceBlocklist
}

// Addr 返回实际监听地址（监听建立前为 nil），供 ":0" 随机端口的测试使用。
func (s *Server) Addr() net.Addr {
	addr, _ := s.listenAddr.Load().(net.Addr)
	return addr
}

// connWrapper 包装net.Conn
type connWrapper struct {
	net.Conn
}

func (w *connWrapper) RemoteAddr() string {
	return w.Conn.RemoteAddr().String()
}

// unixOrZero 零值时间返回 0（协议里表示「无固定到期」），否则返回 Unix 秒。
func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// authorizeRequestedCode 判定本次注册能否复用 request_code，返回应沿用的原始签发时间。
// 全部满足才放行，任一不满足都返回 false（调用方发新码）：
//   - 码格式合法（no-auth 不处理；长度等于本 relay 码长、字符都在码字符集内；节点模式下首位是本节点前缀
//     prefix——别的首位是本节点进入节点模式前发的，help 会按首位把它路由到别的节点，复用了也找不过来）；
//   - 带有持久 ClientID 且出示的复用令牌验证通过（relay 签发、绑定该码+该 ClientID+签发时间）：
//     这是「请求者就是码的原持有者」的证明；仅凭知道码（泄露）不够；
//   - 令牌里的签发时间不在未来，且未超过 --code-max-age（到期后原持有者也不能续）。
//
// 码是否空闲由建会话时在 sm.mu 内原子判定。
func (s *Server) authorizeRequestedCode(client *ClientConn, prefix string) (time.Time, bool) {
	code := client.requestCode
	if !s.canHonorRequestedCode(code) {
		return time.Time{}, false
	}
	if !strings.HasPrefix(code, prefix) {
		log.Printf("Requested code %s refused: not issued under this node's prefix %s", logger.MaskCode(code), prefix)
		return time.Time{}, false
	}
	if client.ClientID == "" || client.reuseToken == "" {
		log.Printf("Requested code %s refused: no holder proof (client_fp=%s, version: %s)", logger.MaskCode(code), logger.CodeFingerprint(client.ClientID), client.Version)
		return time.Time{}, false
	}
	createdAt, ok := s.reuse.verify(client.reuseToken, code, client.ClientID)
	if !ok {
		log.Printf("Requested code %s refused: invalid holder proof (client_fp=%s, version: %s)", logger.MaskCode(code), logger.CodeFingerprint(client.ClientID), client.Version)
		return time.Time{}, false
	}
	now := time.Now()
	if createdAt.After(now.Add(time.Minute)) {
		return time.Time{}, false
	}
	if s.sessions.maxAge > 0 && now.After(createdAt.Add(s.sessions.maxAge)) {
		log.Printf("Requested code %s refused: past code-max-age", logger.MaskCode(code))
		return time.Time{}, false
	}
	return createdAt, true
}

// canHonorRequestedCode 请求复用的码是否值得尝试：no-auth 恒用固定码不处理；其余要求长度等于本 relay
// 码长且字符都在码字符集内（防任意字符串当码）。只做格式校验，是否被占用由建会话时原子判定。
func (s *Server) canHonorRequestedCode(code string) bool {
	if code == "" || s.config.NoAuth || !s.sessions.sticky || len(code) != s.config.CodeLength {
		return false
	}
	for _, r := range code {
		if !strings.ContainsRune(charset, r) {
			return false
		}
	}
	return true
}
