package selfupdate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/remote-assist/tool/internal/proto"
)

// Runner 负责一件事：relay 每次下发 UpdateInfo 时判断要不要下载，下载校验后暂存；
// 之后周期性检查是否空闲，空闲时调用 Apply 切换。所有对外动作都经过回调，
// 这样 share / help / 服务模式可以各自决定「空闲」与「切换」的含义。
//
// 并发模型：Offered 由网络读循环调用，必须非阻塞；Run 在单独 goroutine 里跑，
// 两者通过互斥锁交换「当前想要的版本」。下载串行进行，同一版本失败有次数上限。
type Runner struct {
	mode    Mode
	current string
	dir     string
	logf    func(format string, args ...any)
	isIdle  func() bool
	apply   func(ctx context.Context, cand Staged) error
	// onExit 在 Apply 返回 ExitSentinel（文件已换好、本进程应让位）时调用。
	// 调用方在这里退出整个进程，让服务监管 / 继任者拉起新版；为 nil 时只记日志。
	onExit func()

	// tick 是空闲检查周期；quietChecks 是连续多少次空闲才切换（避免恰好落在
	// 两次会话之间的短暂空档上）。
	tick        time.Duration
	quietChecks int
	// retryCooldown 是下载连续失败达到上限后的冷却时长，过后自动重新尝试。
	retryCooldown time.Duration

	mu       sync.Mutex
	target   *Version
	attempts map[string]int // 版本 → 本轮连续下载失败次数
	// gaveUp 记录放弃下载的时间：冷却（retryCooldown）过后允许重新尝试，
	// 服务长期无人值守时网络抖掉的三次机会不能变成「本进程内永不升级」。
	gaveUp map[string]time.Time
	// applyFails / abandoned：切换失败的次数与最终放弃的版本。坏候选（自检不过、
	// 目标路径换不动）每个 tick 重试只会刷日志，放弃后等 relay 公告新版本再重置。
	applyFails map[string]int
	abandoned  map[string]bool
	applied    string
	// lastOffered 记录每个版本最近一次公告的（校验和 + 下载地址）：relay 每轮重连都会
	// 下发同一份 UpdateInfo，重复公告不能重置失败计数（否则冷却退化为每 30 秒重试一次），
	// 只有校验和或下载地址变了（relay 换了产物 / 换了镜像）才重新开始。
	lastOffered map[string]offeredKey
	// lastSkip 上一次「跳过」的原因：relay 每轮重连都会下发同样的 UpdateInfo，
	// 原因不变就不重复打日志。
	lastSkip string
	// running 防止 Run 被调用两次。
	running bool
}

// offeredKey 是一次公告里识别「同一个产物」的字段：校验和与下载地址。
type offeredKey struct {
	sha string
	url string
}

// Options 是 New 的参数。
type Options struct {
	Mode    Mode
	Current string
	Dir     string
	Logf    func(format string, args ...any)
	IsIdle  func() bool
	Apply   func(ctx context.Context, cand Staged) error
	// OnExit 在 Apply 返回 ExitSentinel 时调用（见 Runner.onExit）。
	OnExit func()
}

// New 创建 Runner。Mode 为 off 时 Run 立即返回；Apply 为 nil 时只下载暂存不切换。
func New(opts Options) *Runner {
	logf := opts.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	r := &Runner{
		mode:          opts.Mode,
		current:       opts.Current,
		dir:           opts.Dir,
		logf:          logf,
		isIdle:        opts.IsIdle,
		apply:         opts.Apply,
		onExit:        opts.OnExit,
		tick:          30 * time.Second,
		quietChecks:   2,
		retryCooldown: time.Hour,
		attempts:      map[string]int{},
		gaveUp:        map[string]time.Time{},
		applyFails:    map[string]int{},
		abandoned:     map[string]bool{},
		lastOffered:   map[string]offeredKey{},
	}
	if r.isIdle == nil {
		r.isIdle = func() bool { return true }
	}
	return r
}

// Offered 由 share / help 在收到 relay 下发的 UpdateInfo 后调用（非阻塞）。
func (r *Runner) Offered(info proto.UpdateInfo) {
	if r == nil || r.mode == ModeOff {
		return
	}
	v, ok, reason := Plan(r.current, info)
	if !ok {
		// 「已是最新」与上一次同样的跳过原因都不刷屏：relay 每轮重连都会下发
		// 同一份公告，重连频繁时逐条打日志只会淹没真正有用的信息。
		if reason != "已经是最新版本" {
			r.mu.Lock()
			repeat := reason == r.lastSkip
			r.lastSkip = reason
			r.mu.Unlock()
			if !repeat {
				r.logf("自升级跳过：%s", reason)
			}
		}
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.applied == v.Latest {
		return
	}
	// 同一版本的重复公告（relay 每轮重连都会下发）：校验和与下载地址都没变就不重置
	// 失败计数与冷却，否则冷却形同虚设、每 30 秒重试一次失败下载。校验和或地址变了
	// 说明 relay 换了产物 / 换了镜像，重新开始计数才是想要的行为。
	if prev, seen := r.lastOffered[v.Latest]; seen && prev.sha == v.SHA256 && prev.url == v.URL &&
		(r.target == nil || r.target.Latest == v.Latest) {
		return
	}
	r.lastOffered[v.Latest] = offeredKey{sha: v.SHA256, url: v.URL}
	r.target = &v
	delete(r.attempts, v.Latest)
	delete(r.gaveUp, v.Latest)
	delete(r.applyFails, v.Latest)
	delete(r.abandoned, v.Latest)
	r.logf("发现新版本 %s（当前 %s），将下载并校验", v.Latest, r.current)
}

// Run 阻塞直到 ctx 结束。周期性下载目标版本，空闲时切换。
//
// 启动前就已暂存的候选只有 stage 立即处理：装到目标路径（本次进程仍在旧版上跑），
// 下次自然重启即用新版；不主动退出，用户无感。装完删掉暂存，避免每次启动重复安装。
//
// auto 不在启动瞬间应用已暂存的候选：此刻本进程可能连 relay 都还没接上、普通 share 的
// 实例锁可能还没拿到，让位动作（拉继任者、交接实例锁）依赖这些就位后的状态。候选交给
// 下面的空闲检查——本进程就位、连续几个空闲 tick 后才切换，这也正是「空闲即切」的语义。
func (r *Runner) Run(ctx context.Context) {
	if r == nil || r.mode == ModeOff {
		return
	}
	r.mu.Lock()
	if r.running {
		r.mu.Unlock()
		return
	}
	r.running = true
	r.mu.Unlock()

	if r.apply != nil && r.mode == ModeStage {
		if staged, ok := FindStaged(r.dir, r.current); ok && !r.hasApplied(staged.Version) {
			r.logf("发现已暂存的升级候选 %s", staged.Version)
			r.tryApply(ctx, staged)
		}
	}

	ticker := time.NewTicker(r.tick)
	defer ticker.Stop()
	quiet := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if r.downloadPending(ctx) {
			quiet = 0
		}
		if r.apply == nil {
			continue
		}
		if r.mode == ModeStage {
			// stage 下载完就装好（不退出）。这样"本次运行下载"对应"下次启动即新版"，
			// 而不是等到下次启动才安装、再下次启动才生效。
			if staged, ok := FindStaged(r.dir, r.current); ok {
				r.tryApply(ctx, staged)
			}
			continue
		}
		if !r.isIdle() {
			quiet = 0
			continue
		}
		quiet++
		if quiet < r.quietChecks {
			continue
		}
		quiet = 0
		staged, ok := FindStaged(r.dir, r.current)
		if !ok {
			continue
		}
		if r.tryApply(ctx, staged) && r.onExit != nil {
			r.onExit()
			return
		}
	}
}

// downloadPending 下载当前目标版本（若尚未暂存）。返回本次是否实际尝试了下载。
func (r *Runner) downloadPending(ctx context.Context) bool {
	r.mu.Lock()
	v := r.target
	if v == nil {
		r.mu.Unlock()
		return false
	}
	val := *v
	// 「已下载」的判据是元数据与候选文件都在、且就是本次公告的产物：杀软可能隔离/删除
	// 候选而留下元数据，只看元数据会让这个版本永远升不上去（日志还显示已下载完成）；
	// 元数据里的校验和与本次公告不符则是 relay 换了同版本的产物，旧暂存作废重下。
	// staleMeta 非空时表示暂存残缺或作废：过了冷却与次数门禁才记日志、清残片、重下，
	// 冷却期内每个 tick 静默跳过（否则 30 秒一条日志刷屏）。
	staleMeta := ""
	if meta, ok := ReadMeta(r.dir, val.Latest); ok {
		if NormalizeSHA256(meta.SHA256) == val.SHA256 {
			if _, statErr := os.Stat(CandidatePath(r.dir, val.Latest)); statErr == nil {
				// 元数据与候选都在且就是本次公告的产物：下载已完成，不必再下。
				r.clearTargetIfDone(val)
				r.mu.Unlock()
				return false
			}
			staleMeta = "暂存候选 %s 的文件已丢失（可能被安全软件隔离），重新下载"
		} else {
			// 同版本但校验和与公告不符：relay 撤回过产物，旧的暂存不能装。
			staleMeta = "暂存候选 %s 的校验和与最新公告不符（relay 已换产物），重新下载"
		}
	}
	// 连续失败达上限后冷却一段时间再试：relay 会一直公告这个版本，
	// 服务无人值守时不能让三次网络抖动变成「本进程内永不升级」。
	if gaveUpAt, ok := r.gaveUp[val.Latest]; ok {
		if d := time.Since(gaveUpAt); d < r.retryCooldown {
			r.mu.Unlock()
			return false
		}
		delete(r.gaveUp, val.Latest)
		delete(r.attempts, val.Latest)
		r.logf("冷却结束，重新尝试下载 %s", val.Latest)
	}
	attempts := r.attempts[val.Latest]
	if attempts >= 3 {
		r.mu.Unlock()
		return false
	}
	r.attempts[val.Latest] = attempts + 1
	r.mu.Unlock()

	if staleMeta != "" {
		r.logf(staleMeta, val.Latest)
		RemoveStaged(r.dir, val.Latest)
	}
	r.logf("正在下载 %s（%s）", val.Latest, val.URL)
	path, err := Download(ctx, val.URL, val.SHA256, r.dir, val.Latest, nil)
	if err != nil {
		// 校验和不符是永久失败：重试只会把同一个（多半是别的平台的）安装包再下几遍。
		// 常见原因是 relay 只给了一个平台的 --sha256、下载模板却按平台分发，本机拿到的
		// 产物天然对不上。直接放弃这个版本，不再每小时重下上百 MiB。
		if errors.Is(err, ErrChecksumMismatch) {
			r.logf("放弃自动升级到 %s：%v（校验和是永久不符，不再重试；请检查 relay 的 --sha256 / sha256_by_platform 是否覆盖本机平台）", val.Latest, err)
			r.mu.Lock()
			r.abandoned[val.Latest] = true
			r.clearTargetIfDone(val)
			r.mu.Unlock()
			return true
		}
		r.logf("下载 %s 失败（第 %d 次）: %v", val.Latest, attempts+1, err)
		if attempts+1 >= 3 {
			r.logf("放弃自动升级到 %s：多次下载失败，%s 后自动重试", val.Latest, r.retryCooldown)
			r.mu.Lock()
			r.gaveUp[val.Latest] = time.Now()
			r.clearTargetIfDone(val)
			r.mu.Unlock()
		}
		return true
	}
	if r.mode == ModeStage {
		r.logf("已下载并校验 %s，暂存于 %s；下次启动生效", val.Latest, path)
	} else {
		r.logf("已下载并校验 %s，暂存于 %s；没有协助会话时切换", val.Latest, path)
	}
	r.mu.Lock()
	// 只清「本次处理的这一份」目标：下载期间 Offered 可能换上新目标（新版本、同版本
	// 换产物），无条件清零会把新目标一并丢掉、那个版本永远不会被下载。
	r.clearTargetIfDone(val)
	r.mu.Unlock()
	return false
}

// clearTargetIfDone 只在目标仍是「本次处理的这一份」时清掉它。调用方必须已持有 r.mu。
func (r *Runner) clearTargetIfDone(val Version) {
	if r.target != nil && r.target.Latest == val.Latest && r.target.SHA256 == val.SHA256 {
		r.target = nil
	}
}

// tryApply 调用 Apply 切换。返回 true 表示 Apply 报告「文件已换好、应让位」
// （ExitSentinel），此时版本已记为已应用并停止重试——把它当失败会让进程一直跑旧版、
// 服务监管永远不会拉起新版。返回 false 表示未切换或切换失败；失败有次数上限，
// 连续 3 次后放弃该版本（等 relay 公告新版本时经 Offered 重置），避免每个 tick 刷日志。
func (r *Runner) tryApply(ctx context.Context, staged Staged) bool {
	if r.hasApplied(staged.Version) {
		return false
	}
	r.mu.Lock()
	if r.abandoned[staged.Version] {
		r.mu.Unlock()
		return false
	}
	r.mu.Unlock()
	err := r.apply(ctx, staged)
	if err != nil && !errors.Is(err, ExitSentinel) {
		r.mu.Lock()
		r.applyFails[staged.Version]++
		fails := r.applyFails[staged.Version]
		if fails >= 3 {
			r.abandoned[staged.Version] = true
			r.mu.Unlock()
			r.logf("放弃切换到 %s：连续 %d 次失败（%v），等 relay 公告新版本后重试", staged.Version, fails, err)
			return false
		}
		r.mu.Unlock()
		r.logf("切换到 %s 失败（第 %d 次）: %v", staged.Version, fails, err)
		return false
	}
	r.mu.Lock()
	r.applied = staged.Version
	r.mu.Unlock()
	if errors.Is(err, ExitSentinel) {
		r.logf("已切换到 %s，准备重启进程", staged.Version)
		return true
	}
	r.logf("已切换到 %s", staged.Version)
	return false
}

// hasApplied 报告某个版本是否已经触发过切换。
func (r *Runner) hasApplied(version string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.applied == version
}

// String 便于日志。
func (m Mode) String() string { return string(m) }

// Describe 返回一句用于启动日志的说明。
func Describe(mode Mode, enabled bool) string {
	if !enabled || mode == ModeOff {
		return "自升级: 关闭"
	}
	switch mode {
	case ModeStage:
		return "自升级: 仅下载暂存（下次启动生效）"
	case ModeAuto:
		return "自升级: 空闲时自动切换"
	default:
		return fmt.Sprintf("自升级: %s", mode)
	}
}
