package tools

import "time"

// 发送侧自适应码率（ABR）：唯一的拥塞信号是「往隧道塞帧时被阻塞了多久」——发送协程被
// sink.Send 拖住，说明链路带宽或对端消费跟不上。它不依赖协议改动，也不用等前端发现帧率
// 掉了再重开整条流。
//
// 滞回规则：
//   - 单帧阻塞超过 stallFrame 记一次拥塞；evalWindow 内的拥塞累计到 cutStrikes 才降档；
//   - 两次变更至少隔 minCutGap，避免编码器反复重建；
//   - 持续 growAfter 无阻塞才回升一档。
//
// ABR 只调 bitrate 阶梯与帧率，不改分辨率与编码尺寸：改档走 VideoEncoder.Reconfigure
// 重建编码器并强制关键帧；分辨率变化留给前端自动档重开新流（新解码器），避免同一路流
// 中途换 coded size 导致硬解异常/黑屏。
type abrConfig struct {
	stallFrame time.Duration
	evalWindow time.Duration
	cutStrikes int
	minCutGap  time.Duration
	growAfter  time.Duration
}

func defaultABRConfig() abrConfig {
	// stallFrame 取 60ms：30fps 的帧间隔才 33ms，单帧往邮箱里塞就被挡 60ms 以上说明
	// 发送侧已经积压。其余参数参考 AutoSize 的 SHRINK/GROW 滞回量级。
	return abrConfig{
		stallFrame: 60 * time.Millisecond,
		evalWindow: 2 * time.Second,
		cutStrikes: 2,
		minCutGap:  2 * time.Second,
		growAfter:  12 * time.Second,
	}
}

// abrMinFPS 阶梯降到底后再降档时的帧率下限：再低就影响可操作性了。
const abrMinFPS = 30

type abrAction int

const (
	abrHold abrAction = iota
	abrDown
	abrUp
)

type videoABR struct {
	cfg        abrConfig
	strikes    int
	lastStall  time.Time
	lastChange time.Time
	started    time.Time
	// lastLossMark 限速 ObserveLoss 的计数节奏：反馈约每 500ms 一次，逐帧调用不能重复记 strike。
	lastLossMark time.Time
}

// 数据报丢帧率阈值与观察节奏：坏帧率 ≥ abrLossHighPct 视为拥塞（促降档）；高于 0 未到阈值
// 只重置"平静期"（阻止回升），不促降档。
const (
	abrLossHighPct       = 5.0
	abrLossNoiseFloorPct = 0.5 // 有效丢帧噪底（%），过滤 EWMA 极小衰减尾数避免长时锁死回升
	abrLossMarkGap       = 300 * time.Millisecond
)

// ObserveLoss 喂一次数据报实测坏帧率（%）。数据报路径没有发送侧背压，这是它的拥塞信号。
func (a *videoABR) ObserveLoss(lossPct float64, now time.Time) abrAction {
	if a.started.IsZero() {
		a.started = now
	}
	if !a.lastLossMark.IsZero() && now.Sub(a.lastLossMark) < abrLossMarkGap {
		return abrHold
	}
	a.lastLossMark = now
	if lossPct >= abrLossHighPct {
		if a.strikes > 0 && now.Sub(a.lastStall) <= a.cfg.evalWindow {
			a.strikes++
		} else {
			a.strikes = 1
		}
		a.lastStall = now
		if a.strikes >= a.cfg.cutStrikes && now.Sub(a.lastChange) >= a.cfg.minCutGap {
			return abrDown
		}
		return abrHold
	}
	if lossPct >= abrLossNoiseFloorPct {
		// 有有效丢帧但未到阈值：重置回升的平静期（链路不富余），不促降档。
		a.lastStall = now
	}
	return abrHold
}

func newVideoABR(cfg abrConfig) *videoABR {
	if cfg.stallFrame <= 0 {
		cfg.stallFrame = 60 * time.Millisecond
	}
	if cfg.evalWindow <= 0 {
		cfg.evalWindow = 2 * time.Second
	}
	if cfg.cutStrikes <= 0 {
		cfg.cutStrikes = 2
	}
	if cfg.minCutGap <= 0 {
		cfg.minCutGap = 2 * time.Second
	}
	if cfg.growAfter <= 0 {
		cfg.growAfter = 12 * time.Second
	}
	return &videoABR{cfg: cfg}
}

// Observe 记录一帧的发送阻塞时长（没阻塞传 0 或很小的值），返回要求的调档动作。
func (a *videoABR) Observe(stall time.Duration, now time.Time) abrAction {
	if a.started.IsZero() {
		a.started = now
	}
	if stall >= a.cfg.stallFrame {
		if a.strikes > 0 && now.Sub(a.lastStall) <= a.cfg.evalWindow {
			a.strikes++
		} else {
			a.strikes = 1
		}
		a.lastStall = now
		if a.strikes >= a.cfg.cutStrikes && now.Sub(a.lastChange) >= a.cfg.minCutGap {
			return abrDown
		}
		return abrHold
	}
	// 没有拥塞：从「最近一次任一事件」起算，连续平静 growAfter 才允许回升。
	ref := a.started
	if a.lastChange.After(ref) {
		ref = a.lastChange
	}
	if a.lastStall.After(ref) {
		ref = a.lastStall
	}
	if now.Sub(ref) >= a.cfg.growAfter {
		return abrUp
	}
	return abrHold
}

// Applied 在调用方处理完一次判定（含已到阶梯尽头无档可调）后调用：重置窗口计时，避免
// 下一帧立刻重复判定同一件事。
func (a *videoABR) Applied(now time.Time) {
	a.lastChange = now
	a.strikes = 0
}
