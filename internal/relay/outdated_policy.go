package relay

import (
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/remote-assist/tool/internal/proto"
	"github.com/remote-assist/tool/internal/update"
)

const (
	// DefaultOutdatedRelayLimit 低版本客户端走中继时的默认单次会话时长上限。
	DefaultOutdatedRelayLimit = 30 * time.Minute
	// DefaultOutdatedCooldown 低版本中继会话因超时断开后的默认冷却时长；0 表示不冷却。
	DefaultOutdatedCooldown = 5 * time.Minute

	defaultOutdatedCheckInterval = 10 * time.Second
	maxOutdatedCooldownKeys      = 8192

	outdatedCooldownReason = "outdated_cooldown"
)

// isOutdatedClientVersion 判断客户端版本是否低于配置的最低推荐版本。
// minVer 为空时不启用；dev（源码自编译）默认放行；空版本号（极老客户端）视为过低。
func isOutdatedClientVersion(clientVer, minVer string) bool {
	minVer = strings.TrimSpace(minVer)
	if minVer == "" {
		return false
	}
	clientVer = strings.TrimSpace(clientVer)
	if clientVer == "" {
		return true
	}
	if strings.EqualFold(clientVer, "dev") {
		return false
	}
	return update.Newer(minVer, clientVer)
}

// outdatedCooldownTracker 记录因低版本中继超时被断开的客户端冷却截止时刻。
// 与黑名单完全独立：只限制低版本重新建立中继会话，绝不触发 IP/设备封禁计分。
type outdatedCooldownTracker struct {
	mu    sync.Mutex
	until map[string]time.Time
}

func newOutdatedCooldownTracker() *outdatedCooldownTracker {
	return &outdatedCooldownTracker{until: make(map[string]time.Time)}
}

func (t *outdatedCooldownTracker) remaining(key string, now time.Time) time.Duration {
	if t == nil || key == "" {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	exp, ok := t.until[key]
	if !ok {
		return 0
	}
	if !now.Before(exp) {
		delete(t.until, key)
		return 0
	}
	return exp.Sub(now)
}

func (t *outdatedCooldownTracker) record(key string, d time.Duration, now time.Time) {
	if t == nil || key == "" || d <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.until) >= maxOutdatedCooldownKeys {
		for k, exp := range t.until {
			if !now.Before(exp) {
				delete(t.until, k)
			}
		}
		if len(t.until) >= maxOutdatedCooldownKeys {
			// 仍然满：删掉最早过期的一条，保证内存有界。
			var oldestKey string
			var oldestExp time.Time
			for k, exp := range t.until {
				if oldestKey == "" || exp.Before(oldestExp) {
					oldestKey, oldestExp = k, exp
				}
			}
			if oldestKey != "" {
				delete(t.until, oldestKey)
			}
		}
	}
	exp := now.Add(d)
	if prev, ok := t.until[key]; ok && prev.After(exp) {
		return
	}
	t.until[key] = exp
}

func (s *Server) outdatedClock() time.Time {
	if s.config.outdatedNow != nil {
		return s.config.outdatedNow()
	}
	return time.Now()
}

func (s *Server) outdatedRelayLimit() time.Duration {
	if s.config.MinClientVersion == "" {
		return 0
	}
	if s.config.OutdatedRelayLimit > 0 {
		return s.config.OutdatedRelayLimit
	}
	return DefaultOutdatedRelayLimit
}

// outdatedCooldownTTL 由配置算出冷却时长：未显式设置时零值走默认 5 分钟；
// 显式设置 0 或负值表示不冷却（只断开、不限制重连）。
func outdatedCooldownTTL(cfg *Config) time.Duration {
	if cfg == nil || cfg.MinClientVersion == "" {
		return 0
	}
	if cfg.OutdatedCooldownSet {
		if cfg.OutdatedCooldown <= 0 {
			return 0
		}
		return cfg.OutdatedCooldown
	}
	return DefaultOutdatedCooldown
}

// outdatedCooldownDuration 返回当前生效的冷却时长（新会话统一取 NewServer 算好的值）。
func (s *Server) outdatedCooldownDuration() time.Duration {
	if s.config.MinClientVersion == "" {
		return 0
	}
	return s.outdatedCooldownTTL
}

func (s *Server) outdatedCheckInterval() time.Duration {
	if s.config.outdatedCheckInterval > 0 {
		return s.config.outdatedCheckInterval
	}
	return defaultOutdatedCheckInterval
}

func outdatedCooldownKey(c *ClientConn) string {
	if c == nil {
		return ""
	}
	if c.deviceKey != "" {
		return "dev:" + c.deviceKey
	}
	if c.ClientID != "" {
		return "cid:" + c.ClientID
	}
	if h := clientHost(c); h != "" {
		return "ip:" + h
	}
	return ""
}

func (s *Server) outdatedUpgradeHintLink() string {
	info := s.updateInfo()
	if info.ReleasePage == "" {
		return ""
	}
	ver := info.LatestVersion
	if ver == "" {
		ver = s.config.MinClientVersion
	}
	return strings.ReplaceAll(info.ReleasePage, "{version}", ver)
}

func formatDurationCN(d time.Duration) string {
	if d <= 0 {
		return "0 秒"
	}
	sec := int((d + time.Second - 1) / time.Second)
	if sec < 60 {
		return fmt.Sprintf("%d 秒", sec)
	}
	m := sec / 60
	if r := sec % 60; r != 0 {
		return fmt.Sprintf("%d 分 %d 秒", m, r)
	}
	return fmt.Sprintf("%d 分钟", m)
}

func formatVersionLabel(ver string) string {
	if strings.TrimSpace(ver) == "" {
		return "未知旧版"
	}
	return ver
}

func (s *Server) outdatedCooldownText() string {
	if cd := s.outdatedCooldownDuration(); cd > 0 {
		return fmt.Sprintf("（断开后冷却 %s）", formatDurationCN(cd))
	}
	return ""
}

// updateInfoFor 返回给指定版本客户端的 UpdateInfo；版本低于 MinClientVersion 时
// 附带「即将停止服务 + 中继限时规则」提醒，供客户端首次注册/连接时醒目展示。
func (s *Server) updateInfoFor(clientVer string) proto.UpdateInfo {
	info := s.updateInfo()
	if !isOutdatedClientVersion(clientVer, s.config.MinClientVersion) {
		return info
	}
	msg := fmt.Sprintf(
		"当前客户端版本（%s）过低，旧版本即将停止服务；通过中继转发单次限时 %s%s，P2P 直连不受影响。请尽快升级至 %s 及以上版本",
		formatVersionLabel(clientVer), formatDurationCN(s.outdatedRelayLimit()),
		s.outdatedCooldownText(), s.config.MinClientVersion,
	)
	info.DeprecatedNotice = s.appendUpgradeLink(msg)
	return info
}

// updateInfoForPair 两端都提示：help 端自己看到的提醒里还要告知对端 share 也陈旧，
// 因为 share 常常是无人值守设备，协助端需要知道对方的版本也该升级。
func (s *Server) updateInfoForPair(helpVer, shareVer string) proto.UpdateInfo {
	if isOutdatedClientVersion(helpVer, s.config.MinClientVersion) {
		return s.updateInfoFor(helpVer)
	}
	info := s.updateInfo()
	if !isOutdatedClientVersion(shareVer, s.config.MinClientVersion) {
		return info
	}
	msg := fmt.Sprintf(
		"被协助端客户端版本（%s）过低，旧版本即将停止服务；通过中继转发单次限时 %s%s，P2P 直连不受影响。建议对方升级至 %s 及以上版本",
		formatVersionLabel(shareVer), formatDurationCN(s.outdatedRelayLimit()),
		s.outdatedCooldownText(), s.config.MinClientVersion,
	)
	info.DeprecatedNotice = s.appendUpgradeLink(msg)
	return info
}

// appendUpgradeLink 提示文案后追加下载入口（没有发布页时不加）。
func (s *Server) appendUpgradeLink(msg string) string {
	if link := s.outdatedUpgradeHintLink(); link != "" {
		return msg + "：" + link
	}
	return msg
}

// outdatedCooldownMessage 冷却拒绝给被冷却端自己的措辞。ver 是连接自报的版本：
// 冷却表命中但版本已不低（刚升级完，或被冷却端谎报高版本）时只说明冷却，不叫用户去升级。
func (s *Server) outdatedCooldownMessage(ver string, rem time.Duration) string {
	if !isOutdatedClientVersion(ver, s.config.MinClientVersion) {
		return fmt.Sprintf("中继会话冷却中（剩余 %s 后可再次通过中继连接）", formatDurationCN(rem))
	}
	return s.appendUpgradeLink(fmt.Sprintf(
		"当前客户端版本（%s）过低，中继单次使用已达上限，冷却中（剩余 %s 后可再次通过中继连接）。请升级至 %s 及以上版本",
		formatVersionLabel(ver), formatDurationCN(rem), s.config.MinClientVersion,
	))
}

// outdatedCooldownMessageForShare share 处于冷却、被拒的是协助端时的措辞：
// 版本说的是被协助端，不能写成「当前客户端」让协助端以为是自己该升级。
func (s *Server) outdatedCooldownMessageForShare(shareVer string, rem time.Duration) string {
	if !isOutdatedClientVersion(shareVer, s.config.MinClientVersion) {
		return fmt.Sprintf("被协助端的中继会话冷却中（剩余 %s 后可再次通过中继连接）", formatDurationCN(rem))
	}
	return s.appendUpgradeLink(fmt.Sprintf(
		"被协助端客户端版本（%s）过低，中继单次使用已达上限，冷却中（剩余 %s 后可再次通过中继连接）。建议对方升级至 %s 及以上版本",
		formatVersionLabel(shareVer), formatDurationCN(rem), s.config.MinClientVersion,
	))
}

func (s *Server) outdatedLimitReachedMessage(clientVer string) string {
	return s.appendUpgradeLink(fmt.Sprintf(
		"客户端版本（%s）过低，本次中继会话已达 %s 上限，已主动断开。请升级至 %s 及以上版本%s",
		formatVersionLabel(clientVer), formatDurationCN(s.outdatedRelayLimit()),
		s.config.MinClientVersion, s.outdatedCooldownText(),
	))
}

// outdatedLimitReachedMessageForShare 只有 share 过低、超时通知发给（版本正常的）
// 协助端时的措辞：版本说的是被协助端，不能让协助端以为是自己该升级。
func (s *Server) outdatedLimitReachedMessageForShare(shareVer string) string {
	return s.appendUpgradeLink(fmt.Sprintf(
		"被协助端客户端版本（%s）过低，本次中继会话已达 %s 上限，已主动断开。建议对方升级至 %s 及以上版本%s",
		formatVersionLabel(shareVer), formatDurationCN(s.outdatedRelayLimit()),
		s.config.MinClientVersion, s.outdatedCooldownText(),
	))
}

// recordOutdatedCooldown 把仍在线的低版本连接记入冷却（按设备键/ClientID/IP）。
func (s *Server) recordOutdatedCooldown(c *ClientConn, now time.Time) {
	if c == nil || s.outdatedCooldown == nil {
		return
	}
	s.outdatedCooldown.record(outdatedCooldownKey(c), s.outdatedCooldownDuration(), now)
}

// cooldownRemainingForClient 返回该连接在本次 join 时命中冷却的剩余时长。
// 只查冷却表、不看自报版本：版本号是客户端自报的，被冷却端改个高版本号就能绕过检查；
// 表里命中就拒，真的升级到新版本的客户端最多多等一个冷却周期。
func (s *Server) cooldownRemainingForClient(c *ClientConn, now time.Time) time.Duration {
	if s.outdatedCooldown == nil {
		return 0
	}
	return s.outdatedCooldown.remaining(outdatedCooldownKey(c), now)
}

// watchOutdatedRelayLimit 监督含低版本客户端的会话时中继时长。
// 只在非 P2P 直连期间累计；P2P 直连期间暂停计时、不干涉。累计达到 OutdatedRelayLimit 后
// 给两端下发 ErrCodeOutdatedRelayLimit、记入冷却，并主动关闭 help 连接以终止本次中继。
// 不对任何一方计 join 失败或封禁分。
func (s *Server) watchOutdatedRelayLimit(sessionID string, share, help *ClientConn, shareOutdated, helpOutdated bool) {
	limit := s.outdatedRelayLimit()
	if limit <= 0 || share == nil || help == nil || (!shareOutdated && !helpOutdated) {
		return
	}
	s.outdatedActive.Add(1)
	defer s.outdatedActive.Add(-1)

	// 等 StartWithContextReady 真正开始接受连接后再计时：watcher 因此在 shutdown 之前
	// 必然登记完成，不会出现「shutdown 排空结束后才启动计时」的竞争。
	select {
	case <-s.outdatedStart:
	case <-s.stopCh:
		return
	}

	interval := s.outdatedCheckInterval()
	if interval > limit {
		interval = limit
	}
	if interval < 5*time.Millisecond {
		interval = 5 * time.Millisecond
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	var relayElapsed time.Duration
	lastTick := s.outdatedClock()

	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
		}

		active, p2pDirect := s.sessions.SessionRelayState(sessionID, share.ID, help.ID)
		if !active {
			return
		}
		now := s.outdatedClock()
		dt := now.Sub(lastTick)
		lastTick = now
		if dt < 0 {
			dt = 0
		}
		if p2pDirect {
			// P2P 直连期间不计时、不断开。
			continue
		}
		relayElapsed += dt
		if relayElapsed < limit {
			continue
		}

		lowVer := help.Version
		if !helpOutdated {
			lowVer = share.Version
		}
		msg := s.outdatedLimitReachedMessage(lowVer)
		// 只有 share 过低时，发给（版本正常的）协助端的消息要说明是「被协助端」的版本，
		// 不能让它以为是自己该升级。
		msgHelp := msg
		if !helpOutdated {
			msgHelp = s.outdatedLimitReachedMessageForShare(share.Version)
		}
		log.Printf("Outdated relay limit reached: session=%s share=%s(%s) help=%s(%s) limit=%s cooldown=%s",
			sessionID, share.ID, share.Version, help.ID, help.Version, limit, s.outdatedCooldownDuration())

		// 计时期间仍在线的低版本端都记入冷却，防止换个协助码立刻重连绕过。
		now = s.outdatedClock()
		if helpOutdated {
			s.recordOutdatedCooldown(help, now)
		}
		if shareOutdated {
			s.recordOutdatedCooldown(share, now)
		}

		s.sendError(help, proto.ErrCodeOutdatedRelayLimit, msgHelp)
		s.sendError(share, proto.ErrCodeOutdatedRelayLimit, msg)

		// 关闭 help 连接立即终止本次中继转发；share 的协助码保持可复用，冷却在 handleJoin 里拦。
		if help.Conn != nil {
			_ = help.Conn.Close()
		}
		return
	}
}
