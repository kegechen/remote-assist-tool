package tools

import (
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
// 也都是合法输入），这里必须一并识别，否则 Ctrl 会被当成普通键、排在普通键之前抬起。
func isModifierKey(key string) bool {
	switch key {
	case "Control", "ControlLeft", "ControlRight", "Ctrl", "CtrlRight",
		"Shift", "ShiftLeft", "ShiftRight",
		"Alt", "AltLeft", "AltRight", "Option", "OptionRight",
		"Meta", "MetaLeft", "MetaRight", "Command", "CommandRight",
		"OS", "Super", "AltGraph":
		return true
	}
	return false
}

// keyAlias 把同一物理键的不同写法归一到同一个名字。
//
// 按下与抬起可能用不同写法（Control vs ControlLeft），不归一就会在账上留下一个
// 永远不会被抬起的残余项。
//
// 归一目标必须是**三个平台都认的写法**（这是能安全归一的全部前提）：Linux 的
// x11NamedKeys 只认不带平台后缀的名字，`Command` / `Super` / `Option` / `Ctrl` /
// `Esc` 在 Linux 上都会被判成"当前键盘布局没有键"；而归一后的值只在释放时才用，
// 一旦平台不认，键就再也抬不起来。
var keyAlias = map[string]string{
	// Ctrl：左 Ctrl 是标准做法（macOS 上右 Ctrl 要额外映射到 RightCtrl 键码）。
	"Ctrl": "Control", "ControlLeft": "Control", "ControlRight": "Control", "CtrlRight": "Control",
	"ShiftLeft":  "Shift", "ShiftRight": "Shift",
	"AltLeft": "Alt", "AltRight": "Alt", "Option": "Alt", "OptionRight": "Alt",
	"MetaLeft": "Meta", "MetaRight": "Meta", "Command": "Meta", "CommandRight": "Meta",
	"OS": "Meta", "Super": "Meta",
	"Esc": "Escape", "Spacebar": " ",
}

func canonKey(key string) string {
	if a, ok := keyAlias[key]; ok {
		return a
	}
	return key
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

// ReleaseAllInputs 抬起所有仍被按住的键与鼠标键，返回释放的数量。
//
// 尽力而为：单个释放失败不中断后续（一个抬不起来不该连累其他的）。
// 调用时机：协助会话结束、进程收到退出信号、应用新版本退出前。
//
// 等锁用 lockInputTimeout 的 5 秒：注入锁只被单批注入短暂握着（一批最多 200 个事件，
// 注入本身是异步投递），正常几百毫秒内就能拿到；真拿不到（注入卡死）也不该让收尾
// 无限拖住主循环——那会把"按键没抬起"换成"会话卡住不重连"。
func ReleaseAllInputs() int {
	// 与正常注入同一把锁：避免在别人正注入到一半时插进去释放。
	if err := lockInputTimeout(); err != nil {
		// 拿不到锁说明有注入卡着，它自己的收尾会抬起本批记下的键；
		// 账本里更早的批次由下一次收尾处理。
		return 0
	}
	defer unlockInput()
	return releaseTrackedInputs()
}

// releaseTrackedInputs 取出并清空账上的按下项，逐个抬起。调用方必须已持有 inputSem。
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
	inputState.buttons = make(map[string]heldButton)
	inputState.keys = make(map[string]struct{})
	inputState.mods = make(map[string]struct{})
	inputState.mu.Unlock()

	// 平台层状态（macOS 的修饰键位掩码等）也要清：它不清会让下一个会话接着带 flags。
	defer clearPlatformInputState()
	if len(btns)+len(keys)+len(mods) == 0 {
		return 0
	}
	ops := lazyDesktopOps()
	if ops == nil {
		return 0
	}
	n := 0
	for _, b := range btns {
		if ops.Mouse("up", b.x, b.y, b.button, 0) == nil {
			n++
		}
	}
	for _, k := range keys {
		if ops.Key(k, true) == nil {
			n++
		}
	}
	// 修饰键放在最后。
	for _, k := range mods {
		if ops.Key(k, true) == nil {
			n++
		}
	}
	return n
}

// lockInputTimeout 与 lockInput 相同，但不等 ctx，只等一个超时：
// 会话收尾 / 进程退出路径上都没有 ctx，也不能无限等。
//
// 5 秒够正常注入跑完一到两批；再长就说明注入卡住了，此时放弃比让退出流程僵住好。
func lockInputTimeout() error {
	t := time.NewTimer(5 * time.Second)
	defer t.Stop()
	select {
	case inputSem <- struct{}{}:
		return nil
	case <-t.C:
		return errInputBusy
	}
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
