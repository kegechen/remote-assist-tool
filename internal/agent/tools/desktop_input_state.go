package tools

import (
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// 进程级"已按下"输入跟踪。
//
// heldInputs 只能管住"本批次"，批次成功就丢弃（跨批次的 key_down / key_up 是正常用法）。
// 但协助端随时可能消失：浏览器崩溃、断网、被杀进程。那种情况下没有任何一批会走到
// release，被按住不放的 Ctrl / Alt / Shift / 鼠标键会留在被协助方的机器上，用户本地
// 操作全乱（Ctrl+点击变成多选、Ctrl+滚轮缩放页面……），且不会自己恢复。
//
// 这里的跟踪器跨批次记录"当前还按着哪些"，由 InputTool 在每次注入成功后更新，
// 会话结束或进程退出时统一抬起（ReleaseAllInputs）。

// inputState 是进程内唯一的按下状态。用互斥而不是原子：更新与释放都要成对操作
// 键集合与鼠标键集合，拆开会导致"释放时漏掉刚按下的那个"。
var inputState = struct {
	mu      sync.Mutex
	keys    map[string]struct{} // 普通键（按 KeyboardEvent.key 命名）
	mods    map[string]struct{} // 修饰键（与 keys 分开只是为了取整释放时的顺序）
	buttons map[string]heldButton
}{}

func init() {
	inputState.keys = make(map[string]struct{})
	inputState.mods = make(map[string]struct{})
	inputState.buttons = make(map[string]heldButton)
}

// lastInputNanos 是最近一次成功注入的 UnixNano 时间戳。
//
// 用途只有一个：P2P 隧道的保留期里判断"协助端是否还在动作"。relay 那侧已经断了，
// 若保留期内长时间没有任何注入到达，协助端多半已经崩溃——此时隧道还通着，不会有
// 任何一"轮"结束来触发收尾，被按住的键就会一直留在目标机上。
var lastInputNanos atomic.Int64

// HeldInputCount 返回当前仍按着的键与鼠标键的数量。
func HeldInputCount() int {
	inputState.mu.Lock()
	defer inputState.mu.Unlock()
	return len(inputState.keys) + len(inputState.mods) + len(inputState.buttons)
}

// LastInputActivity 返回最近一次成功注入的时间；从未注入过时返回零值。
func LastInputActivity() time.Time {
	n := lastInputNanos.Load()
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n)
}

// markInputActivity 记录一次成功注入。
func markInputActivity() { lastInputNanos.Store(time.Now().UnixNano()) }

// isModifierKey 判断是否为修饰键。修饰键要最后抬起：先抬 Ctrl 而 shift 还按着，
// 中间的 shift 状态会被目标程序当成一次独立的 Shift 按下。
//
// 键名大小写写法不一（Windows 侧 resolveVK 先 ToLower，所以 Ctrl/CtrlLeft/MetaLeft
// 也都是合法输入；旧版 v1 端还可能直接发全小写 control/shift），这里必须大小写不敏感，
// 否则 Ctrl 会被当成普通键、排在普通键之前抬起，且 key_down "Control" 与 key_up "control"
// 配不上对、账上留下抬不掉的残余。
func isModifierKey(key string) bool {
	switch strings.ToLower(key) {
	case "control", "controlleft", "controlright", "ctrl", "ctrlright",
		"shift", "shiftleft", "shiftright",
		"alt", "altleft", "altright", "option", "optionright",
		"meta", "metaleft", "metaright", "command", "commandright",
		"winleft", "winright", "os", "super", "superleft", "superright", "altgraph":
		return true
	}
	return false
}

// keyAlias 把同一物理键的不同写法归一到同一个名字。
//
// 按下与抬起可能用不同写法（Control vs ControlLeft；不同版本的协助端大小写也不一），
// 不归一就会在账上留下一个永远不会被抬起的残余项。
//
// 归一目标必须是**三个平台都认的写法**（这是能安全归一的全部前提）：Linux 的
// x11NamedKeys 只认不带平台后缀的名字，`Command` / `Super` / `Option` / `Ctrl` /
// `Esc` 在 Linux 上都会被判成"当前键盘布局没有键"；而归一后的值只在释放时才用，
// 一旦平台不认，键就再也抬不起来。
//
// 修饰键名大小写不敏感（查表用小写键）：旧版 v1 端会发 "control" 这类全小写写法，
// 规范化到同一个规范名，既保证配对，也保证释放时平台能解析。普通键（单字符、功能键、
// 方向键）不在此表、也不做大小写折叠——它们按两端一致的原始写法记账；若某端大小写
// 写法不同（如 "Return" vs "return"），会各自记一项，但释放时平台按键名解析，
// 多抬一次无副作用，最坏也只是账上留一项待下次收尾重抬。
var keyAlias = map[string]string{
	// 修饰键区分左右侧：四端底层键码对左右修饰键均独立（Windows VK_RCONTROL/VK_RSHIFT/VK_RMENU/
	// VK_RWIN、X11 *_R、Wayland KEY_RIGHT*、macOS kVK_Right*），折叠成左侧名会导致断线释放
	// 抬错物理键码、右修饰键永久卡死。四个右侧规范名（ControlRight/ShiftRight/AltRight/MetaRight）
	// 在 Windows/X11/Wayland/macOS 四端均原生可解析。
	"ctrl": "Control", "controlleft": "Control",
	"ctrlright": "ControlRight",
	"shiftleft": "Shift",
	"altleft": "Alt", "option": "Alt",
	"optionright": "AltRight",
	"metaleft": "Meta", "command": "Meta", "winleft": "Meta", "os": "Meta", "super": "Meta", "superleft": "Meta",
	"commandright": "MetaRight", "winright": "MetaRight", "superright": "MetaRight",
	"esc": "Escape", "spacebar": " ", "space": " ",
}

func canonKey(key string) string {
	lower := strings.ToLower(key)
	if a, ok := keyAlias[lower]; ok {
		return a
	}
	// 已在规范写法的修饰键（Control / Shift / Enter ...）：统一成大写首字母的规范名，
	// 让 key_down "control" 与 key_up "Control" 落到同一项；非键名（单字符、功能键）原样返回。
	if isModifierKey(key) {
		return canonicalModifier(lower)
	}
	// ASCII 单字母统一折叠小写：防止按住 Shift 期间按下 'a'、松开 Shift 前后抬起 'A'
	// 造成账本里残留幻影键 'a'。
	if len(key) == 1 && key[0] >= 'A' && key[0] <= 'Z' {
		return lower
	}
	return key
}

// canonicalModifier 把小写修饰键名映射回各平台键表认得的规范写法（保留左右侧区分）。
func canonicalModifier(lower string) string {
	switch lower {
	case "control", "controlleft", "ctrl":
		return "Control"
	case "controlright", "ctrlright":
		return "ControlRight"
	case "shift", "shiftleft":
		return "Shift"
	case "shiftright":
		return "ShiftRight"
	case "alt", "altleft", "option":
		return "Alt"
	case "altright", "optionright":
		return "AltRight"
	case "meta", "metaleft", "command", "winleft", "os", "super", "superleft":
		return "Meta"
	case "metaright", "commandright", "winright", "superright":
		return "MetaRight"
	case "altgraph":
		// 各平台键表都不认 "AltGraph"（Windows namedKeys、macOS macKeyCodes、X11
		// x11NamedKeys 均无此名），按下后收尾永远抬不起来。归一到 Alt，正常抬键。
		return "Alt"
	}
	return lower
}

// noteKeyDown 记录一次成功的按下。
func noteKeyDown(key string) {
	key = canonKey(key)
	inputState.mu.Lock()
	defer inputState.mu.Unlock()
	if isModifierKey(key) {
		inputState.mods[key] = struct{}{}
		return
	}
	inputState.keys[key] = struct{}{}
}

// noteKeyUp 记录一次成功的抬起。
func noteKeyUp(key string) {
	key = canonKey(key)
	inputState.mu.Lock()
	defer inputState.mu.Unlock()
	if isModifierKey(key) {
		delete(inputState.mods, key)
		return
	}
	delete(inputState.keys, key)
}

// noteButtonDown 记录一次成功的鼠标按下。位置一并记下：抬起事件要发在按下的同一坐标，
// 否则部分程序会把这次抬起当成一次新点击。
func noteButtonDown(button string, x, y int) {
	inputState.mu.Lock()
	defer inputState.mu.Unlock()
	inputState.buttons[button] = heldButton{button: button, x: x, y: y}
}

// noteButtonUp 记录一次成功的鼠标抬起。
func noteButtonUp(button string) {
	inputState.mu.Lock()
	defer inputState.mu.Unlock()
	delete(inputState.buttons, button)
}

// noteMouseMove 拖拽期间刷新已按下鼠标键的最新坐标：避免 macOS/Wayland 在断线释放时把
// 鼠标拉回拖拽起点坐标，保持与 Windows/X11（原地抬起）语义一致。
func noteMouseMove(x, y int) {
	inputState.mu.Lock()
	if len(inputState.buttons) > 0 {
		for k, b := range inputState.buttons {
			b.x, b.y = x, y
			inputState.buttons[k] = b
		}
	}
	inputState.mu.Unlock()
}

// ReleaseAllInputs 抬起所有仍被按住的键与鼠标键，返回释放的数量。
//
// 尽力而为：单个释放失败不中断后续（一个抬不起来不该连累其他的）。
// 调用时机：协助会话结束、进程收到退出信号、应用新版本退出前。
//
// 先看账本再抢锁：会话收尾每一轮都会调到这里，而多数轮次账本为空（没人把键按着）。
// 空账本时无项可抬，顺手清空平台层纯内存态（如 macOS 修饰位）后直接返回，不必去抢注入锁。
func ReleaseAllInputs() int {
	return ReleaseAllInputsWithTimeout(5 * time.Second)
}

// ReleaseAllInputsWithTimeout 与 ReleaseAllInputs 相同，但允许调用方指定等待注入锁的上限
// （例如进程退出路径在 Windows CTRL_CLOSE_EVENT 5s 宽限内应使用更短预算，避免被强杀）。
func ReleaseAllInputsWithTimeout(timeout time.Duration) int {
	if HeldInputCount() == 0 {
		// 空账本绝不阻塞等注入锁：若锁恰好空闲，则持锁安全清理平台内存态（如 macOS 修饰位）
		// 避免与并发 InputTool.Run 竞态；若锁正被在途注入占用，则立刻返回，由在途注入自行收尾。
		select {
		case inputSem <- struct{}{}:
			defer unlockInput()
			if HeldInputCount() == 0 {
				clearPlatformInputState()
				return 0
			}
			return releaseTrackedInputs()
		default:
			return 0
		}
	}
	if err := lockInputFor(timeout); err != nil {
		// 拿不到锁说明有注入卡着，它自己的收尾会抬起本批记下的键；
		// 账本里更早的批次由下一次收尾处理。
		return 0
	}
	defer unlockInput()
	if HeldInputCount() == 0 {
		clearPlatformInputState()
		return 0
	}
	return releaseTrackedInputs()
}

// ReleaseInputsIfIdle 供保留期看门狗使用：持注入锁后再次复核 LastInputActivity，
// 消除锁外判空闲到拿锁之间刚有新注入落下的 TOCTOU 误抬。
func ReleaseInputsIfIdle(idle time.Duration) int {
	if HeldInputCount() == 0 {
		return 0
	}
	if err := lockInputFor(5 * time.Second); err != nil {
		return 0
	}
	defer unlockInput()
	last := LastInputActivity()
	if !last.IsZero() && time.Since(last) < idle {
		return 0
	}
	return releaseTrackedInputs()
}

// releaseTrackedInputs 抬起账上的按下项，逐个注入 up；抬起失败的项写回账本，
// 留给下一次收尾（会话结束、进程退出、或者保留期看门狗）重试。调用方必须已持有 inputSem。
//
// 不能"先清空再释放、失败只丢不记"：这样一旦某次平台调用偶发失败（X11 连接瞬断、
// Wayland uinput 写入失败），该项就从账上消失，之后任何收尾都无项可抬，
// 按键永久留在被协助方的机器上——正是本模块要消灭的故障。
func releaseTrackedInputs() int {
	inputState.mu.Lock()
	btns := make([]heldButton, 0, len(inputState.buttons))
	for _, b := range inputState.buttons {
		btns = append(btns, b)
	}
	keys := make([]string, 0, len(inputState.keys))
	for k := range inputState.keys {
		keys = append(keys, k)
	}
	mods := make([]string, 0, len(inputState.mods))
	for k := range inputState.mods {
		mods = append(mods, k)
	}
	inputState.mu.Unlock()

	if len(btns)+len(keys)+len(mods) == 0 {
		clearPlatformInputState()
		return 0
	}
	ops := lazyDesktopOps()
	if ops == nil {
		clearPlatformInputState()
		return 0
	}
	n := 0
	var failedBtns []heldButton
	var failedKeys, failedMods []string
	for _, b := range btns {
		if ops.Mouse("up", b.x, b.y, b.button, 0) == nil {
			// 抬起成功后账本里不该再有它；删除是幂等的（也覆盖"释放期间又被重新记上"的情况）。
			inputState.mu.Lock()
			delete(inputState.buttons, b.button)
			inputState.mu.Unlock()
			n++
		} else {
			failedBtns = append(failedBtns, b)
		}
	}
	for _, k := range keys {
		if ops.Key(k, true) == nil {
			inputState.mu.Lock()
			delete(inputState.keys, k)
			inputState.mu.Unlock()
			n++
		} else {
			failedKeys = append(failedKeys, k)
		}
	}
	// 修饰键放在最后。
	for _, k := range mods {
		if ops.Key(k, true) == nil {
			inputState.mu.Lock()
			delete(inputState.mods, k)
			inputState.mu.Unlock()
			n++
		} else {
			failedMods = append(failedMods, k)
		}
	}
	if len(failedBtns)+len(failedKeys)+len(failedMods) > 0 {
		// 抬起失败的项写回账本（合并，不覆盖期间新按下的）。有失败项待重试时不提前清平台态。
		inputState.mu.Lock()
		for _, b := range failedBtns {
			if _, exists := inputState.buttons[b.button]; !exists {
				inputState.buttons[b.button] = b
			}
		}
		for _, k := range failedKeys {
			if _, exists := inputState.keys[k]; !exists {
				inputState.keys[k] = struct{}{}
			}
		}
		for _, k := range failedMods {
			if _, exists := inputState.mods[k]; !exists {
				inputState.mods[k] = struct{}{}
			}
		}
		inputState.mu.Unlock()
	} else {
		// 全部抬起成功，再把平台层（如 macOS 修饰键掩码）归零。
		clearPlatformInputState()
	}
	return n
}

// lockInputFor 在指定超时内获取 inputSem；timeout <= 0 时默认 5 秒。
func lockInputFor(timeout time.Duration) error {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case inputSem <- struct{}{}:
		return nil
	case <-t.C:
		return errInputBusy
	}
}

// lockInputTimeout 与 lockInputFor(5s) 等价。
func lockInputTimeout() error {
	return lockInputFor(5 * time.Second)
}

type inputBusyError struct{}

func (inputBusyError) Error() string { return "input busy" }

var errInputBusy error = inputBusyError{}

// clearPlatformInputState 清掉平台层（目前只有 macOS 有）的进程级输入状态。
// 它们是全局变量，不清会被下一个会话继承。
func clearPlatformInputState() {
	platformClearInputState()
}

// resetInputStateForTest 清空账本（不注入任何事件）。测试用。
func resetInputStateForTest() {
	inputState.mu.Lock()
	inputState.keys = make(map[string]struct{})
	inputState.mods = make(map[string]struct{})
	inputState.buttons = make(map[string]heldButton)
	inputState.mu.Unlock()
}
