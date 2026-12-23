package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/remote-assist/tool/internal/agent"
	"github.com/remote-assist/tool/internal/agent/tools"
	"github.com/remote-assist/tool/internal/directory"
	"github.com/remote-assist/tool/internal/p2p"
	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/selfupdate"
	"github.com/remote-assist/tool/internal/sysinfo"
	"github.com/remote-assist/tool/internal/update"
	"github.com/remote-assist/tool/internal/version"
)

// ErrPeerDisconnected 协助端断开连接（可恢复）
var ErrPeerDisconnected = errors.New("peer disconnected")

// shareP2PManager 是 share 会话编排依赖的最小 P2P manager 契约。
// 保持接口窄小，便于用可控 fake 覆盖 STUN 初始化阻塞与 helper 换代时序。
type shareP2PManager interface {
	SetRelayConn(p2p.RelayConn)
	SetAuthCode(string)
	SetSTUNCandidates([]string)
	Start(sessionID string, isShare bool) (<-chan p2p.P2PResult, error)
	HandlePeerAddrReady(*proto.PeerAddrReady)
	Close()
}

// ShareMode 被协助模式
type ShareMode struct {
	client      *Client
	sshAddr     string
	newInstance bool
	// serviceManaged：由系统服务（Windows SCM / systemd）监管的 share。它使用持久
	// ClientID（而不是 --new-instance 的进程内随机 ID）：服务重启后代号不变，升级编排
	// 才能用「重启服务」把协助码接住。
	serviceManaged    bool
	clientID          string
	conflictHinted    bool   // 本轮冲突的醒目提示已打印过；注册成功后复位
	updateHinted      bool   // 新版本提示已打印过；重连再注册不重复刷屏
	lastHintedVersion string // 最近一次打印过升级提示的版本号；心跳推来更新版本时允许再提示一次
	// deprecatedHinted 低版本「即将停止服务」提醒已打印过。与 updateHinted 分开：
	// 升级后 relay 不再下发 DeprecatedNotice，此时仍应能给出常规「有新版本」提示。
	deprecatedHinted bool
	codeFile         string
	mirrorCodeFile   string
	code             string
	reuseToken       string    // relay 签发的复用令牌（持有证明）：只缓存在进程内存，重连时回传；不展示、不落盘、不进剪贴板
	expiresAt        time.Time // 零值 = relay 声明码在 share 在线期间恒定有效（无固定到期）
	codeSticky       bool      // 最近一次注册时 relay 是否声明了「固定码」能力
	stickyHinted     bool      // 「中转服务不支持固定码」的提示已打印过；重连不重复刷屏
	sbCfg            agent.SandboxConfig
	minProto         string // 可接受的最低工具协议版本，空串视作 proto.DefaultMinProto
	allowPTY         bool   // 是否开放真终端（PTY），默认 false=关闭，需被控端显式 --allow-pty
	enableDesktop    bool   // 是否允许远程桌面（screen_capture / input），默认关闭
	daemon           *agent.Daemon
	daemonOnce       sync.Once

	// nodes 非 nil 时是自动模式（spec 6.3）：按节点列表选节点，没有能用的列表时连 config.ServerAddr。
	// nil 时只连 config.ServerAddr（显式模式，或本程序没有内置根公钥），与没有节点列表时完全一样。
	nodes *shareNodes
	// learn 非 nil 时是显式模式学列表（LearnNodeList，spec 6.1、6.5）：照旧只连 config.ServerAddr，注册时带上列表位置、
	// 收下 relay 转发的列表，记下本机专用地址。nodes 非 nil 时不用它。
	learn *dirManager
	// learnDraining：显式模式下指定的 relay 说过自己在排空、拒绝了带列表位置的注册，之后注册不再带位置，见 learnFailed。
	learnDraining bool
	// relayDraining：最近一次注册响应说当前节点在排空，等协助端时迁走（spec 6.3）。
	relayDraining bool
	// codePrefix、codeAddr 是 code 在哪个节点（前缀，不在列表节点上时为空）、哪个地址上注册的，codeFPs 是注册时那台
	// relay 的证书指纹（见 relayFPs）。换了节点就不再请求复用这个码：码和复用令牌只在发它的 relay 上有效，带给别的
	// 节点等于把令牌交给别的运营者。
	codePrefix, codeAddr string
	codeFPs              []string
	// stunFollowsRelay：config.STUNServer 为空时用当前 relay 主机的 3478（自动模式，见 p2pSTUN）。
	stunFollowsRelay bool
	// relayDgram 最近一次 relay 是否通告本会话可用 QUIC 数据报转发（RegisterResponse /
	// SessionReady 的 Datagram 字段）。只在工具协议 v3 + 双方能力位也满足时才真正启用，
	// 由 buildHelloAck 汇总成 Session.DeskDatagram。原子读写：写在本端读循环，读在工具握手路径。
	relayDgram atomic.Bool

	// P2P 后台升级相关状态。relay 主循环与升级 goroutine 并发访问，统一由 p2pMu 保护。
	p2pMu         sync.Mutex
	p2pMgr        shareP2PManager      // 当前会话已完成 Start 的 manager
	p2pTunnel     *p2p.UDPTunnel       // 当前会话已建成的隧道，会话结束时据此关闭
	p2pPending    *proto.PeerAddrReady // manager 初始化期间提前到达的对端地址
	p2pEpoch      uint64               // 会话轮次，用于让上一轮的升级 goroutine 失效
	p2pDone       chan struct{}        // 本轮会话终止信号，唤醒阻塞在 resultCh 上的升级 goroutine
	daemonSess    proto.Session        // 最近一次工具握手的结果（密钥+协商版本），P2P 升级时沿用
	newP2PManager func(p2p.P2PMode, string, string) shareP2PManager
	// p2pToolConn handleToolOverP2P 正在服务的工具隧道连接。续会话确认经它发回 help：
	// P2PConn 的写有锁，relay 主循环与隧道读循环可以并发写。
	p2pToolConn *P2PConn
	// p2pDgramReady 仅在 handleToolOverP2P 收到对端真实消息（证实双向探活已通过、help
	// 已安装 dgramMux.SetP2P）后才置 true，防止单向打洞期把健康 relay 数据报切进黑洞。
	p2pDgramReady bool
	// p2pAwaitingResume 本轮 P2P 在 relay 断开（或协助端到 relay 的连接断开）后被保留了下来，
	// 正在等协助端带续会话证明重新加入。此时 relay 上没有属于这一轮的会话。
	p2pAwaitingResume bool
	// p2pInputWatchdogLive 保留期按键看门狗是否在跑。保留期内 relay 每闪断一次都会再
	// 走一遍 defer，轮次却没换代——靠它避免重复起 goroutine；看门狗自己退出时清除。
	p2pInputWatchdogLive bool
	// p2pHelpTag 本轮协助端在 relay 上的标识（SessionReady.HelpTag）。重连时回传，请 relay
	// 保留与它的配对（见 proto.RegisterRequest.KeepHelp）。
	p2pHelpTag string
	// p2pRelayKeptHelp 最近一次重注册时 relay 保留了协助端配对：下一轮不必等它重新加入。
	p2pRelayKeptHelp bool

	// console 是 share 端的控制台输出：文件传输时在这里原地刷新一行进度，其他提示
	// 经它输出才不会和进度行串在一起。nil（测试里直接构造的 ShareMode）时直接打 stdout。
	console *transferProgress

	// reconnectHook 会话轮次收尾重连的测试钩子：单测无法真连 relay，注入它替代
	// reconnectWithBackoff。nil（生产）时走真实重连。
	reconnectHook func()

	// selfUpdate 非 nil 时启用自升级（--self-update）：注册响应里 relay 下发了新版本就下载暂存，
	// 空闲时切换。runner 由 SetSelfUpdate 注入；busy 记录当前是否有协助会话在用，
	// runner 的 IsIdle 据此判断。
	selfUpdate *selfupdate.Runner
	busy       atomic.Int32
}

// reconnectAfterRound 会话轮次结束后的重连入口（限时断开且协助码过期这条路径）。
func (s *ShareMode) reconnectAfterRound() {
	if s.reconnectHook != nil {
		s.reconnectHook()
		return
	}
	s.reconnectWithBackoff()
}

func (s *ShareMode) printf(format string, args ...any) {
	if s.console == nil {
		fmt.Printf(format, args...)
		return
	}
	s.console.Print(fmt.Sprintf(format, args...))
}

func (s *ShareMode) println(args ...any) {
	if s.console == nil {
		fmt.Println(args...)
		return
	}
	s.console.Print(fmt.Sprintln(args...))
}

// beginP2PSession 开启新一轮会话的 P2P 状态，返回本轮 epoch 与终止信号。
//
// daemonSess 也要清：ShareMode 跨会话复用同一对象，上一轮的会话留着会让
// toolModeReady() 在整个进程生命周期内恒为真，把之后的纯 SSH 会话也误判成工具模式。
func (s *ShareMode) beginP2PSession() (uint64, chan struct{}) {
	s.p2pMu.Lock()
	oldMgr, oldTunnel, oldDone := s.p2pMgr, s.p2pTunnel, s.p2pDone
	s.p2pEpoch++
	s.p2pMgr = nil
	s.p2pTunnel = nil
	s.p2pPending = nil
	s.p2pToolConn = nil
	s.p2pDgramReady = false
	s.p2pAwaitingResume = false
	// 与 endP2PSession 同理：新一轮里旧看门狗即将（或已经）失效，标志必须归零，
	// 否则本轮若再次进入保留期，startResumeInputWatchdog 会被旧标志挡住。
	s.p2pInputWatchdogLive = false
	s.p2pHelpTag = ""
	s.daemonSess = proto.Session{}
	s.p2pDone = make(chan struct{})
	epoch, done := s.p2pEpoch, s.p2pDone
	s.p2pMu.Unlock()
	stopP2PSession(oldMgr, oldTunnel, oldDone)
	return epoch, done
}

// endP2PSession 会话结束时收拾 P2P 后台资源：递增 epoch 让仍在跑的升级 goroutine
// 认不回状态，并关掉 manager 与隧道。
//
// 必须有这一步：SSH 模式下升级 goroutine 会无超时地阻塞在 ReadModeHeader 上（要等
// 用户真正发起 SSH 连接），不主动关就会跨会话存活到 60s peerTimeout，期间还可能
// 拿旧隧道去动下一轮会话的 daemon。
func (s *ShareMode) endP2PSession() {
	s.p2pMu.Lock()
	s.p2pEpoch++
	mgr, tunnel, done := s.p2pMgr, s.p2pTunnel, s.p2pDone
	s.p2pMgr, s.p2pTunnel, s.p2pDone = nil, nil, nil
	s.p2pPending = nil
	s.p2pToolConn = nil
	s.p2pDgramReady = false
	s.p2pAwaitingResume = false
	// 换代后旧的保留期看门狗会因 epoch 不等而自行退出，但它的清标志动作也会因 epoch 不等
	// 被跳过——这里必须主动清掉，否则下一次保留永远起不来看门狗（保护静默失效）。
	s.p2pInputWatchdogLive = false
	s.p2pHelpTag = ""
	s.p2pMu.Unlock()
	stopP2PSession(mgr, tunnel, done)
}

// startP2PRound 为 waitAndHandleTunnel 准备这一轮的 P2P 状态。上一轮在 relay 断开时保留下了
// 一条仍通的工具隧道，就先沿用它（kept=true），等 SessionReady 带来续会话证明再决定去留；
// 否则照旧开新一轮。
//
// helpKept 表示刚才的重注册里 relay 保留了协助端配对（见 proto.RegisterResponse.HelpKept）：
// 会话在 relay 上已经是配好的，不会再有 SessionReady，这一轮直接接着处理。隧道若恰好在这之间
// 断了（kept=false），配对也还在，协助端会在 relay 上重新握手。
func (s *ShareMode) startP2PRound() (epoch uint64, done chan struct{}, kept, helpKept bool) {
	s.p2pMu.Lock()
	helpKept = s.p2pRelayKeptHelp
	s.p2pRelayKeptHelp = false
	wasAwaiting := s.p2pAwaitingResume
	if s.p2pAwaitingResume && s.p2pResumableLocked() {
		if helpKept {
			s.p2pAwaitingResume = false
		}
		epoch, done = s.p2pEpoch, s.p2pDone
		s.p2pMu.Unlock()
		return epoch, done, true, helpKept
	}
	s.p2pMu.Unlock()
	if wasAwaiting {
		// 上一轮保留的隧道在进入本轮前已断，开启新轮前把可能残留在保留期内的按下键抬起。
		tools.ReleaseAllInputs()
	}
	epoch, done = s.beginP2PSession()
	return epoch, done, false, helpKept
}

// keepHelpTag 重注册时要请 relay 保留的协助端标识：只有本轮 P2P 直连在 relay 断开后被保留了
// 下来、而且还通着时才给，否则返回空串（照旧让协助端重新加入）。
func (s *ShareMode) keepHelpTag() string {
	s.p2pMu.Lock()
	defer s.p2pMu.Unlock()
	if !s.p2pAwaitingResume || !s.p2pResumableLocked() {
		return ""
	}
	return s.p2pHelpTag
}

// setRelayKeptHelp 记下重注册的结果，由下一轮 startP2PRound 取走。
func (s *ShareMode) setRelayKeptHelp(kept bool) {
	s.p2pMu.Lock()
	s.p2pRelayKeptHelp = kept
	s.p2pMu.Unlock()
}

// setP2PHelpTag 登记本轮协助端的标识；epoch 已失效时不动。
func (s *ShareMode) setP2PHelpTag(epoch uint64, tag string) {
	s.p2pMu.Lock()
	defer s.p2pMu.Unlock()
	if s.p2pEpoch == epoch {
		s.p2pHelpTag = tag
	}
}

// p2pResumableLocked 报告当前轮次有没有一条能跨 relay 断连保留的工具隧道。调用方须持 p2pMu。
//
// 只认直连（见 P2PConn.resumable）。SSH 模式的隧道没有工具会话密钥，无从证明对端身份，
// 也不保留。
func (s *ShareMode) p2pResumableLocked() bool {
	return s.p2pToolConn.resumable() && s.daemonSess.Active() && s.p2pDone != nil
}

// p2pResumableNow 报告本轮的 P2P 隧道是否值得为续连保留。只读：不置 p2pAwaitingResume。
//
// 会话收尾需要先知道"要不要保留"来做别的收尾动作（抬键、释放防休眠），再决定是否真的
// 保留。holdP2PForResume 有副作用（置位），当作查询用会重复置位；两者判据必须一致，
// 所以由它和 holdP2PForResume 共用同一个只读实现。
func (s *ShareMode) p2pResumableNow(err error) bool {
	if errors.Is(err, errRelayServer) {
		return false
	}
	s.p2pMu.Lock()
	defer s.p2pMu.Unlock()
	return s.p2pResumableLocked()
}

// holdP2PForResume 在一轮会话结束时决定 P2P 隧道的去留：relay 这一侧断了（读错、EOF，
// 或协助端到 relay 的连接断开）而工具隧道还通着，就保留它，返回 true；之后协助端带着
// 续会话证明重新加入时继续沿用。relay 明确报错（errRelayServer）或没有可保留的隧道时
// 返回 false，由调用方照旧收尾。
func (s *ShareMode) holdP2PForResume(err error) bool {
	if !s.p2pResumableNow(err) {
		return false
	}
	s.p2pMu.Lock()
	defer s.p2pMu.Unlock()
	// 判据与加锁之间隧道可能刚好断了：以加锁后的结果为准。
	if !s.p2pResumableLocked() {
		return false
	}
	s.p2pAwaitingResume = true
	return true
}

// resumeInputWatchdogIdle 是保留期看门狗的空闲阈值：这段时间内没有任何注入到达，
// 就认定协助端已不再操作（多半是崩溃或直接断网），把仍按住的键抬起来。
// 设为 var 便于单测缩短阈值验证真实超时抬键。
var (
	resumeInputWatchdogIdle = 30 * time.Second
	resumeInputWatchdogTick = 2 * time.Second
)

// startResumeInputWatchdog 在 P2P 隧道被保留、等协助端重新加入时启动一个看门狗。
//
// 为什么需要：保留期的定义是"relay 这一侧断了、但工具隧道还通"，此时本函数已经返回，
// 不会有下一轮收尾来兜底。协助端浏览器崩溃时隧道往往还通着（UDP 没有半关闭信号），
// 于是被按住的 Ctrl/Shift/鼠标键会一直留在目标机上——正是本项要治的场景之一。
//
// 看门狗只做"抬起"，不碰隧道：隧道要不要保留仍由续会话证明决定，这里不对它下判断。
// 每 2 秒采样一次，账本为空时直接跳过；长时间没有注入就抬一次（抬完账本就空了，
// 之后的 tick 都是空操作）。隧道被拆（endP2PSession 递增 epoch）时自然退出。
//
// 去重不能只看 epoch：同一轮里"保留 → 续会话成功（等待位清空、看门狗退出）→ 再次
// 闪断保留"时 epoch 不变，按 epoch 去重会让第二次保留起不来看门狗。改用一个显式的
// "看门狗在跑"标志：goroutine 退出时自行清除，且清除前校验仍是自己那一轮。
func (s *ShareMode) startResumeInputWatchdog() {
	s.p2pMu.Lock()
	epoch := s.p2pEpoch
	if !s.p2pAwaitingResume || s.p2pInputWatchdogLive {
		s.p2pMu.Unlock()
		return
	}
	s.p2pInputWatchdogLive = true
	s.p2pMu.Unlock()
	tick := resumeInputWatchdogTick
	idle := resumeInputWatchdogIdle
	go func() {
		t := time.NewTicker(tick)
		defer t.Stop()
		// 无论从哪条路径退出，都要把自己从"在跑"状态里摘掉，否则下一次保留永远起不来。
		// 只有仍属于自己那一轮时才清，避免把后来者设的标志清掉。
		defer s.clearResumeInputWatchdog(epoch)
		for range t.C {
			if !s.p2pEpochValid(epoch) || !s.p2pHeldForResume() {
				return
			}
			// 没有按住的键就什么都不做：这是常态（多数时候没人把键按着），
			// 每秒去抢一次注入锁没有意义，还会与正常注入无谓地竞争。
			if tools.HeldInputCount() == 0 {
				continue
			}
			last := tools.LastInputActivity()
			if last.IsZero() || time.Since(last) >= idle {
				// ReleaseInputsIfIdle 持 inputSem 后再复核一次空闲时间，消除 TOCTOU 误抬刚按下的键。
				if n := tools.ReleaseInputsIfIdle(idle); n > 0 {
					log.Printf("P2P resume wait: no input for %v, released %d held key(s)", idle, n)
				}
			}
		}
	}()
}

// clearResumeInputWatchdog 在看门狗 goroutine 退出时清掉"在跑"标志。
// 校验 epoch 是为了不误清后来者：换代后旧 goroutine 退出时，新一轮可能已经起了自己的看门狗。
//
// 清标志时若同一轮又回到了保留态（awaiting=true），说明旧看门狗判定退出的那一刻正好
// 又发生了一次"保留"，而新的 startResumeInputWatchdog 当时看到 live=true 被挡掉了。
// 这里必须补起一个，否则本轮不会再有任何看门狗——协助端崩溃时按住的键就没人抬。
func (s *ShareMode) clearResumeInputWatchdog(epoch uint64) {
	s.p2pMu.Lock()
	if s.p2pEpoch != epoch {
		s.p2pMu.Unlock()
		return
	}
	s.p2pInputWatchdogLive = false
	restart := s.p2pAwaitingResume
	s.p2pMu.Unlock()
	if restart {
		s.startResumeInputWatchdog()
	}
}

// p2pHeldForResume 报告当前是否有一条在等协助端重新加入的 P2P 隧道（只用于提示文案）。
func (s *ShareMode) p2pHeldForResume() bool {
	s.p2pMu.Lock()
	defer s.p2pMu.Unlock()
	return s.p2pAwaitingResume
}

// tryResumeP2P 收到 SessionReady 时判断这次加入的是不是正在跑 P2P 的同一个协助端。
//
// 只有续会话证明用当前工具会话密钥校验通过、且隧道仍可用时才沿用：经隧道回一条确认，
// 保留 epoch、隧道、manager 与会话密钥，返回 true。其余一律返回 false（没带证明、证明
// 不对、隧道已断、确认发不出去），调用方照旧开新一轮——换人时旧隧道必须拆掉。
func (s *ShareMode) tryResumeP2P(ready *proto.SessionReady) bool {
	if ready == nil || ready.ResumeProof == nil {
		return false
	}
	s.p2pMu.Lock()
	if !s.p2pResumableLocked() || !proto.VerifyP2PResumeProof(ready.ResumeProof, s.daemonSess, s.code) {
		s.p2pMu.Unlock()
		return false
	}
	pc, epoch := s.p2pToolConn, s.p2pEpoch
	ack := proto.NewP2PResumeAck(ready.ResumeProof, s.daemonSess, s.code)
	s.p2pMu.Unlock()
	// 锁外发送：隧道发送窗口满时 Write 会阻塞到对端 ACK 或隧道关闭，不能攥着 p2pMu 等。
	if err := pc.SendMessage(proto.MsgP2PResumeAck, ack); err != nil {
		log.Printf("P2P resume ack send failed (%v), renegotiating", err)
		return false
	}
	s.p2pMu.Lock()
	defer s.p2pMu.Unlock()
	// 发送期间隧道断了或换了代：照旧重建。help 收不到后续流量，会按 P2P 断开回落中转。
	if s.p2pEpoch != epoch || s.p2pToolConn != pc {
		return false
	}
	s.p2pAwaitingResume = false
	// 协助端换了一条 relay 连接，之后再请 relay 保留配对要认这一条。
	s.p2pHelpTag = ready.HelpTag
	return true
}

// setP2PToolConn / clearP2PToolConn 登记、注销 handleToolOverP2P 正在用的连接。
func (s *ShareMode) setP2PToolConn(epoch uint64, pc *P2PConn) {
	s.p2pMu.Lock()
	defer s.p2pMu.Unlock()
	if s.p2pEpoch == epoch {
		s.p2pToolConn = pc
		s.p2pDgramReady = false
	}
}

func (s *ShareMode) markP2PDgramReady(epoch uint64, pc *P2PConn) {
	s.p2pMu.Lock()
	defer s.p2pMu.Unlock()
	if s.p2pEpoch == epoch && s.p2pToolConn == pc {
		s.p2pDgramReady = true
	}
}

func (s *ShareMode) clearP2PToolConn(pc *P2PConn) {
	s.p2pMu.Lock()
	defer s.p2pMu.Unlock()
	if s.p2pToolConn == pc {
		s.p2pToolConn = nil
		s.p2pDgramReady = false
	}
}

func stopP2PSession(mgr shareP2PManager, tunnel *p2p.UDPTunnel, done chan struct{}) {
	// 必须先放信号再关 manager：P2PManager.Close 只 close(stopChan)，其 p2pTimeout
	// 收到后直接 return 而**不往 resultCh 推结果**，光靠关 manager 唤不醒阻塞在
	// resultCh 上的升级 goroutine，每轮会话就会漏一个。
	if done != nil {
		close(done)
	}
	if tunnel != nil {
		tunnel.Close()
	}
	if mgr != nil {
		mgr.Close()
	}
}

// hasLiveP2PTunnel 报告当前是否有存活的 P2P 直连隧道，经心跳与注册上报给 relay 维护
// P2P 租约。只用于让会话快照显示连接方式，隧道去留不看它。
func (s *ShareMode) hasLiveP2PTunnel() bool {
	s.p2pMu.Lock()
	tunnel := s.p2pTunnel
	s.p2pMu.Unlock()
	return tunnel != nil && tunnel.IsAlive()
}

// p2pEpochValid 报告调用方持有的 epoch 是否仍是当前轮次。升级 goroutine 在碰任何
// 共享状态（daemon / 隧道登记）之前都要过这一关。
func (s *ShareMode) p2pEpochValid(epoch uint64) bool {
	s.p2pMu.Lock()
	defer s.p2pMu.Unlock()
	return s.p2pEpoch == epoch
}

// setP2PTunnel 登记本轮隧道；epoch 已失效时返回 false，调用方须立即关掉隧道退出。
func (s *ShareMode) setP2PTunnel(epoch uint64, tunnel *p2p.UDPTunnel) bool {
	s.p2pMu.Lock()
	defer s.p2pMu.Unlock()
	if s.p2pEpoch != epoch {
		return false
	}
	s.p2pTunnel = tunnel
	return true
}

// attachP2PMgr 在同步 Start 完成后把 manager 挂到当前会话，并补投初始化期间暂存的
// PeerAddrReady。epoch 已失效说明 helper 已换代，调用方须关闭这个旧 manager。
func (s *ShareMode) attachP2PMgr(epoch uint64, mgr shareP2PManager) bool {
	s.p2pMu.Lock()
	defer s.p2pMu.Unlock()
	if s.p2pEpoch != epoch {
		return false
	}
	s.p2pMgr = mgr
	if s.p2pPending != nil {
		mgr.HandlePeerAddrReady(s.p2pPending)
		s.p2pPending = nil
	}
	return true
}

// deliverPeerAddrReady 把 relay 信令投给当前 manager；Start 尚未完成时先暂存。
// manager 调用放在 p2pMu 内，避免 helper 换代并发 Close 后仍向旧 manager 投递。
func (s *ShareMode) deliverPeerAddrReady(ready *proto.PeerAddrReady) {
	s.p2pMu.Lock()
	defer s.p2pMu.Unlock()
	if s.p2pMgr == nil {
		copyReady := *ready
		s.p2pPending = &copyReady
		return
	}
	s.p2pMgr.HandlePeerAddrReady(ready)
}

// clearP2PAttempt 仅清理调用方所属轮次的 manager/tunnel 引用，返回是否因此断开了 relay。
// required 模式失败时，校验 epoch 与关闭 relay 必须在同一临界区：否则新 SessionReady 可能
// 在两步之间换代，旧升级 goroutine 随后会误关新 helper 的健康连接。
//
// 本轮正在等续会话（p2pAwaitingResume）时也照关：保留下来的隧道一断，这一轮在 required
// 下就失败了，要和其他失败一样断开重来，不能留在中转上接着等。
func (s *ShareMode) clearP2PAttempt(epoch uint64, closeRelay bool) bool {
	s.p2pMu.Lock()
	if s.p2pEpoch != epoch {
		s.p2pMu.Unlock()
		return false
	}
	wasAwaiting := s.p2pAwaitingResume
	s.p2pMgr = nil
	s.p2pTunnel = nil
	s.p2pPending = nil
	s.p2pToolConn = nil
	s.p2pDgramReady = false
	s.p2pAwaitingResume = false
	closed := false
	if closeRelay {
		s.client.Close()
		closed = true
	}
	s.p2pMu.Unlock()
	if wasAwaiting {
		// 保留期内 P2P 隧道自身断开：p2pAwaitingResume 清零后看门狗会直接退出，
		// 必须在此（锁外）把保留期内经 P2P 按住的键鼠立即抬起。
		tools.ReleaseAllInputs()
	}
	return closed
}

func (s *ShareMode) makeP2PManager(mode p2p.P2PMode) shareP2PManager {
	var mgr shareP2PManager
	stun := s.p2pSTUN()
	if s.newP2PManager != nil {
		mgr = s.newP2PManager(mode, stun, s.client.config.BindIP)
	} else {
		mgr = p2p.NewP2PManager(mode, stun, s.client.config.BindIP)
	}
	// 打洞包要用协助码签 MAC，必须在 Start 之前注入，否则本轮打洞全程发的都是
	// 无 MAC 的包，对端一律丢弃。
	mgr.SetAuthCode(s.code)
	mgr.SetSTUNCandidates(s.client.relaySTUNServers())
	return mgr
}

// toolModeReady 报告工具握手是否已完成。help 端保证「先在 relay 上完成工具握手，
// 才开始 P2P 协商」，所以拿到隧道时它为真即说明这是工具通道而非 SSH 隧道。
func (s *ShareMode) toolModeReady() bool {
	return s.currentDaemonSess().Active()
}

// currentDaemonSess 取当前工具会话（P2P 升级沿用 relay 握手协商出的同一个）。
func (s *ShareMode) currentDaemonSess() proto.Session {
	s.p2pMu.Lock()
	defer s.p2pMu.Unlock()
	return s.daemonSess
}

// currentDaemon 取 daemon 引用。relay 主循环与后台 P2P 升级 goroutine 现在是并发跑的
// （旧实现里 handleTunnel 与 handleTunnelP2P 二选一、互斥），s.daemon 必须加锁访问。
func (s *ShareMode) currentDaemon() *agent.Daemon {
	s.p2pMu.Lock()
	defer s.p2pMu.Unlock()
	return s.daemon
}

// NewShareMode 创建被协助模式。codeFile 非空时，注册成功后把协助码与有效期
// 以 JSON 原子写入该文件，供宿主程序（如管家）稳定读取，无需解析 stdout。
// mirrorCodeFile 非空时再额外写一份到该路径：通道内热升级会用它，让 old share
// 原来的 --code-file 路径在升级后仍由 new share 继续刷新（见 upgradeflags.HostCodeFile）。
// newInstance 为 true 时使用进程内 ClientID，允许 CLI 额外启动独立 share。
func NewShareMode(cfg *Config, sshAddr string, newInstance bool, sbCfg agent.SandboxConfig, codeFile, mirrorCodeFile string) *ShareMode {
	return NewShareModeWithDaemon(cfg, sshAddr, newInstance, false, sbCfg, codeFile, mirrorCodeFile)
}

// NewShareModeWithDaemon 同 NewShareMode，额外指定是否为系统服务监管的实例。
// 服务实例用持久 ClientID（服务重启后代号不变，升级编排靠「重启服务」把协助码接住）。
// 服务启动子进程时带 --new-instance（不参与手工 share 的单实例锁），此时以 serviceManaged
// 为准仍取持久 ClientID。
func NewShareModeWithDaemon(cfg *Config, sshAddr string, newInstance, serviceManaged bool, sbCfg agent.SandboxConfig, codeFile, mirrorCodeFile string) *ShareMode {
	share := &ShareMode{
		client:         NewClient(cfg),
		sshAddr:        sshAddr,
		newInstance:    newInstance,
		serviceManaged: serviceManaged,
		codeFile:       codeFile,
		mirrorCodeFile: mirrorCodeFile,
		sbCfg:          sbCfg,
		minProto:       cfg.MinProto,
	}
	tty, width := consoleInfo(os.Stdout)
	share.console = newTransferProgress(os.Stdout, tty, width)
	// --new-instance 用进程内随机 ID，但服务监管的实例除外：服务重启后必须沿用原来的
	// ClientID，relay 才能复用同一会话与协助码（见 registrationClientID）。
	if newInstance && !serviceManaged {
		share.clientID, _ = generateClientID()
	}
	return share
}

// UseNodeList 开启自动模式（spec 6.1、6.3）：按节点列表选节点，没有能用的列表时连 config.ServerAddr（内置默认节点）。
// hint 是升级前所在节点的地址（--relay-hint，可为空）：第一次选节点时先试它，之后仍是自动模式。
// home 是放列表缓存的家目录，空串表示当前用户的（见 newDirManager）。
// 本程序没有内置根公钥、拿不到主目录时不用列表，照旧只连 config.ServerAddr。要在 Run 之前调用。
//
// config.STUNServer 为空时 STUN 跟着当前连的 relay 走（见 p2pSTUN），调用方不要按默认节点推导它。
func (s *ShareMode) UseNodeList(hint, home string) {
	s.stunFollowsRelay = true
	logf := func(format string, args ...any) { s.printf(format+"\n", args...) }
	if dm := newDirManager(home, logf); dm != nil {
		s.nodes = newShareNodes(dm, s.client.config.Transport, s.client.config.ServerAddr, hint, logf)
	}
}

// LearnNodeList 用于显式模式（--server、REMOTE_RELAY_SERVER）：照旧只连 config.ServerAddr，注册时带上列表位置、
// 收下 relay 转发的列表，记下本机专用地址（spec 6.1、6.5）。不从 CF 取、不选节点。home 同 UseNodeList。
// 本程序没有内置根公钥、拿不到家目录时什么都不学。要在 Run 之前调用。
func (s *ShareMode) LearnNodeList(home string) {
	s.learn = newOfflineDirManager(home, func(format string, args ...any) { s.printf(format+"\n", args...) })
}

// p2pSTUN 是这一轮 P2P 用的 STUN 服务器，UDP 中继也走它。自动模式下用户没给 --stun 时用当前 relay 主机的 3478：
// UDP 中继只认在它那里注册过的会话，share 换到别的节点后还用默认节点的，打洞失败时就中继不了。
func (s *ShareMode) p2pSTUN() string {
	if stun := s.client.config.STUNServer; stun != "" || !s.stunFollowsRelay {
		return stun
	}
	return RelaySTUNAddr(s.client.serverAddr())
}

// RelaySTUNAddr 是 relay 自带的 STUN 地址：relay 主机的 3478 端口。地址里没有主机时返回空串。
func RelaySTUNAddr(server string) string {
	host, _, err := net.SplitHostPort(server)
	if err != nil || host == "" {
		return ""
	}
	return net.JoinHostPort(host, "3478")
}

// Run 运行被协助模式，协助端断开时自动等待新连接
func (s *ShareMode) Run() (string, time.Time, error) {
	defer s.client.Close()
	if s.nodes != nil {
		// 启动时取一次节点列表，之后每 6 小时一次（spec 6.2）。和连接并行，不拖慢第一次连接。
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go s.nodes.dm.Run(ctx)
	}
	if s.console != nil {
		// log 默认写 stderr。stderr 也是终端时多半和 stdout 是同一个窗口，
		// 日志同样要先擦掉进度行再写，否则会接在进度行末尾。
		if tty, _ := consoleInfo(os.Stderr); tty && s.console.tty {
			prev := log.Writer()
			log.SetOutput(s.console.Writer(prev))
			defer log.SetOutput(prev)
			// 同一个窗口里，传输的开始/汇总已经显示过一遍，日志副本只是噪音（stderr 是
			// 终端时也不落盘）。重复分块不上屏，它的日志照写。
			s.console.quietSummaryLogs = true
		}
		s.console.Start()
		defer s.console.Stop()
	}

	// 持久守护：连接/注册/隧道任何环节出错（EOF、relay 重启、网络抖动、协助码过期…）
	// 都【不退出】，一律退避重连重注册，只能由信号（Ctrl+C / systemctl stop）终止。
	// 初次连接+注册也走无限退避：relay 暂时不可达不应让 share 直接退出。

	// 心跳里持续上报 P2P 隧道存活状态，relay 据此维护 P2P 租约（供会话快照显示连接方式）。
	s.client.heartbeatStatusFunc = s.hasLiveP2PTunnel

	s.reconnectWithBackoff()

	// rapidFails：连续"建立即断"的会话数，用于防热循环退避（见 rapidReconnectBackoff）。
	rapidFails := 0
	for {
		rapidFails = s.serveRound(rapidFails)
	}
}

// serveRound 会话主循环的一轮：等协助端、处理隧道；结束后按原因决定原地等新协助端，还是
// 退避重连重注册。rapidFails 见 rapidReconnectBackoff，返回更新后的值。
func (s *ShareMode) serveRound(rapidFails int) int {
	start := time.Now()
	tunnelErr := s.waitAndHandleTunnel()
	sessionDur := time.Since(start)

	if errors.Is(tunnelErr, errNodeMigrated) {
		// 等协助端时已经连上了新节点（排空迁移）：在它上面注册，不是连接出了问题，不算快速断开。
		s.reconnectWithBackoff()
		return 0
	}

	codeExpired := !s.expiresAt.IsZero() && time.Now().After(s.expiresAt)

	if errors.Is(tunnelErr, errOutdatedRelayLimit) {
		// 低版本走中继超时：提示升级，不退出。协助码仍可复用的话原地等新协助端
		//（改用 P2P 直连或升级后重连）；已过期则退避重连换新码——旧码下新协助端
		// join 不进来，原地等待只会空等到 relay 清理会话。
		var limErr *outdatedLimitError
		if errors.As(tunnelErr, &limErr) {
			s.printf("\n[警告] %s\n", limErr.msg)
		} else {
			// 兜底：类型断言失败时退回原始错误，宁可带哨兵前缀也不能吞掉警告。
			s.printf("\n[警告] %v\n", tunnelErr)
		}
		if codeExpired {
			s.println("协助码已过期，正在重连获取新协助码...")
			s.reconnectAfterRound()
			return 0
		}
		s.println("协助码仍有效，等待协助端重新连接或改用 P2P 直连...")
		return 0
	}

	isPeerDisconnect := errors.Is(tunnelErr, ErrPeerDisconnected)

	// 对端断开 + 协助码仍有效 → 在当前连接上等待新的协助端（不重连不退出）
	if isPeerDisconnect && !codeExpired {
		if s.p2pHeldForResume() {
			s.println("\n协助端到中转的连接已断开，P2P 直连仍在，等待其重新接入中转...")
			return 0
		}
		s.printf("\n协助端已断开连接，协助码仍有效: %s\n", formatCode(s.code))
		s.println("等待新的协助端连接...")
		return 0
	}

	// 其余一切情况都【不退出】：含 EOF/隧道正常关闭(tunnelErr==nil，多为 relay 重启
	// 或网络中断)、连接异常、协助码过期。统一退避重连重注册。
	switch {
	case tunnelErr == nil:
		s.println("\n隧道已关闭（relay 重启或网络中断），正在重连...")
	case codeExpired:
		s.println("\n连接中断且协助码已过期，正在重连获取新协助码...")
	default:
		s.printf("\n连接中断: %v，协助码仍有效: %s，正在%s重连...\n", tunnelErr, formatCode(s.code), quicRetryNote(tunnelErr))
	}
	if s.p2pHeldForResume() {
		s.println("（P2P 直连仍在，重连期间工具调用继续走直连）")
	}

	// 防热循环：若隧道"建立后极短时间内即断"，reconnectWithBackoff 可能每次第 1 次
	// 就成功（不退避），连续多次就变成无间隔的疯狂重连、空转 CPU + 锤 relay。这里按
	// 连续快速失败次数线性退避；正常时长的会话重置计数、立即重连（不拖慢正常恢复）。
	var floor time.Duration
	rapidFails, floor = rapidReconnectBackoff(sessionDur, rapidFails)
	if floor > 0 {
		s.printf("（隧道存活仅 %v，连续 %d 次快速断开，%v 后再重连以防空转）\n",
			sessionDur.Round(time.Millisecond), rapidFails, floor)
		time.Sleep(floor)
	}
	s.reconnectWithBackoff()
	return rapidFails
}

// 重连退避参数
const (
	reconnectBaseDelay = 1 * time.Second
	reconnectMaxDelay  = 30 * time.Second
	// rapidReconnectFloor 判定"建立即断"的会话时长阈值：隧道存活短于它即认为陷入
	// 快速失败循环，触发防热循环退避（见 rapidReconnectBackoff）。
	rapidReconnectFloor = 2 * time.Second
)

// reconnectWithBackoff 连接 relay 并注册（register 会按 ClientID 复用会话，或在协助码
// 过期时换新码）。失败按指数退避（1s,2s,4s,…，封顶 30s）【无限重试，永不放弃】——
// share 是持久守护进程，relay 重启 / 弱网瞬断 / 协助码过期都不应让它退出，只能由信号
// 终止。也用于初次连接+注册。
func (s *ShareMode) reconnectWithBackoff() {
	delay := reconnectBaseDelay
	for attempt := 1; ; attempt++ {
		s.client.Close()
		err := s.connect()
		if err == nil {
			err = s.register()
		}
		if s.nodes != nil {
			if err == nil {
				s.nodes.registered(s.client.config.ServerAddr)
			} else {
				s.nodes.failed(err)
			}
		} else if err != nil {
			s.learnFailed(err)
		}
		if err == nil {
			if attempt > 1 {
				s.printf("重连成功（第 %d 次尝试）\n", attempt)
			}
			// 心跳保活绑定 relay 连接生命周期：register 成功即启动，覆盖「等待协助端 /
			// relay 中转 / P2P 转发」全程。relay 对每个 client 有 readIdleTimeout(2min)，
			// 任一阶段静默不发消息都会被判掉线 → DisconnectClient 置 session.Share=nil →
			// 协助端无法 join（standalone 下还会自连内嵌 relay 每 2min 断一次、刷屏重连）。
			// 心跳循环绑定「这一代连接」（Client.hbStop），上一连接的那个已在本轮开头的
			// Close() 里被叫停，故全程只有一个。早先这里靠 IsClosed() 收敛，但 Connect()
			// 会立刻把 closed 复位，30s 的 tick 命不中那几微秒的窗口，旧循环全都活了下来。
			s.client.StartHeartbeatLoop(30 * time.Second)
			return
		}
		line, wait, next := reconnectFailure(attempt, err, delay)
		s.printf("%s", line)
		time.Sleep(wait)
		delay = next
	}
}

// connect 连上 relay：自动模式按节点列表选节点（shareNodes），否则连 config.ServerAddr。调用前 client 应已 Close。
func (s *ShareMode) connect() error {
	if s.nodes != nil {
		return s.nodes.connect(s.client)
	}
	return s.client.Connect()
}

// learnFailed 处理显式模式学列表时的注册失败：指定的 relay 正在排空，拒绝了带列表位置（声明了能力）的注册。
// 显式模式只连这一台、无从改选，之后注册不再带位置，像旧客户端那样被接纳——与没有这个功能时一样。
func (s *ShareMode) learnFailed(err error) {
	var rej *registerRejected
	if s.learn == nil || s.learnDraining || !errors.As(err, &rej) || rej.Code != proto.ErrCodeNodeDraining {
		return
	}
	s.learnDraining = true
	s.printf("[relay] 中转服务 %s 正在排空，不接受带节点列表的新注册；指定了中转服务时不改选，之后按不带节点列表的方式在它上面注册\n",
		s.client.config.ServerAddr)
}

// declaringList 返回注册时带列表位置用的管理器，不带时为 nil：自动模式见 shareNodes.declaresList；显式模式学列表时带，
// 指定的 relay 说过自己在排空后不带（见 learnFailed）。
func (s *ShareMode) declaringList() *dirManager {
	switch {
	case s.nodes != nil:
		if s.nodes.declaresList() {
			return s.nodes.dm
		}
	case !s.learnDraining:
		return s.learn
	}
	return nil
}

// errNodeMigrated 表示等协助端时已经连上了别的节点（排空迁移），要在新节点上重新注册。
var errNodeMigrated = errors.New("已连上新节点，重新注册")

// registerRejected 是 relay 用错误消息拒绝了注册。
type registerRejected struct {
	Code    string
	Message string
}

func (e *registerRejected) Error() string {
	return fmt.Sprintf("register rejected: %s - %s", e.Code, e.Message)
}

// reconnectFailure 决定一次重连失败后打印什么、等多久、下一次的退避间隔。
// 被 relay 封禁时只显示那一句话，并直接按上限间隔等：快速重试无用，解除后自动恢复。
func reconnectFailure(attempt int, err error, delay time.Duration) (line string, wait, next time.Duration) {
	if errors.Is(err, proto.ErrBlocked) {
		return fmt.Sprintf("连接失败(第 %d 次): %s %s 后重试...\n", attempt, proto.BlockedMessage, reconnectMaxDelay),
			reconnectMaxDelay, reconnectMaxDelay
	}
	next = delay * 2
	if next > reconnectMaxDelay {
		next = reconnectMaxDelay
	}
	return fmt.Sprintf("连接失败(第 %d 次): %v；%s 后%s重试...\n", attempt, err, delay, quicRetryNote(err)), delay, next
}

// rapidReconnectBackoff 根据上一会话存活时长与连续快速失败次数，决定重连前的退避。
// 会话存活 ≥ rapidReconnectFloor（正常时长）→ 重置计数、不退避，保证正常断连快速恢复；
// 短于阈值（建立即断）→ 计数 +1，按次数线性退避（1s,2s,…，封顶 reconnectMaxDelay），
// 避免无退避地疯狂重连。返回新计数与应 sleep 的时长。
func rapidReconnectBackoff(sessionDur time.Duration, rapidFails int) (int, time.Duration) {
	if sessionDur >= rapidReconnectFloor {
		return 0, 0
	}
	rapidFails++
	delay := time.Duration(rapidFails) * time.Second
	if delay > reconnectMaxDelay {
		delay = reconnectMaxDelay
	}
	return rapidFails, delay
}

// register 向 relay 注册并获取协助码
func (s *ShareMode) register() error {
	clientID, err := s.registrationClientID()
	if err != nil {
		return err
	}
	hostInfo := sysinfo.Summary()
	// P2P 租约：重连时告诉 relay 隧道是否仍通，供会话快照显示连接方式。恒发字段（含 false），
	// relay 靠「字段存在」区分「明确断开」与「无上报能力（旧客户端）」。
	p2pAlive := s.hasLiveP2PTunnel()
	req := &proto.RegisterRequest{
		ClientID: clientID, Version: version.Info(), Host: hostInfo, SupportsUpdateNotice: true,
		SupportsStickyCode: true,
		P2PAlive:           &p2pAlive,
		Caps:               s.client.relayCapsDeclaration(),
	}
	// 携带进程内缓存的码：首次注册为空；重连（含 relay 重启、掉线超宽限）时请 relay 原样复用，
	// 使码在本进程存活期间不变。旧 relay 忽略这两个字段并按旧逻辑发码。换了节点时不带（见 codePrefix）。
	moved := s.code != "" && !s.sameCodeNode()
	// 本轮 P2P 直连在掉线期间一直通着，就请 relay 保留与那个协助端的配对，免得它被踢下线、
	// 还得重新加入再证明一遍身份。换了节点时不请求：新节点上没有那个会话，码也会换。
	keepHelp := ""
	if !moved {
		req.RequestCode, req.ReuseToken = s.code, s.reuseToken
		keepHelp = s.keepHelpTag()
		req.KeepHelp = keepHelp
	}
	if dm := s.declaringList(); dm != nil {
		// 带上缓存的列表位置：relay 手里的列表更新时随响应下发；也是能力声明，relay 据此对排空、停用的节点回错误码。
		// 没有列表时默认地址上的 relay 说过自己在排空就不带，见 shareNodes.failedOffList、learnFailed。
		serial, keySerial := dm.Position()
		req.DirectorySerial, req.DirectoryKeySerial = &serial, keySerial
	}
	if err := s.client.SendMessage(proto.MsgRegisterRequest, req); err != nil {
		return err
	}

	// 同 HelpMode.join：relay 收下请求却不应答时，裸 ReadMessage 会永久阻塞。share 的
	// reconnectWithBackoff 靠 register 返回 error 才会进下一轮重试，卡在这里就等于整个
	// 重连循环停摆，协助码再也不刷新。
	msg, err := s.client.readReply("注册应答")
	if err != nil {
		return err
	}

	if msg.Type == proto.MsgError {
		var errMsg proto.ErrorMessage
		_ = proto.DecodePayload(msg, &errMsg)
		if errMsg.Code == proto.ErrCodeClientIDConflict {
			// 不退出：另一个进程可能随后被停掉，退避重试即可自动接管。醒目提示每轮冲突只打
			// 一次，之后的重试只剩 reconnectWithBackoff 的单行失败日志。
			if !s.conflictHinted {
				s.conflictHinted = true
				s.printf("\n[!] %s\n    （例如旧版 share 仍在后台运行：结束它即可，本进程会自动接管）\n", errMsg.Message)
			}
		}
		return &registerRejected{Code: errMsg.Code, Message: errMsg.Message}
	}
	if msg.Type != proto.MsgRegisterResponse {
		return fmt.Errorf("unexpected response: %s", msg.Type)
	}

	var resp proto.RegisterResponse
	if err := proto.DecodePayload(msg, &resp); err != nil {
		return err
	}
	// 收到应答只说明那一刻 relay 发来的数据还过得来。协助码一显示出来，用户就会把它交给协助端；这条连接要是已经
	// 收不到 relay 发来的数据（被网络干扰时可能从握手、注册之后就开始丢），会话就绪、协助端的请求都到不了，显示出来
	// 的协助码根本用不了。所以先确认一次再显示，不通就当这次注册失败：什么都不显示、不写协助码文件，退避后重连
	// （auto 模式下 TCP 收不到数据时优先用 QUIC）。放在改任何状态之前：失败的这一次不留痕迹，换码提示等下一次照常给。
	if err := s.client.probeDownlink(downlinkProbeTimeout); err != nil {
		return err
	}
	switch {
	case s.nodes != nil:
		s.nodes.dm.Offer(resp.Directory, "relay "+s.client.config.ServerAddr)
	case s.learn != nil:
		s.learn.Learn(resp.Directory, s.client.config.ServerAddr, s.client.peerFingerprint())
	}
	s.relayDraining = resp.NodeStatus == directory.StatusDraining
	prevCode := s.code
	redactCode(resp.Code) // 先登记，下面的协助信息块、换码提示写进日志文件时才换得掉（spec 6.8）
	if prevCode != "" && prevCode != resp.Code {
		// 码换了，旧协助端已经无法用原码重新加入；跨重连保留下来的 P2P 隧道也到此为止，
		// 不能让它凭旧码的会话继续持有工具权限，并把旧协助端可能按住的键鼠抬起。
		tools.ReleaseAllInputs()
		s.endP2PSession()
	}
	// 只认自己请求过的保留：没声明 KeepHelp 时 relay 也不该回这个字段。
	s.setRelayKeptHelp(keepHelp != "" && resp.HelpKept && prevCode == resp.Code)
	s.code = resp.Code
	s.codePrefix, s.codeAddr, s.codeFPs = s.nodes.currentPrefix(), s.client.config.ServerAddr, s.relayFPs()
	s.relayDgram.Store(resp.Datagram) // 续会话(HelpKept)时 relay 按两端能力给出；首次注册恒 false，等 SessionReady 再更新
	s.reuseToken = resp.ReuseToken    // 旧 relay 不发：置空，之后不带令牌（旧 relay 本就忽略 request_code）
	s.codeSticky = resp.CodeSticky
	if resp.ExpiresAt == 0 && resp.CodeSticky {
		s.expiresAt = time.Time{}
	} else {
		s.expiresAt = time.Unix(resp.ExpiresAt, 0)
	}
	notice := codeChangeNotice(prevCode, resp.Code, resp.CodeSticky)
	if moved && prevCode != resp.Code {
		notice = nodeChangeNotice(prevCode, resp.Code, s.relayLabel())
	}
	if notice != "" {
		s.printf("\n[!] %s\n", notice)
	} else if prevCode == "" && !resp.CodeSticky && !s.stickyHinted {
		s.stickyHinted = true
		s.printf("\n[提示] 中转服务版本较旧，不支持固定协助码：协助码按有效期到期，重连或过期后可能变更。\n")
	}
	s.client.setRelaySTUN(resp.STUNServers)
	s.conflictHinted = false
	node := s.nodes.currentNode()
	instructions := formatShareInstructions(resp.Code, hostInfo, s.client.config, node, s.expiresAt)
	s.printf("\n================ 请复制给你的 AI 助手（支持 MCP 即可） ================\n%s\n", instructions)
	s.println("========================================================")
	// 整段复制到系统剪贴板，让未配置 MCP 的协助端也能直接按文案中的指南完成安装。
	// 首次注册与重连刷新 code 都走到这里，剪贴板始终包含最新协助信息。
	if err := clipboardCopy(instructions); err == nil {
		s.println("（以上协助信息已复制到剪贴板）")
	}
	// 升级提示放在协助信息块之外：不进剪贴板，避免被原样转给协助端。
	// 「即将停止服务」的离开提示与常规「有新版本」提示分开去重：前者由 relay 根据最低版本
	// 下发，升级后不再出现；后者仍按更到最新版本判断。两个提示各自独立判断、互不吞掉
	//（此前用 else-if，持续下发的弃用提醒会把带平台下载链接的升级提示整个吞掉）。
	if resp.DeprecatedNotice != "" && !s.deprecatedHinted {
		s.deprecatedHinted = true
		s.printf("\n[警告] %s\n\n", resp.DeprecatedNotice)
	}
	if !s.updateHinted || (resp.LatestVersion != "" && resp.LatestVersion != s.lastHintedVersion) {
		downloadURL, releasePage := updateLinks(node, resp.UpdateInfo)
		if n, ok := update.CheckSelf(version.Info(), resp.LatestVersion, downloadURL, releasePage); ok {
			s.updateHinted = true
			s.lastHintedVersion = resp.LatestVersion
			s.printf("\n[提示] %s\n\n", n)
		}
	}
	// 自升级：第三方节点下一律不提供可执行信息（见 selfUpdateInfo）；未启用时 Offered 是空操作。
	if s.selfUpdate != nil {
		s.selfUpdate.Offered(selfUpdateInfo(node, resp.UpdateInfo))
	}
	s.println("等待协助端连接...")
	s.writeCodeFile()
	return nil
}

// sameCodeNode 报告现在连的是不是注册 code 的那台 relay：
//   - 注册时和现在都在列表节点上：比前缀。前缀相同就是同一个节点，地址、指纹可以随列表更新而变；前缀不同就是换了
//     节点，地址相同也一样（地址可能换给了别的节点）。
//   - 注册时和现在都不在列表节点上（显式模式、一直没有列表）：比地址，与没有节点列表时一样。
//   - 一边在列表节点上、一边不在（第一次运行没有列表，列表随注册响应才下发；列表失效后回到默认地址）：比证书指纹，
//     看两次是不是同一个节点的证书。不按地址认：同一台 relay 可以有几个地址，同一个地址也可能出示别人的证书。
//     也不再读一次列表：注册前后列表可能变得读不了。
func (s *ShareMode) sameCodeNode() bool {
	onNode := s.nodes.currentNode() != nil
	switch {
	case onNode && s.codePrefix != "":
		return s.nodes.currentPrefix() == s.codePrefix
	case !onNode && s.codePrefix == "":
		return s.client.config.ServerAddr == s.codeAddr
	default:
		return fpOverlap(s.codeFPs, s.relayFPs())
	}
}

// relayFPs 是现在所连 relay 的证书指纹：在列表节点上时是该节点在列表里的 tls_fps（同一个节点可以有几张证书），
// 否则是这条连接出示的那一个（明文连接没有）。
func (s *ShareMode) relayFPs() []string {
	if n := s.nodes.currentNode(); n != nil {
		return slices.Clone(n.TLSFPs)
	}
	if fp := s.client.peerFingerprint(); fp != "" {
		return []string{fp}
	}
	return nil
}

// fpOverlap 报告两组证书指纹有没有共同的一个（不分大小写，空串不算）。
func fpOverlap(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if x != "" && strings.EqualFold(x, y) {
				return true
			}
		}
	}
	return false
}

// relayLabel 是提示里现在所连中转服务的写法：列表节点写名称（前缀），否则写地址。
func (s *ShareMode) relayLabel() string {
	if n := s.nodes.currentNode(); n != nil {
		return "节点 " + nodeLabel(*n)
	}
	return "中转服务 " + s.client.config.ServerAddr
}

// nodeChangeNotice 是换了节点后协助码变了的提示：码只在发它的节点上有效。
func nodeChangeNotice(prev, cur, relay string) string {
	return fmt.Sprintf("已改用%s，原协助码 %s 只在原节点上有效，协助码已变更为 %s，请把新码告知协助端", relay, formatCode(prev), formatCode(cur))
}

func (s *ShareMode) registrationClientID() (string, error) {
	// 服务实例用单独的持久 ID 文件：重启不变（relay 复用会话与协助码），又不与该用户
	// 手工 share 的 ID 冲突——两者现在各持一把实例锁，可以并发运行。
	if s.serviceManaged {
		return GetOrCreateServiceClientID()
	}
	if s.newInstance {
		return s.clientID, nil
	}
	return GetOrCreateClientID()
}

// writeCodeFile 把协助码、中转服务地址与有效期原子写入 codeFile（先写 .tmp 再 rename），
// 供宿主程序读取。失败仅记日志，不影响协助流程。重连刷新 code 时会覆盖写入。
// mirrorCodeFile 非空时再写一份（升级后保持 old 原路径继续刷新）。
//
// server 必须一起给：光有协助码，协助端并不知道该去哪台 relay 找它——而实际连的那台是
// 「编译期默认值 → REMOTE_RELAY_SERVER → --server → 补默认端口 → --standalone 改写」
// 一路算出来的，宿主程序无从推断（standalone 下更是跟命令行上写的完全不是一回事）。
// 自动模式下还可能是按节点列表选的哪个节点；在列表节点上时写的是列表里的地址，见 publicAddr。
func (s *ShareMode) writeCodeFile() {
	payload := struct {
		Code      string `json:"code"`
		Server    string `json:"server"`
		ExpiresAt int64  `json:"expiresAt"`
	}{Code: s.code, Server: s.publicAddr()}
	if !s.expiresAt.IsZero() {
		payload.ExpiresAt = s.expiresAt.Unix() // 0 = 本进程存活期间一直有效
	}

	data, err := json.Marshal(payload)
	if err != nil {
		log.Printf("写协助码文件失败(marshal): %v", err)
		return
	}

	for _, path := range []string{s.codeFile, s.mirrorCodeFile} {
		if path != "" {
			writeCodeFileTo(path, data)
		}
	}
}

// publicAddr 是给协助端用的中转服务地址（协助码文件里的 server）：在列表节点上时是列表里的地址（listedAddr，
// 本机专用地址协助端多半连不上），否则是实际连的地址。协助信息里「中转服务」一行同此。
func (s *ShareMode) publicAddr() string {
	if n := s.nodes.currentNode(); n != nil {
		return listedAddr(n, s.client.config.ServerAddr)
	}
	return s.client.config.ServerAddr
}

// writeCodeFileTo 原子写单个协助码文件（.tmp + rename，0600）。失败仅记日志。
func writeCodeFileTo(path string, data []byte) {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		log.Printf("写协助码文件失败(write %s): %v", path, err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		log.Printf("写协助码文件失败(rename %s): %v", path, err)
		os.Remove(tmp)
	}
}

// waitAndHandleTunnel 等待协助端连接，然后处理隧道。
//
// P2P 改为后台热升级：relay 主循环常驻，隧道打通并**双向证实**后才把流量切过去。
//
// 旧实现在这里同步等 P2P 结果、再二选一进 handleTunnel / handleTunnelP2P。但 UDP
// 打洞的成功判定天然是单向的（收到对方一个包就宣告成功、不等回应），两端完全可能
// 得出相反结论：share 认为通了就一头扎进 P2P 隧道死等 mode header（要 60s
// peerTimeout 才醒）且期间根本不读 relay，而 help 认为没通、在 relay 上发 ToolHello
// 无人应答 → MCP connect 报 "handshake failed: i/o timeout"。
// 现在 relay 永远有人读，P2P 成不成都不影响会话可用。
//
// relay 断开（含 relay 重启时读到的 EOF）而工具 P2P 隧道还通着时，本轮结束时不收尾，
// 隧道与会话密钥留给下一轮：重注册时 relay 保留了协助端配对（只是 share 这一侧闪断），
// 直接接着用；否则等协助端带着续会话证明重新加入、share 校验通过，继续沿用；证明缺失或
// 不对（换了协助端、对端是旧版本），照旧拆掉旧隧道重新协商。
func (s *ShareMode) waitAndHandleTunnel() (err error) {
	// 自升级的空闲判据是「协助端是否在会话里」，**不是**本函数是否在跑：share 与服务
	// 绝大多数时间停在本函数开头的「等待协助端连接...」上，把整轮都算忙等于 auto 模式
	// 永远等不到切换窗口（实机验证发现：日志停在下载完成，之后再无切换尝试）。
	// 协助端接入那一刻才置忙，本轮结束释放；waitSessionReady 里提前到达的 ToolHello
	// 同样视为协助端已到，见 waitSessionReady 的 onToolHello 回调。
	busyMarked := false
	beginBusy := func() {
		if !busyMarked {
			busyMarked = true
			s.markSessionBusy()
		}
	}
	defer func() {
		if busyMarked {
			s.releaseSessionBusy()
		}
	}()
	// 必须在 waitSessionReady 之前开新一轮：ShareMode 对象跨会话复用，daemonSess 不清
	// 就会永久为真，之后每个纯 SSH 会话都被误判成工具模式、走 8s mode header 超时，
	// 而 SSH 的首字节要等用户真正开连接（可能几分钟）——直连被白白掐掉，
	// --p2p required 下更会每 8s 拆一次健康会话。
	// 放在前面还顺带保证：会话重同步窗口里（waitSessionReady 内）收到的 ToolHello
	// 所设的 key 属于本轮，不会被随后的 begin 抹掉。
	//
	// 唯一的例外是上一轮保留下来的 P2P 隧道（kept）：它要等 SessionReady 里的续会话
	// 证明来定去留，不能先拆。等待期间若先来了 ToolHello，说明对端在重新握手，
	// 旧隧道不再沿用，先开新一轮再处理（见 onToolHello）。
	epoch, sessionDone, kept, helpKept := s.startP2PRound()
	// 本轮收尾。顺序有意如下：
	//  1) 先抬键。抬键不以"隧道保不保留"为条件——协助端浏览器崩溃时隧道往往还通着，
	//     恰恰是本项要治的场景。没接入过（纯 SSH 轮次）时 busyMarked 为 false：那是真
	//     没注入过，别去和别人的注入抢锁。等锁上限 5 秒，拿不到就放弃——不能为了抬键
	//     把收尾拖住、逼主循环延迟重连。
	//  2) 再决定 P2P 去留。交给 holdP2PForResume：它内部先做只读判据、再持锁复核一次，
	//     返回 true 才算真正保留成功。不能拿只读判据单独当结论——判据与加锁之间隧道可能断。
	defer func() {
		if busyMarked || kept {
			tools.ReleaseAllInputs()
		}
		// 以 holdP2PForResume 的返回值为准：它在加锁后会再复核一次，若判据与加锁之间隧道
		// 刚好断掉，会返回 false。此时不能起看门狗、更不能跳过 endP2PSession，否则 P2P
		// manager/tunnel 要拖到下一轮 beginP2PSession 才回收。
		if s.holdP2PForResume(err) {
			// 保留期内隧道还通着，不会有下一轮收尾来兜底。协助端若已崩溃，
			// 这个看门狗负责把仍按住的键抬起来（见 startResumeInputWatchdog）。
			s.startResumeInputWatchdog()
			return
		}
		s.endP2PSession()
	}()

	if helpKept {
		// relay 保留了协助端配对：会话在 relay 上已经是配好的，不会再有 SessionReady。
		// 协助端仍在会话里，先置忙再进主循环。
		beginBusy()
		if kept {
			s.println("已重新接入中转，协助端仍在线，继续使用 P2P 直连")
		} else {
			s.println("已重新接入中转，协助端仍在线（P2P 直连已断开，改走中转）")
		}
		return s.handleTunnel()
	}

	ready, err := s.waitSessionReady(func() {
		beginBusy()
		if kept {
			tools.ReleaseAllInputs()
			epoch, sessionDone = s.beginP2PSession()
			kept = false
		}
	})
	if err != nil {
		return err
	}
	// 协助端已接入：从这里到本轮结束都算忙，自升级不得切换。
	beginBusy()
	s.printPeerJoined(ready)

	if kept && s.tryResumeP2P(ready) {
		s.println("协助端已重新接入中转（续会话校验通过），继续使用 P2P 直连")
		return s.handleTunnel()
	}
	if kept {
		// 没有证明、证明不对或隧道已断：按新协助端处理，旧隧道必须拆掉并抬起旧端按住的键。
		tools.ReleaseAllInputs()
		epoch, sessionDone = s.beginP2PSession()
	}
	s.setP2PHelpTag(epoch, ready.HelpTag)

	s.launchP2PUpgrade(ready.SessionID, epoch, sessionDone)

	s.println("开始中转转发流量（P2P 将在后台尝试升级）...")
	return s.handleTunnel()
}

// printPeerJoined 打印协助端接入的提示与对端信息。
func (s *ShareMode) printPeerJoined(ready *proto.SessionReady) {
	s.println("协助端已连接！")
	if ready.PeerVersion != "" {
		s.printf("对端版本: %s\n", ready.PeerVersion)
	}
	if ready.PeerHost != "" {
		s.printf("对端标识: %s\n", ready.PeerHost)
	}
}

// refuseP2PForLegacyPeer 协商到 v1 之后停掉本轮 P2P。停止打洞的理由见 handleRelayToolHello。
//
// 这里**不**处理 --p2p required：那种组合在握手阶段就被拒了（handleRelayToolHello 回
// Accept:false 并附理由），根本走不到这里，会话也就不存在"要不要拆掉中转"的问题。
// 早先这里有一段 required 就 Close 的收尾，在握手级拒绝落地之后成了死代码 —— 留着
// 只会让人以为 share 还有第二条兜底路径，实际永远不执行。
//
// 能走到这里的只有 auto：没有 P2P 只是功能降级，会话继续走中转。
func (s *ShareMode) refuseP2PForLegacyPeer() {
	if p2p.ParseP2PMode(s.client.config.P2PMode) == p2p.P2PModeDisabled {
		return
	}
	s.endP2PSession()
	log.Printf("对端为旧版本（工具协议 v1），已停止 P2P 尝试，本次会话全程使用中转")
}

// launchP2PUpgrade 只负责启动后台任务，绝不在 relay 读循环的关键路径里执行 Start。
// Start 包含多轮 STUN/NAT 探测，UDP 被限制时可能耗时数十秒；同步执行会让 share 无法
// 读取紧随 SessionReady 到达的 ToolHello，最终撞上 help 端 15 秒握手超时。
func (s *ShareMode) launchP2PUpgrade(sessionID string, epoch uint64, sessionDone <-chan struct{}) {
	mode := p2p.ParseP2PMode(s.client.config.P2PMode)
	if mode == p2p.P2PModeDisabled {
		return
	}
	// 工具握手若已在 waitSessionReady 的重同步窗口里完成，且谈成的是 v1，这里就别启动了
	// —— 能省下一轮 STUN 探测和一组 UDP 端口。
	//
	// 注意这条路径是少数派：正常时序下 ToolHello 在 SessionReady 之后才到，本函数先跑，
	// 此时会话还没版本可言，守卫不会触发。真正的收尾在 handleRelayToolHello →
	// refuseP2PForLegacyPeer，那里也说明了为什么地址通告已经拦不住。
	if s.currentDaemonSess().Legacy() {
		// 与 handleRelayToolHello 里走同一条收尾逻辑：两条路径只是握手早到还是晚到的
		// 区别，用户看到的结果不该因此不同（尤其 required 模式下是否拆掉 relay）。
		// 正常时序下握手在本函数之前完成，那边已经收过尾，这里是晚到路径的兜底。
		s.refuseP2PForLegacyPeer()
		return
	}

	go func() {
		mgr := s.makeP2PManager(mode)
		mgr.SetRelayConn(s.client)
		resultCh, startErr := mgr.Start(sessionID, true)
		if startErr != nil {
			log.Printf("P2P manager start failed: %v", startErr)
			dropped := s.clearP2PAttempt(epoch, mode == p2p.P2PModeRequired)
			mgr.Close()
			if dropped {
				s.println("P2P 直连失败，--p2p required 下不接受中转，断开重试...")
			}
			return
		}
		if !s.attachP2PMgr(epoch, mgr) {
			mgr.Close()
			return
		}
		s.upgradeToP2P(mgr, resultCh, epoch, mode, sessionDone)
	}()
}

// upgradeToP2P 后台等打洞结果，成功则把流量切到隧道。auto 模式下全程「失败即静默留在
// relay」；required 模式下失败必须让会话失败——用户明确表示不接受中转，不能悄悄降级。
func (s *ShareMode) upgradeToP2P(mgr shareP2PManager, resultCh <-chan p2p.P2PResult, epoch uint64, mode p2p.P2PMode, sessionDone <-chan struct{}) {
	// abandon 收拾隧道与 manager；required 模式下额外拆掉 relay 连接，让 handleTunnel
	// 返回错误、由 Run 的重连循环重来，而不是留在它不接受的中转上。
	abandon := func(tunnel *p2p.UDPTunnel, reason string) {
		dropped := s.clearP2PAttempt(epoch, mode == p2p.P2PModeRequired)
		if tunnel != nil {
			tunnel.Close()
		}
		mgr.Close()
		if dropped {
			log.Printf("P2P required but failed (%s), dropping session", reason)
			s.println("P2P 直连失败，--p2p required 下不接受中转，断开重试...")
		}
	}

	var result p2p.P2PResult
	var ok bool
	select {
	case result, ok = <-resultCh:
	case <-sessionDone:
		// 会话已结束。不能只等 resultCh：manager 被 Close 时不会往它推任何东西，
		// 干等就是永久泄漏一个 goroutine。
		mgr.Close()
		return
	}
	if !ok || result.Tunnel == nil {
		reason := "negotiation produced no tunnel"
		if result.Err != nil {
			reason = result.Err.Error()
			log.Printf("P2P negotiation failed: %v", result.Err)
		} else {
			s.println("P2P 未建立，继续使用中转（不影响使用）")
		}
		// 必须关掉 manager：否则它的 backgroundRetry 会继续打洞，之后成功了就往
		// 没人读的 resultCh 塞一条隧道，那条隧道既不会被使用也不会被关闭。
		abandon(nil, reason)
		return
	}
	tunnel := result.Tunnel
	// 会话可能在打洞期间就结束了（对端断开 / relay 抖动）——此时这条隧道属于上一轮，
	// 绝不能拿它去动新一轮的 daemon。
	if !s.setP2PTunnel(epoch, tunnel) {
		tunnel.Close()
		return
	}

	// 工具模式与 SSH 模式对 mode header 的等待策略必须区分：
	//   - 工具模式：help 已完成 relay 握手才开始打洞，mode header 应立刻就到，
	//     等不到就是反方向不通 → 限时等待，超时关隧道回退 relay。
	//   - SSH 模式：隧道建成后要等用户真正发起 SSH 连接才有第一个字节，可能是几分钟，
	//     **不能**设超时，否则会把好端端的 SSH 直连掐掉。
	if s.toolModeReady() {
		toolMode, _, err := ReadModeHeaderTimeout(tunnel, p2pModeHeaderTimeout)
		if err != nil {
			log.Printf("P2P mode header not received (%v), tool traffic stays on relay", err)
			abandon(tunnel, "mode header timeout")
			return
		}
		if !toolMode {
			log.Printf("P2P tunnel carried SSH bytes while in tool mode, staying on relay")
			abandon(tunnel, "unexpected SSH bytes on tool-mode tunnel")
			return
		}
		s.handleToolOverP2P(tunnel, epoch)
		// 隧道用完即断。required 下同样不接受降级到 relay —— abandon 会据此断会话。
		abandon(nil, "P2P tunnel closed")
		return
	}

	toolMode, consumed, err := ReadModeHeader(tunnel)
	if err != nil {
		abandon(tunnel, "mode header read error")
		return
	}
	if toolMode {
		s.handleToolOverP2P(tunnel, epoch)
		abandon(nil, "P2P tunnel closed")
		return
	}
	s.println(tunnel.Describe() + "已建立，SSH 流量改走该通道...")
	// 只记日志，不动 relay 连接。
	//
	// handleSSHTunnelP2P 对任何隧道读错误都返回 ErrPeerDisconnected，包括「relay 健康、
	// 只是 P2P 断了」。这种情况下 SSH 流量会自然回落到 relay 主循环的 TunnelData 分支，
	// 会话照常。真的是对端断开时，relay 会推 PEER_DISCONNECTED，handleTunnel 自会返回
	// ErrPeerDisconnected 走保留协助码的快速路径。
	// 早先在这里 s.client.Close() 是错的：它让 ReadMessage 报「use of closed network
	// connection」，Run 落进 default 分支去 reconnectWithBackoff → register()，
	// 白白换掉协助码并重新打印。
	if sshErr := s.handleSSHTunnelP2P(tunnel, consumed[:]); sshErr != nil {
		log.Printf("SSH over P2P ended: %v", sshErr)
	}
	abandon(nil, "SSH over P2P ended")
}

// errRelayServer relay 明确回了错误（MsgError）。它不是连接层面的断开，本轮的 P2P 隧道
// 不跨它保留。
var errRelayServer = errors.New("server error")

// errOutdatedRelayLimit relay 因为客户端版本过低、中继单次使用超时主动断开。
// 与普通 relay 错误区分：本端提示用户升级，但不退出进程（协助码仍可复用，等新协助端或用 P2P）。
var errOutdatedRelayLimit = errors.New("outdated relay limit")

// outdatedLimitError relay 限时断开错误：哨兵（errOutdatedRelayLimit）供程序判断，
// msg 是 relay 下发的给人看的提示文案。serveRound 展示时只取文案，不把内部哨兵前缀
// 带进终端。
type outdatedLimitError struct{ msg string }

func (e *outdatedLimitError) Error() string { return errOutdatedRelayLimit.Error() + ": " + e.msg }
func (e *outdatedLimitError) Unwrap() error { return errOutdatedRelayLimit }

// waitSessionReady 等待会话就绪。onToolHello 在处理 relay 上的 ToolHello 之前调用（可为 nil）。
func (s *ShareMode) waitSessionReady(onToolHello func()) (*proto.SessionReady, error) {
	// 等新协助端本来就是无限期的，但连接得是通的：relay 对每个心跳都回一个（约 30 秒一次），超过 relaySilenceTimeout
	// 一个字节都没收到，就是连接已经不通了，返回 *relaySilentError 去重连（重连后注册时还收不到数据、或者短时间内
	// 又这样静默一次，auto 模式下之后先拨 QUIC）。否则 relay 发来的数据被网络丢掉时，share 会一直停在「等待协助端连接...」，而协助端加入的消息永远
	// 到不了：心跳照常发得出去（写不失败），TCP keepalive 也照常有回应，别的办法都发现不了。
	//
	// readIdle 每次读连接之前重新推 deadline，不会打断健康的等待，也不会沿用上一轮 handleTunnel 留下的那个：
	// 「协助端断开→协助码仍有效→回来等新协助端」这条路要是被它在到点时打断，就白白做一整轮重连。
	//
	// 排空迁移（spec 6.3）只在这里做：没有协助端连着。进来时看一次，之后每收到心跳回应（约 30 秒一次）再看一次，
	// 不另起定时器，也不打断读：json 解码器读超时后就不能再用了。迁移时要拨别的节点，这期间不读当前连接；
	// 恰好此时加入的协助端会随旧连接一起断开，要用新码重新加入。
	check := true
	for {
		if check && s.nodes != nil && s.nodes.migrate(s.relayDraining, s.client.peerFingerprint()) {
			return nil, errNodeMigrated
		}
		check = false
		msg, err := s.client.readIdle(relaySilenceTimeout)
		if err != nil {
			return nil, err
		}

		switch msg.Type {
		case proto.MsgSessionReady:
			var ready proto.SessionReady
			if err := proto.DecodePayload(msg, &ready); err != nil {
				return nil, err
			}
			s.relayDgram.Store(ready.Datagram)
			return &ready, nil
		case proto.MsgHeartbeat:
			s.handleRelayHeartbeat(msg)
			check = true
		case proto.MsgToolHello:
			// 会话重同步窗口（协助端重连 / session 切换）可能收到工具通道消息。
			// ToolHello 必须在 relay 上就地应答，并把 daemon 从可能残留的旧 P2P
			// 连接切回 relay。
			if onToolHello != nil {
				onToolHello()
			}
			if err := s.handleRelayToolHello(msg); err != nil {
				return nil, err
			}
		case proto.MsgToolReq, proto.MsgToolCancel, proto.MsgDeskReport:
			if d := s.currentDaemon(); d != nil {
				d.Inject(msg)
			}
		case proto.MsgError:
			var errMsg proto.ErrorMessage
			proto.DecodePayload(msg, &errMsg)
			return nil, fmt.Errorf("%w: %s - %s", errRelayServer, errMsg.Code, errMsg.Message)
		default:
			log.Printf("Unexpected message: %s", msg.Type)
		}
	}
}

// handleToolOverP2P 在已建成的 P2P 隧道上跑工具通道。
//
// 返回即代表隧道不可用，**不再判死整个会话**：relay 主循环一直在跑，daemon 的响应
// 出口会被切回 relay，工具调用继续可用。旧实现在这里 return ErrPeerDisconnected，
// P2P 一有闪失就把整条会话报废，是本次要修掉的行为之一。
func (s *ShareMode) handleToolOverP2P(tunnel *p2p.UDPTunnel, epoch uint64) {
	pc := NewP2PConn(tunnel)
	// 登记给续会话：relay 断开后协助端重新加入时，确认要经这条连接发回去。
	s.setP2PToolConn(epoch, pc)
	defer func() {
		s.clearP2PToolConn(pc)
		tunnel.Close()
		// 隧道已死，主动把 daemon 出口切回 relay，不必干等 help 重发 ToolHello。
		s.swapDaemonToRelay(epoch)
	}()

	swapped := false
	udpRelayNoteLogged := false
	directP2P := tunnel.Path() == proto.P2PPathDirect
	// 多 lane：P2P 工具隧道已经就绪，且会话协商过 StreamLanes，就把 relay 连接作为
	// 第二通道挂上。主出口此刻仍可能是 relay（还没收到走 P2P 的真实请求），但两条
	// 路都已可用，桌面帧可以开始交替分发——接收到哪条都不影响（lane 独立排序）。
	if d := s.currentDaemon(); d != nil && s.currentDaemonSess().StreamLanes && s.client != nil {
		d.SetLane1(s.client)
	}
	defer func() {
		if d := s.currentDaemon(); d != nil {
			d.SetLane1(nil)
		}
	}()

	for {
		msg, err := pc.ReadMessage()
		if err != nil {
			log.Printf("P2P tool channel closed (%v), tool traffic falls back to relay", err)
			return
		}
		if !s.p2pEpochValid(epoch) {
			return // 会话已翻篇，这条隧道上的一切都不该再影响 daemon
		}
		switch msg.Type {
		case proto.MsgHeartbeat:
			// 回 pong。这是对端判断「反方向也通」的唯一依据：打洞成功只证明我收得到
			// 它，不证明它收得到我。不回这个 pong，对端就会放弃 P2P 留在 relay
			// （旧版 share 正是如此，属预期内的向后兼容降级）。
			//
			// 注意这里**不能**顺手把出口切到隧道：发出 pong 不等于 pong 到达。若
			// share→help 方向不通，对端探活会超时并留在 relay，而我已经把响应写向
			// 一条它根本收不到的隧道——请求从 relay 来、响应进黑洞，要等 60s
			// peerTimeout 才暴露。切换的时机放到下面收到真实请求时。
			if err := pc.SendMessage(proto.MsgHeartbeat, &proto.Heartbeat{Timestamp: time.Now().Unix()}); err != nil {
				log.Printf("P2P probe pong failed (%v), staying on relay", err)
				return
			}
		case proto.MsgToolHello:
			// 向后兼容：旧版 help 会在 P2P 隧道上做完整工具握手（而非探活 + 复用 key）。
			//
			// 但只在「还没有会话密钥」时才允许，即确实是旧版那条先握手后用的路径。
			// relay 上已经握过手之后再收到 ToolHello，合法的新版 help 不会发（它只探活
			// 复用 key），所以只可能来自往隧道里注入帧的第三方——UDP relay 回退模式下
			// tunnel 的来源判定是「等于 STUN 服务器地址」，任何经由 relay 转发进来的帧
			// 都过得了这一关。走下去会 ensureDaemon 换掉 daemonSess，合法 help 此后
			// 每条请求都 decrypt_failed，一条包即可打瘫整条会话。
			if s.currentDaemonSess().Active() {
				log.Printf("P2P: ignoring ToolHello after relay handshake (would rotate the session key; likely injected)")
				continue
			}
			var hello proto.Hello
			proto.DecodePayload(msg, &hello)
			ack, sess, negErr := buildHelloAck(hello, s.code, s.minProto, s.relayDgram.Load())
			if negErr != nil {
				reportToolHandshakeErr(negErr)
			}
			pc.SendMessage(proto.MsgToolHelloAck, &ack)
			if ack.Accept {
				logNegotiatedVersion(sess)
				s.ensureDaemon(sess) // 已在锁内把 daemonSess 设为 sess
				// 只有直连 P2P 才把响应/桌面流主出口切到隧道：UDP 中继模式（经 relay:3478）
				// 的可靠隧道受发送窗口/重传限制，大流量视频吞吐明显低于 relay 主连接；让
				// 请求仍走低延迟的 P2P UDP 中继、响应/桌面流走 relay 连接（help 两条读循环
				// 都在收），避免视频全挤在慢隧道上掉到个位数帧率。
				if directP2P && s.swapDaemonTo(pc, epoch) {
					swapped = true
					s.markP2PDgramReady(epoch, pc)
				}
			}
		case proto.MsgToolReq, proto.MsgToolCancel, proto.MsgDeskReport:
			// 收到走 P2P 的真实工具请求 ⟹ 对端的双向探活已经通过并切了过来。这才是
			// share 侧「两个方向都可用」的可靠证据（对端只有收到我的 pong 才会切）。
			// 到这一步再把 daemon 的响应出口切到隧道，保证响应与请求同路。
			// 沿用 relay 握手已协商的会话密钥，key 不变 → SwapConn 不会轮换 key，
			// 也就不会取消正在跑的工具调用。
			if directP2P && !swapped && s.swapDaemonTo(pc, epoch) {
				swapped = true
				s.markP2PDgramReady(epoch, pc)
				log.Printf("P2P confirmed by inbound tool request, response path switched to P2P")
				s.println("已切换到 " + tunnel.Describe())
			} else if !directP2P && !udpRelayNoteLogged {
				udpRelayNoteLogged = true
				log.Printf("P2P UDP 中继（%s）只承载工具请求，响应与桌面流仍走 relay 连接以保证视频吞吐", tunnel.Describe())
			}
			if d := s.currentDaemon(); d != nil {
				d.Inject(msg)
			}
		}
	}
}

// swapDaemonToRelay 把 daemon 的响应出口切回 relay。P2P 隧道断开后调用：请求会从
// relay 进来，响应必须跟着回 relay，否则会写向一条已死的隧道。
// epoch 失效说明会话已经换代，此时 daemon 归新一轮所有，不能碰。
//
// 取 key、查 epoch、换 conn 必须在同一临界区内完成。这三步和
// handleRelayToolHello → ensureDaemon 是由同一个事件触发的（help 的 downgradeToRelay
// 关掉隧道后立刻重发 ToolHello）：若在锁外分三次做，可能先采样到旧 key，等重新握手
// 装好新 key 之后再把旧 key 盖回去，daemon 此后用错 key 解密，整条会话余下的请求
// 全部 decrypt_failed。
func (s *ShareMode) swapDaemonToRelay(epoch uint64) {
	s.swapDaemonTo(s.client, epoch)
}

// swapDaemonTo 在同一临界区内完成「取当前 key → 校验 epoch → 换出口」，返回是否真的
// 切换了。所有换出口的路径都必须走它，理由见 swapDaemonToRelay 的注释。
func (s *ShareMode) swapDaemonTo(conn agent.MsgConn, epoch uint64) bool {
	s.p2pMu.Lock()
	defer s.p2pMu.Unlock()
	if s.daemon == nil || !s.daemonSess.Active() || s.p2pEpoch != epoch {
		return false
	}
	if conn == s.client {
		s.p2pDgramReady = false
	}
	s.daemon.SwapConn(conn, s.daemonSess)
	// 多 lane：主出口换成 P2P 时，把 relay 连接作为第二通道挂上；换回 relay 时清空。
	// 只有会话协商了 StreamLanes 才启用，否则留着一条没人用的附加通道没有意义，
	// 还会让「哪些帧走了哪条路」更难排查。
	d := s.daemon
	if s.daemonSess.StreamLanes && conn != s.client && s.client != nil {
		d.SetLane1(s.client)
	} else {
		d.SetLane1(nil)
	}
	return true
}

// handleSSHTunnelP2P handles SSH-over-P2P (original behavior), with the first
// consumed bytes from mode detection prepended to the SSH stream.
func (s *ShareMode) handleSSHTunnelP2P(tunnel *p2p.UDPTunnel, prefix []byte) error {
	defer tunnel.Close()

	var sshConn net.Conn
	var connMu sync.Mutex

	connectSSH := func() net.Conn {
		connMu.Lock()
		defer connMu.Unlock()

		if sshConn != nil {
			return sshConn
		}

		conn, err := net.Dial("tcp", s.sshAddr)
		if err != nil {
			log.Printf("Failed to connect to local SSH: %v", err)
			return nil
		}
		sshConn = conn
		s.println("已连接到本地SSH服务 (P2P直连)...")

		go func() {
			buf := make([]byte, 32*1024)
			for {
				n, err := conn.Read(buf)
				if err != nil {
					break
				}
				if _, err := tunnel.Write(buf[:n]); err != nil {
					break
				}
			}
			connMu.Lock()
			if sshConn == conn {
				sshConn = nil
			}
			connMu.Unlock()
			conn.Close()
			s.println("本地SSH连接已断开，等待新的SSH会话...")
		}()

		return conn
	}

	// prefixPending holds the 2 bytes consumed during mode detection. They
	// are prepended to the very first tunnel.Read payload so both go to the
	// same SSH connection in one Write call (no split / lost-prefix risk).
	prefixPending := prefix

	buf := make([]byte, 32*1024)
	for {
		n, err := tunnel.Read(buf)
		if err != nil {
			connMu.Lock()
			if sshConn != nil {
				sshConn.Close()
			}
			connMu.Unlock()
			// P2P 隧道断开，视为协助端断开
			return ErrPeerDisconnected
		}
		if n == 0 {
			continue
		}

		// Merge prefix (mode-header bytes) with first payload
		data := buf[:n]
		if len(prefixPending) > 0 {
			merged := make([]byte, len(prefixPending)+n)
			copy(merged, prefixPending)
			copy(merged[len(prefixPending):], buf[:n])
			data = merged
			prefixPending = nil
		}

		conn := connectSSH()
		if conn != nil {
			if _, err := conn.Write(data); err != nil {
				connMu.Lock()
				if sshConn == conn {
					sshConn = nil
				}
				connMu.Unlock()
				conn.Close()
			}
		}
	}
}

// handleTunnel 处理隧道（支持多次SSH连接）
func (s *ShareMode) handleTunnel() error {
	// 心跳已由 reconnectWithBackoff 在连接建立时启动（覆盖等待/中转/P2P 全生命周期），此处不再重复

	// Shared state: current SSH connection to local SSH server
	var sshConn net.Conn
	var connMu sync.Mutex
	closeSSH := func() {
		connMu.Lock()
		conn := sshConn
		sshConn = nil
		connMu.Unlock()
		if conn != nil {
			conn.Close()
		}
	}

	// connectSSH lazily connects to local SSH and starts a reader goroutine
	connectSSH := func() net.Conn {
		connMu.Lock()
		defer connMu.Unlock()

		if sshConn != nil {
			return sshConn
		}

		conn, err := net.Dial("tcp", s.sshAddr)
		if err != nil {
			log.Printf("Failed to connect to local SSH: %v", err)
			return nil
		}
		sshConn = conn
		s.println("已连接到本地SSH服务...")

		// Start SSH → relay goroutine
		go func() {
			buf := make([]byte, 32*1024)
			for {
				n, err := conn.Read(buf)
				if err != nil {
					break
				}
				if err := s.client.SendMessage(proto.MsgTunnelData, &proto.TunnelData{Data: buf[:n]}); err != nil {
					break
				}
			}
			connMu.Lock()
			if sshConn == conn {
				sshConn = nil
			}
			connMu.Unlock()
			conn.Close()
			s.println("本地SSH连接已断开，等待新的SSH会话...")
		}()

		return conn
	}

	// Main loop: read from relay, forward to SSH (connecting on demand)
	for {
		// relay 对每个心跳都回一个，太久一个字节都没收到就是连接不通了（见 waitSessionReady）。
		msg, err := s.client.readIdle(relaySilenceTimeout)
		if err != nil {
			closeSSH()
			if err.Error() == "EOF" {
				return nil
			}
			return err
		}

		switch msg.Type {
		case proto.MsgSessionReady:
			// relay 对 helper 断连有 5 秒去抖；新 helper 在窗口内重连时会直接替换旧
			// helper 并下发新的 SessionReady，share 不会先收到 PEER_DISCONNECTED。
			// 因此常驻主循环必须在这里开启新 epoch、关闭旧隧道并重建 manager。
			//
			// 唯一的例外：这次加入带着能用当前工具会话密钥校验通过的续会话证明，即同一个
			// 协助端只是重连了 relay（P2P 隧道一直通着），那就沿用隧道，不必重新协商。
			var ready proto.SessionReady
			if err := proto.DecodePayload(msg, &ready); err != nil {
				return err
			}
			s.relayDgram.Store(ready.Datagram)
			if s.tryResumeP2P(&ready) {
				s.println("协助端已重新接入中转（续会话校验通过），继续使用 P2P 直连")
				continue
			}
			// 5 秒去抖窗口内原地换协助端，不经 waitAndHandleTunnel 收尾 defer：
			// 必须在此立即抬起上一位协助端可能按住的键鼠。
			tools.ReleaseAllInputs()
			closeSSH()
			s.println("新的协助端已连接，正在重建 P2P 协商...")
			if ready.PeerVersion != "" {
				s.printf("对端版本: %s\n", ready.PeerVersion)
			}
			if ready.PeerHost != "" {
				s.printf("对端标识: %s\n", ready.PeerHost)
			}
			epoch, sessionDone := s.beginP2PSession()
			s.setP2PHelpTag(epoch, ready.HelpTag)
			s.launchP2PUpgrade(ready.SessionID, epoch, sessionDone)
		case proto.MsgToolHello:
			if err := s.handleRelayToolHello(msg); err != nil {
				return err
			}
		case proto.MsgPeerAddrReady:
			// 转喂后台协商中的 P2P manager。协商不再自己抢读 relay，relay 始终
			// 只有本循环一个读者 —— 这也顺带消除了原先协商设 read deadline 后
			// 需要 ResetDecoder 的隐患。
			var ready proto.PeerAddrReady
			if err := proto.DecodePayload(msg, &ready); err == nil {
				s.deliverPeerAddrReady(&ready)
			}
		case proto.MsgToolReq, proto.MsgToolCancel, proto.MsgDeskReport:
			if d := s.currentDaemon(); d != nil {
				d.Inject(msg)
			}
		case proto.MsgTunnelData:
			var dataMsg proto.TunnelData
			if err := json.Unmarshal(msg.Payload, &dataMsg); err != nil {
				continue
			}
			conn := connectSSH()
			if conn != nil {
				if _, err := conn.Write(dataMsg.Data); err != nil {
					connMu.Lock()
					if sshConn == conn {
						sshConn = nil
					}
					connMu.Unlock()
					conn.Close()
				}
			}
		case proto.MsgHeartbeat:
			s.handleRelayHeartbeat(msg)
		case proto.MsgError:
			var errMsg proto.ErrorMessage
			proto.DecodePayload(msg, &errMsg)
			closeSSH()
			if errMsg.Code == proto.ErrCodePeerDisconnected {
				return ErrPeerDisconnected
			}
			if errMsg.Code == proto.ErrCodeOutdatedRelayLimit {
				return &outdatedLimitError{msg: errMsg.Message}
			}
			return fmt.Errorf("%w: %s - %s", errRelayServer, errMsg.Code, errMsg.Message)
		}
	}
}

// GetCode 获取协助码
func (s *ShareMode) GetCode() string {
	return s.code
}

// codeChangeNotice 重连后协助码与上次不同时的用户提示；码没变（或首次注册）返回空串。
// 区分两种原因：relay 没声明固定码能力 = 版本太旧，忽略了 request_code；声明了 = 原码已被占用/不可复用。
func codeChangeNotice(prev, cur string, relaySticky bool) string {
	if prev == "" || prev == cur {
		return ""
	}
	if !relaySticky {
		return fmt.Sprintf("中转服务不支持固定协助码（版本较旧），协助码已变更：%s -> %s，请把新码告知协助端", formatCode(prev), formatCode(cur))
	}
	return fmt.Sprintf("原协助码 %s 无法继续使用（可能是中转服务已重启且未配置 --state-dir、码已超过最长有效期，或已被占用），协助码已变更为 %s，请把新码告知协助端", formatCode(prev), formatCode(cur))
}

// clipboardCopy 复制到剪贴板；用变量便于测试替换，避免单测污染使用者的剪贴板。
var clipboardCopy = copyToClipboard

// GetExpiresAt 获取过期时间（零值 = 本进程存活期间一直有效）
func (s *ShareMode) GetExpiresAt() time.Time {
	return s.expiresAt
}

// formatCode 把协助码每 4 位用 - 分组显示（XXXX-XXXX-XXXX）。
func formatCode(code string) string {
	var sb strings.Builder
	for i, r := range code {
		if i > 0 && i%4 == 0 {
			sb.WriteByte('-')
		}
		sb.WriteRune(r)
	}
	return sb.String()
}

// daemonSink share 端把 Tool 消息转给 agent.Daemon 的契约
type daemonSink interface {
	Inject(msg *proto.Message)
}

// dispatchToolMessage 若 msg 属于工具通道则投递并返回 true，否则 false。
// 注意：Task 13 仅提供 helper；Task 17 才在 handleTunnel 的 dispatch 循环中调用并启动 daemon。
func dispatchToolMessage(msg *proto.Message, d daemonSink) bool {
	switch msg.Type {
	case proto.MsgToolReq, proto.MsgToolCancel, proto.MsgToolHello, proto.MsgDeskReport:
		if d != nil {
			d.Inject(msg)
		}
		return true
	}
	return false
}

// p2pDatagramCooldown P2P 数据报路径异常切回 relay QUIC 后的基础冷却时长（连续失败指数退避，var 仅测试可调）。
var p2pDatagramCooldown = 30 * time.Second

const (
	p2pDatagramCooldownMax = 5 * time.Minute
	p2pDatagramStreakReset = 10 * time.Minute
)

var shareDgramMonoEpoch = time.Now()

func shareDgramMonoNow() int64 { return time.Since(shareDgramMonoEpoch).Nanoseconds() }

// shareDatagramSender 在 P2P 隧道与 relay QUIC 之间择优发桌面流数据报：P2P 直连可用且未处于
// 冷却期时优先，发送失败或主动降级时回落 relay QUIC。两者都不可用返回错误（sink 随后回退可靠流）。
type shareDatagramSender struct {
	s                *ShareMode
	p2pCooldownUntil atomic.Int64 // 相对 shareDgramMonoEpoch 的单调纳秒；大于当前值时跳过 P2P，走 relay QUIC
	cooldownMu       sync.Mutex
	lastFailedPC     *P2PConn
	lastFailMono     int64
	failStreak       int
}

func (x *shareDatagramSender) SendDatagram(p []byte) error {
	if shareDgramMonoNow() >= x.p2pCooldownUntil.Load() {
		if pc := x.s.p2pDatagramConn(); pc != nil {
			if err := pc.SendDatagram(p); err == nil {
				return nil
			}
		}
	}
	return x.s.client.SendDatagram(p)
}

// FallbackFromP2P 在 P2P 数据报通道停摆或持续高丢包时，若本会话 relay QUIC 数据报端到端可用，
// 将 P2P 置入指数退避冷却期（30s→60s→120s→240s→300s，换新隧道自动清零）并切回 relay QUIC
// （返回 true），避免连带放弃健康的 60fps 数据报通道，也防止持续单向黑洞下每 30s 周期冻结。
func (x *shareDatagramSender) FallbackFromP2P() bool {
	now := shareDgramMonoNow()
	if now < x.p2pCooldownUntil.Load() {
		return false
	}
	pc := x.s.p2pDatagramConn()
	if pc == nil {
		return false
	}
	if !x.s.relayDgram.Load() || x.s.client == nil || !x.s.client.SupportsDatagram() {
		return false
	}
	x.cooldownMu.Lock()
	defer x.cooldownMu.Unlock()
	if now < x.p2pCooldownUntil.Load() {
		return false
	}
	if pc != x.lastFailedPC || (x.lastFailMono > 0 && now-x.lastFailMono >= p2pDatagramStreakReset.Nanoseconds()) {
		x.failStreak = 0
		x.lastFailedPC = pc
	}
	shift := x.failStreak
	if shift > 4 {
		shift = 4
	}
	cd := p2pDatagramCooldown << uint(shift)
	if cd > p2pDatagramCooldownMax {
		cd = p2pDatagramCooldownMax
	}
	x.failStreak++
	x.lastFailMono = now
	x.p2pCooldownUntil.Store(now + cd.Nanoseconds())
	return true
}

// p2pDatagramConn 返回当前可用（未关闭）且为「P2P 直连」的工具隧道；没有、已关闭或走的是
// UDP 中继（仍经服务器两跳且受 relay UDP 中继的每 IP 包率限制）都返回 nil，让数据报走
// relay QUIC 专用转发路径（那边有按会话调好的数据报限速）。
func (s *ShareMode) p2pDatagramConn() *P2PConn {
	s.p2pMu.Lock()
	pc := s.p2pToolConn
	ready := s.p2pDgramReady
	s.p2pMu.Unlock()
	if !ready || pc == nil || !pc.Alive() || pc.tunnel == nil || pc.tunnel.Path() != proto.P2PPathDirect {
		return nil
	}
	return pc
}

// buildHelloAck share 端对 Hello 的应答：协商版本 + 派生 session_key。
//
// 第三个返回值是协商失败的原因，调用方负责把它打到**本机**终端上——share 是拒绝方，
// 也就是唯一能加 --min-proto=1 的那一端（旧版 help 根本没有这个参数）。只把理由塞进
// ErrorMsg 发走的话，本机会一声不吭地拒掉一个又一个连接，用户在这台机器上完全看不出
// 发生了什么。
func buildHelloAck(hello proto.Hello, code, minProto string, relayDgram bool) (proto.HelloAck, proto.Session, error) {
	version, err := proto.NegotiateToolVersion(hello.Version, hello.Versions, minProto, proto.SideShare, proto.SideHelp)
	if err != nil {
		msg := err.Error()
		var incompat *proto.IncompatibleVersionError
		if errors.As(err, &incompat) {
			// 发给对端的那份要用角色名指路，读者在另一台机器前。0.0.x 的 help 会把它
			// 原样打印出来，所以旧客户端不用改代码也能看到这条提示。
			msg = incompat.Message()
		}
		return proto.HelloAck{
			Version:  proto.ToolProtocolVersion,
			Versions: proto.SupportedVersionsDownTo(minProto),
			Accept:   false,
			ErrorMsg: msg,
		}, proto.Session{}, err
	}
	ack := proto.HelloAck{
		Version:      version, // 协商选定的版本，不是本端最高版本
		Versions:     proto.SupportedVersionsDownTo(minProto),
		Capabilities: proto.ToolCapabilitiesFor(relayDgram),
		NonceB64:     proto.NewNonceB64(),
		Accept:       true,
	}
	// 密钥派生必须吃协商结果：降级到 v1 时两端都要用 "rat-tool-v1" 做 HKDF info，
	// 否则握手放行了、密钥却对不上，表现为此后每条请求都 decrypt_failed。
	sess := proto.Session{
		Key:             proto.DeriveSessionKey(code, ack.NonceB64, hello.NonceB64, version),
		Version:         version,
		StreamLanes:     proto.HasCapability(hello.Capabilities, proto.CapStreamLanes),
		DeskCursor:      proto.HasCapability(hello.Capabilities, proto.CapDeskCursor),
		DeskCursorCache: proto.HasCapability(hello.Capabilities, proto.CapDeskCursorCache),
		// 桌面流数据报：v3 + 双方能力位（本端静态含 desk_datagram）+ relay 会话数据报可用。
		DeskDatagram: proto.DeskDatagramNegotiated(version, hello.Capabilities, relayDgram),
	}
	return ack, sess, nil
}

// logNegotiatedVersion 握手成功后记录协商结果。
//
// 降级到 v1 必须打得醒目：那意味着 AAD 绑定、强制密文参数、抗重放三项一起关掉了，
// 这条通道的成色和用户以为的不一样。这行日志同时是一道观测——用户没主动开兼容模式
// 却看到它，说明协商结果被人动过手脚。
func logNegotiatedVersion(sess proto.Session) {
	if sess.Legacy() {
		log.Printf("[警告] 工具通道已降级到 v%s 兼容模式（对端为旧版本）："+
			"AAD 绑定、强制密文参数、抗重放均已关闭，仅应在可信网络中使用",
			proto.ToolProtocolVersionV1)
		return
	}
	log.Printf("工具通道协议：v%s", sess.Version)
}

// reportToolHandshakeErr 把版本协商失败打到本机终端。
func reportToolHandshakeErr(err error) {
	var incompat *proto.IncompatibleVersionError
	if errors.As(err, &incompat) {
		log.Printf("拒绝工具通道握手：%s", incompat.LocalHint())
		return
	}
	log.Printf("拒绝工具通道握手：%v", err)
}

// handleRelayToolHello 在 relay 通道完成工具握手，并明确把 daemon 的响应出口切回
// relay。daemon 可能曾被 P2P 握手 SwapConn 到 P2PConn；若后续重连回退 relay，仅轮换
// key 会让请求从 relay 进入、响应却继续写向已失效的旧 P2P 隧道。
func (s *ShareMode) handleRelayToolHello(msg *proto.Message) error {
	var hello proto.Hello
	if err := proto.DecodePayload(msg, &hello); err != nil {
		return fmt.Errorf("decode relay tool hello: %w", err)
	}
	ack, sess, negErr := buildHelloAck(hello, s.code, s.minProto, s.relayDgram.Load())
	if negErr != nil {
		reportToolHandshakeErr(negErr)
	}
	// --p2p required 遇上 v1 对端：在**握手阶段**就拒掉，别先 Accept 再掐断连接。
	//
	// P2P 与 v1 对端注定谈不成（它的打洞包不带认证，我们一律拒收），而用户已经明确
	// 表示不接受中转，所以这个会话从一开始就不可能成立。先回 Accept:true 再在
	// refuseP2PForLegacyPeer 里关掉 relay 的话，对端看到的是"握手成功 → tunnel_lost →
	// 重连"的无理由循环，真正的原因只印在本机控制台上。
	// 回一条带理由的 Accept:false 才能把话送到对端终端——0.0.x 会把 ErrorMsg 原样打印。
	if ack.Accept && sess.Legacy() && p2p.ParseP2PMode(s.client.config.P2PMode) == p2p.P2PModeRequired {
		reason := "对端为旧版本（工具协议 v1），其打洞包不带认证，P2P 无法建立；" +
			"被协助端以 --p2p required 启动，不接受中转。请升级协助端，或在被协助端改用 --p2p auto"
		log.Printf("拒绝工具通道握手：%s", reason)
		ack = proto.HelloAck{
			Version:  ack.Version,
			Versions: proto.SupportedVersionsDownTo(s.minProto),
			Accept:   false,
			ErrorMsg: reason,
		}
		sess = proto.Session{}
	}
	if err := s.client.SendMessage(proto.MsgToolHelloAck, &ack); err != nil {
		return fmt.Errorf("send relay tool hello ack: %w", err)
	}
	if ack.Accept {
		logNegotiatedVersion(sess)
		// 对端是 0.0.x 时停掉本轮 P2P：打洞认证是**单向**生效的。我们会拒绝它不带 MAC
		// 的包，但它只比对 sessionID、压根不认识 `mac` 字段，于是会接受我们的包并单方面
		// 认定 P2P 已通，把工具流量往一条我们这边根本没建起来的隧道上送——那比"没有
		// P2P"糟得多，是静默的黑洞。
		//
		// 只改 help 端不够：那边管的是「新 help + 旧 share」，而这里是反过来的
		// 「新 share + 旧 help」，对端的打洞逻辑我们改不动，只能自己不发包。
		//
		// 能保证的是本端此后不发任何打洞包、也不会把 daemon 切到隧道上：endP2PSession
		// 递增 epoch 后，在途的 attachP2PMgr 会失配并 mgr.Close()，随后到达的
		// PeerAddrReady 只会落进被清空的 p2pPending。黑洞因此不会发生。
		//
		// 但**地址通告可能已经发出去了**：launchP2PUpgrade 在 SessionReady 之后、
		// ToolHello 之前就跑了，而 advertiseAddr 是在 mgr.Start() 内部调的，那时
		// p2pMgr 还没 attach、这里也就无从关闭。结果是旧对端仍会收到 PeerAddrReady
		// 并自行打洞，直到它自己超时——那份浪费在对端，我们改不动它的代码。
		// 想彻底免掉就得推迟 P2P 启动，但握手到达前分不清这是工具会话还是 SSH 会话，
		// 推迟会让 SSH 的 P2P 一起失效，代价更大。
		if sess.Legacy() {
			s.refuseP2PForLegacyPeer()
		}
		s.p2pMu.Lock()
		s.p2pDgramReady = false
		s.p2pMu.Unlock()
		s.ensureDaemon(sess)
		if d := s.currentDaemon(); d != nil {
			d.SwapConn(s.client, sess)
			d.SetLane1(nil)
		}
	}
	return nil
}

// desktopUseNotice 远程桌面首次被使用时打印在 share 控制台的醒目提示。
func desktopUseNotice(tool string) string {
	what := "正在查看你的屏幕"
	switch tool {
	case "input":
		what = "正在控制你的鼠标和键盘"
	case "list_windows":
		what = "正在查看你打开的窗口列表与标题"
	case "focus_window":
		what = "正在切换你当前的前台窗口"
	}
	return fmt.Sprintf("\n[!] ======== 远程桌面：协助端%s ========\n"+
		"    如果这不是你同意的操作，请立即关闭本窗口（或按 Ctrl+C）结束协助。\n\n", what)
}

// SetEnableDesktop 开关远程桌面工具；必须在 Run 之前调用。
func (s *ShareMode) SetEnableDesktop(on bool) { s.enableDesktop = on }

// SetSelfUpdate 注入自升级执行器（--self-update）；必须在 Run 之前调用。
// 注入后每次注册响应与心跳增量推送里的 UpdateInfo 都交给它判断是否下载，IsIdle 用 s.Idle。
func (s *ShareMode) SetSelfUpdate(r *selfupdate.Runner) { s.selfUpdate = r }

// handleRelayHeartbeat 处理来自 relay 的心跳回包：当 relay 附带了新的 UpdateInfo 时，
// 同步更新升级提示并投递给自升级执行器（仅用于 relay 通道，绝不用于不可信的 P2P 隧道）。
func (s *ShareMode) handleRelayHeartbeat(msg *proto.Message) {
	if msg == nil || len(msg.Payload) == 0 {
		return
	}
	var hb proto.Heartbeat
	if err := proto.DecodePayload(msg, &hb); err != nil || hb.UpdateInfo == nil {
		return
	}
	var node *directory.Node
	if s.nodes != nil {
		node = s.nodes.currentNode()
	}
	info := *hb.UpdateInfo
	if info.LatestVersion != "" && info.LatestVersion != s.lastHintedVersion {
		downloadURL, releasePage := updateLinks(node, info)
		if n, ok := update.CheckSelf(version.Info(), info.LatestVersion, downloadURL, releasePage); ok {
			s.updateHinted = true
			s.lastHintedVersion = info.LatestVersion
			s.printf("\n[提示] %s\n\n", n)
		}
	}
	if s.selfUpdate != nil {
		s.selfUpdate.Offered(selfUpdateInfo(node, info))
	}
}

// Idle 报告当前是否没有协助会话在用：自升级只在空闲时切换。
//
// 「等待协助端连接」算空闲——share / 服务绝大多数时间停在这个状态，把它算忙就永远
// 没有切换窗口。协助端接入（含 ToolHello 提前到达、relay 保留配对）到本轮结束算忙。
//
// 另一个不能切的窗口：relay 断开后 P2P 直连被 holdP2PForResume 保留（p2pAwaitingResume），
// 协助端的工具调用还在直连上跑。此时 busy 计数已随本轮结束清零，若只看计数，
// relay 抖动超过两个空闲 tick（约 60 秒）自升级就会换文件退出、打断活动会话。
func (s *ShareMode) Idle() bool {
	if s.busy.Load() != 0 {
		return false
	}
	return !s.p2pHeldForResume()
}

// setBusy 增减忙计数；计数不能为负。
func (s *ShareMode) setBusy(delta int32) {
	if v := s.busy.Add(delta); v < 0 {
		s.busy.Store(0)
	}
}

// markSessionBusy 在协助端接入时调用：协助端一进来即为忙，直到本轮结束。
func (s *ShareMode) markSessionBusy() { s.setBusy(1) }

// releaseSessionBusy 在会话轮次结束时调用（与 markSessionBusy 配对）。
func (s *ShareMode) releaseSessionBusy() { s.setBusy(-1) }

// SetAllowPTY 显式开放真终端（默认关闭）；必须在 Run 之前调用。
func (s *ShareMode) SetAllowPTY(on bool) { s.allowPTY = on }

// ensureDaemon 首次 hello 时构造 daemon；后续 hello 仅轮换会话。
// sync.Once 保证 reg/goroutine 只初始化一次；每次 hello 后都用最新会话覆盖。
func (s *ShareMode) ensureDaemon(sess proto.Session) {
	s.daemonOnce.Do(func() {
		reg := agent.NewRegistry()
		sb := agent.NewSandbox(s.sbCfg)
		reg.Register(tools.NewExec(sb))
		reg.Register(tools.NewReadFile(sb))
		reg.Register(tools.NewWriteFile(sb))
		reg.Register(tools.NewFileMD5(sb))
		reg.Register(tools.NewListDir(sb))
		reg.Register(tools.NewStat(sb))
		reg.Register(tools.NewGlob(sb))
		reg.Register(tools.NewGrep(sb))
		reg.Register(tools.NewProcessList())
		reg.Register(tools.NewProcessKill())
		reg.Register(tools.NewTailLog(sb))
		// 远程桌面工具始终注册，未启用时调用会返回 desktop_disabled 并提示开关，便于排查。
		reg.Register(tools.NewScreenCapture(s.enableDesktop))
		reg.Register(tools.NewDesktopStream(s.enableDesktop))
		if s.enableDesktop {
			tools.PrewarmVideoEncoders()
		}
		reg.Register(tools.NewInput(s.enableDesktop))
		// 窗口枚举/聚焦同属远程桌面能力，沿用 --enable-desktop 门控（不能绕过）。
		reg.Register(tools.NewListWindows(s.enableDesktop))
		reg.Register(tools.NewFocusWindow(s.enableDesktop))
		// 真终端（PTY）默认禁用，由被控端 --allow-pty 显式开放；开放后 shell 会绕过
		// --allow-exec / --deny-exec / --root 等护栏。
		for _, t := range tools.NewPTYTools(tools.PTYDisabled(s.allowPTY)) {
			reg.Register(t)
		}
		d := agent.NewDaemon(reg, s.client, sess)
		// 桌面流数据报（工具协议 v3）：P2P 直连可用时经 P2P 隧道发（少一跳、延迟低），否则走
		// relay QUIC。连接是 TCP/旧 relay 且无 P2P 时 SendDatagram 报错，sink 自动回退可靠流。
		d.SetDatagram(&shareDatagramSender{s: s})
		d.OnActivity = func(line string) { s.println(line) }
		d.OnDesktopUse = func(tool string) { s.printf("%s", desktopUseNotice(tool)) }
		if s.console != nil {
			d.OnTransfer = s.console.Event
		}
		s.p2pMu.Lock()
		s.daemon = d
		s.p2pMu.Unlock()
		go d.RunLoop(context.Background())
	})
	// 不管是首次还是续连，都用最新会话覆盖（首次轮换等同于设置已有值，无害）
	d := s.currentDaemon()
	if d == nil {
		return
	}
	d.RotateSession(sess)
	// 记下当前会话：P2P 升级时沿用它，无需在隧道上再握一次手。
	s.p2pMu.Lock()
	s.daemonSess = sess
	hasP2P := s.p2pToolConn != nil
	s.p2pMu.Unlock()
	// 重新握手后 Lanes 可能变了（对端换了），按新会话重算第二条通道是否该挂。
	// RotateSession 与 SetLane1 都在这里做，避免中间出现「会话已开多 lane、通道还是旧值」。
	if sess.StreamLanes && hasP2P && s.client != nil {
		d.SetLane1(s.client)
	} else {
		d.SetLane1(nil)
	}
}
