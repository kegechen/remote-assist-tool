# 13 项可靠性优化 — 设计方案

- 日期：2026-12-09（v4 定稿 2026-12-10）
- 状态：**v4 已定稿，进入执行**（§8 防休眠、§10 隐私屏**暂缓**：三条阻断未解决前不做；其余按 §20 目标推进）
- 变更记录：v1→v2：§8 默认开、§10 重写（仅遮挡/Win+Mac）、§5.3/§6mac/§12 不做。v2→v3：修 defer LIFO 方向与副作用、隐私屏 fail-open 改 Job Object、健康判据改子进程自检、防休眠改本机输入判据、光标坐标系与 lane、解码退避、限流覆盖范围、分期与拍板口径（详见 §19）。v3→v4：按用户决定 §8/§10 暂缓，范围收敛为 §20 目标清单。v4→v5（G9/G10 复审后修订）：前端能力改走环境变量 `REMOTE_FRONTEND_CAPS`（避免旧 cli 遇未注册旗标 ExitOnError，H2）；GUI 重排层显式识别 `RATC` 透传（H1）；每轮流开始同时清 `cursorSw/Sh`（S2）。
- 关联：本方案覆盖能力的调研记录（含 file:line 证据）
- 方案定位：本方案只沉淀设计思路，**不复制任何第三方源码**。

---

## 1. 背景与目标

经完整梳理后，选定 13 项值得落地的优化能力。用户已明确保持现状、不在本方案内的有：观察/控制分离 + 人工接管、断开锁屏、按住心跳、macOS 抓屏光标、自升级启动确认（见 §17）。

本方案要解决的实际问题，按"用户会不会被伤到"排序（~~删除线~~ = v2 已拍板不做）：

| 优先级 | 问题 | 后果 |
|---|---|---|
| 高 | 按键卡住 | 远端 modifier 一直按着，用户整台机器操作失灵 |
| ~~高~~ | ~~自升级无启动确认~~（不做） | 新版本启动即崩，Linux 上旧映像已被删除，无法回退 |
| 高 | 解码错误即整条流重开 | 网络抖动一次就黑屏数秒，且该 codec 本会话永久禁用 |
| 中 | Windows 抓屏无鼠标指针（macOS 不动） | 用户看不到指针，无法定位点击位置 |
| 中 | 远程协助时本机自动休眠 | 长时间无操作画面卡死（屏幕关闭） |
| 中 | IPv6 可轮换地址绕过按 IP 限流 | 暴力猜码可绕开限流 |
| 中 | 工具无副作用标注、回执语义含糊 | AI 宿主误判"注入了"为"生效了" |
| 低 | 无窗口枚举能力 | 只能像素级盲点，无法按标题定位窗口 |
| 低 | 协议格式无金标准测试 | 字段改名无测试拦截，线上兼容靠人肉 |
| 中 | 隐私屏（v2 升级为做，Win+Mac） | 远程协助时本机屏幕内容暴露给旁边的人 |

**目标**：在不破坏现有线上协议、不引入第三方依赖、不改变默认行为（防休眠除外，已拍板默认开）的前提下，按分期落地上述能力。

**项号映射**（沿用此前 15 项调研清单的编号，便于对照）：§2=MCP 注解、§3=回执语义、§4=窗口枚举、§5=按键卡住、§6=抓屏光标、§7=关键帧/解码恢复、§8=防休眠、§9=观察/控制分离 + 人工接管（不做）、§10=隐私屏、§11=relay 限流、§12=自升级确认、§13=直连（不改代码）、§14=格式金标准、§15=文档规范。（早期版本把 §9 误注为"断开锁屏"，以本表为准。）

### 硬约束（红线）

1. **不改线上帧格式**：`DesktopFrameHeader` 保持 36 字节 / `Version=1`。前端 `assets.go:2194` 对非 1 版本直接拒收，改头长会连带 GUI 重排（`desktop_stream_order.go:12` 另抄了一份 36）、保活帧判定（`isHeartbeatFrame` 按 `len==36` 识别）三处同步，风险不成比例。
2. **旧端必须可用**（注意：**旧 agent 往往先于旧 help 存在**，所以新特性对旧对端必须"不发、不要求"）：
   - 新 agent + 旧 help：不得向它发不认识的东西（**实测**：前端 `deskParseBinaryFrame` 遇到坏魔数直接 `return {bad}`，外层随即终止整条流，不是忽略）。
   - 新 help + 旧 agent：缺能力时功能静默不生效，不得报错；也不能发出旧端会拒绝的输入（`validateEvent` 对未知事件类型报错，整批失败）。
   - 一切新行为（光标帧、按住同步等）都以 `toolCapabilities` 能力位为门，对应布尔落进 `proto.Session`（照 `StreamLanes` 的现成模式）。
3. **默认不降级、显式放宽**：所有新增限制/开关默认值 = 当前行为；需要更严/更宽必须显式配置。
   - **唯一例外（已拍板）**：§8 防休眠默认开启。它只在"桌面被使用过"后生效、5 分钟无使用即释放，不构成对默认行为的实质改变。
   - §10 隐私屏**不**适用例外：遮挡会改变本机可用性，必须显式 `--privacy-screen` 才开启。
4. **不引入第三方依赖**（`go.mod` 目前仅 quic-go / x/crypto / x/sys / pty / purego / xgb）。确需新增时单独列出并等批准。
5. **不部署、不重启线上 relay**，不提 PR 到部署分支，除非用户单独确认（沿用既有规则）。
6. **新功能走单独分支 + 单独 worktree**，不直接动 `master`。

---

## 2. MCP 工具注解（readOnlyHint / destructiveHint）

### 现状（已核实）

- `internal/mcp/schema.go`：`Schema` 只有 `Name/Description/InputSchema`，无注解字段。
- `AllSchemas()` 逐条字面量构造；`tools/list` 原样返回 → 加字段即对外生效。
- `internal/agent/agent.go` 的 `Tool` 接口只有 `Name()/Run()`，**没有**元数据方法 → 注解只能写在 mcp 层，不能从 tool 自动推导。
- `internal/gui/mcpclient.go` 的 `ListTools` 全仓无生产调用方。

### 设计

`Schema` 增加可选字段：

```go
type Annotations struct {
    Title           string `json:"title,omitempty"`
    ReadOnlyHint    *bool  `json:"readOnlyHint,omitempty"`   // 指针：区分"未声明"与"false"
    DestructiveHint *bool  `json:"destructiveHint,omitempty"`
    IdempotentHint  *bool  `json:"idempotentHint,omitempty"`
    OpenWorldHint   *bool  `json:"openWorldHint,omitempty"`
}
type Schema struct {
    Name        string          `json:"name"`
    Description string          `json:"description"`
    InputSchema json.RawMessage `json:"inputSchema"`
    Annotations *Annotations    `json:"annotations,omitempty"`
}
```

用**指针**而不是 `bool`：MCP 规范里 `destructiveHint` 缺省语义为 true、`readOnlyHint` 缺省为 false，省略与显式 false 含义不同，不能用零值混淆。

逐工具取值（只列有争议的，其余按直觉）：

| 工具 | readOnly | destructive | 说明 |
|---|---|---|---|
| `read_file` / `list_dir` / `stat` / `glob` / `grep` / `process_list` / `tail_log` | true | — | 只读 |
| `screen_capture` | **不声明** | — | 不改远端状态，但会把屏幕全部可见内容（可能含密码/私信）读走；标只读会让宿主免确认反复截屏，隐私代价大于"少弹一次确认" |
| `write_file` / `process_kill` | false | **true** | 破坏性 |
| `exec` | false | **true** | 任意命令 |
| `input` | false | **true** | 注入键鼠，可能破坏前台状态 |
| `upload_file` / `download_file` | false / true | — | 上传写盘，下载只读 |
| `pty_*` | false | true | 真终端 |

`desktop_stream` 不是 MCP 工具（只在 `internal/mcp/bridge.go:46` 的路由里出现，不会进 `tools/list`），因此本表不收录；原先"给 desktop_stream 标 readOnly"的设想不适用。

### 兼容性

纯增量。MCP 规范允许未知字段，旧宿主忽略 `annotations`。不改任何工具行为。

### 验收

- `internal/mcp/schema_test.go`：逐工具断言注解值；断言 `AllSchemas()` 中每个工具都有 `Annotations` 非空。
- `tools/list` 输出人工比对一次。

**工作量**：小。

---

## 3. 工具描述"回执 ≠ 成功"

### 现状（已核实）

- `input` 返回 `{"applied": n}`（`InputTool.Run` 末尾构造的 `InputResult`），语义是"注入调用成功"，不是"应用已响应"。
- `schema.go` 的 `input` 描述只讲事件类型，没有这层提示。`exec` / `process_kill` 同样只描述参数。

### 设计

定义一段共用文案常量，按工具类型拼接：

```go
// 注入类（input / click 等）
const receiptNoteInject = "回执只表示输入事件已提交给操作系统，不代表目标窗口接收、处理或产生了任何效果。"
// 进程类（exec / pty_*）
const receiptNoteExec = "回执只表示进程已启动/已结束，退出码是进程结果，不代表目标应用的行为符合预期。"
// 文件类（write_file / upload_file）
const receiptNoteWrite = "回执只表示文件已写入，不代表目标程序读取或应用了它。"
```

追加到对应工具 `Description` 末尾（保持现有描述不动，只加尾巴）。

### 兼容性

纯文案。注意：描述会进每次 `tools/list` 与系统提示词，长度有成本 → 每段控制在 40 字内。

### 验收

- `schema_test.go`：断言各工具描述包含对应尾注。

**工作量**：小。

---

## 4. 结构化 UI 操作（窗口枚举 / 聚焦）

### 现状（已核实）

- 全仓无 `EnumWindows` / `GetWindowText` / `_NET_CLIENT_LIST` / `AXUIElement` / `NSWorkspace`。
- `DesktopOps`（`desktop.go:42-67`）只有 Displays/Capture/CaptureHint/CaptureScaledHint/Bounds/Mouse/Key/Text/SAS/Lock。
- 现有能力只能 `screen_capture` + 像素级 `input`。

### 设计（只做第一阶段）

**不做**完整可访问性树（UIA/AX）——那是数倍工程量且需要 cgo，放到"不做/二期"。

第一阶段只做两个工具：

```go
// 可选接口，避免改动 DesktopOps 结构体字段（各平台后端逐步实现）
type WindowOps interface {
    ListWindows() ([]WindowInfo, error)
    FocusWindow(id string) error
}
type WindowInfo struct {
    ID        string `json:"id"` // 平台句柄的稳定编码（Windows HWND / X11 XID / macOS CGWindowNumber）
    Title     string `json:"title"`
    App       string `json:"app,omitempty"`
    X, Y      int    `json:"x"` // 物理像素
    W, H      int    `json:"w"`
    Minimized bool   `json:"minimized,omitempty"`
    Focused   bool   `json:"focused,omitempty"`
}
```

通过 `ops, ok := any(o).(WindowOps)` 类型断言使用；未实现的平台返回 `unsupported`。

平台实现：

| 平台 | 枚举 | 聚焦 |
|---|---|---|
| Windows | `EnumWindows` + `GetWindowTextW` + `IsWindowVisible` + `GetWindowRect` + `GetForegroundWindow`，跳过无标题/工具窗口 | `SetForegroundWindow`（注意前台锁定：先 `AttachThreadInput` 或 `ShowWindow(SW_RESTORE)`；失败返回明确错误） |
| Linux X11 | `_NET_CLIENT_LIST` → `_NET_WM_NAME` / `_NET_ACTIVE_WINDOW` / `_NET_WM_STATE_HIDDEN` | `_NET_ACTIVE_WINDOW` client message |
| Linux Wayland | **不支持**，返回 `unsupported`（合成器不允许） | 同左 |
| macOS | `CGWindowListCopyWindowInfo`（纯 C API，`purego` 可调，需屏幕录制权限）| `NSRunningApplication activate` 是 ObjC —— **发布版 `CGO_ENABLED=0` 编译不出来**。改为 `purego` 调 `objc_msgSend`（`NSRunningApplication` 的 `runningApplicationsWithBundleIdentifier:` / `activateWithOptions:`），或用 `osascript -e 'tell application ... to activate'` 兜底；两者都不引入 cgo。做不成则 macOS 只提供 `list_windows`，`focus_window` 返回 `unsupported`。 |

新增 MCP 工具 `list_windows`、`focus_window`，三处都要改（原稿只写了一处）：

1. `internal/proto/handshake.go` 的 `toolCapabilities` 加 `"list_windows"`、`"focus_window"`；
2. `internal/mcp/schema.go` 的 `AllSchemas()` 加两条 schema（§2 的 `annotations` 一并给上：都标 `readOnlyHint` —— 聚焦不改变被控端数据）；
3. `internal/client/share.go` 的 `ensureDaemon`（`share.go:1968` 起的 `reg.Register(...)` 列表）里注册工具实现，**并沿用 `s.enableDesktop` 门控**（这两个工具属于远程桌面能力，不能绕过 `--enable-desktop`）。

工具实现放在 `internal/agent/tools/desktop_windows.go` / `desktop_linux.go` / `desktop_darwin.go` 各自的新文件里。

**与 §2 的关系**：`focus_window` 虽然 `readOnlyHint=true`（不改数据），但仍会改变用户的屏幕状态，描述里要写清"会把窗口切到前台"。

### 兼容性

纯新增工具。旧 help 不调用即可。`focus_window` 的 ID 是平台内部值，只保证"同一会话内由 `list_windows` 返回的 ID 可被 `focus_window` 使用"，不承诺跨重启稳定。

### 验收

- 每个平台手动验证：枚举出若干窗口、标题正确、聚焦切换生效。
- 单元测试覆盖 ID 编解码（纯函数部分）。

**工作量**：中（Windows 半天量级；X11 半天；macOS 需要真机）。

### 实现结果（G11）

- **接口**：`DesktopOps` 新增两个可选字段 `ListWindows func() ([]WindowInfo, error)` / `FocusWindow func(id string) error`（与 `Cursor` 同模式，未实现的平台留空），未另立接口。共享工具 `ListWindowsTool` / `FocusWindowTool` 在 `desktop_window.go`（跨平台），`WindowInfo`、ID 编解码（十进制）也在此。
- **Windows**（`desktop_window_windows.go`）：`EnumWindows` + `GetWindowTextW` + `IsWindowVisible` + `GetWindowRect` + `GetWindowLongW(GWL_EXSTYLE)` 排除 `WS_EX_TOOLWINDOW`，跳过无标题窗口。枚举回调只创建一次（`syscall.NewCallback` 不释放，复用避免触顶约 2000 上限），用 channel 串行化重入。聚焦 `SetForegroundWindow`，先 `ShowWindow(SW_RESTORE)`，被前台锁定拒绝时临时 `AttachThreadInput` 到当前前台线程再试。
- **Linux X11**（`desktop_linux_window.go`）：EWMH 标准——`_NET_CLIENT_LIST` 枚举、`_NET_WM_NAME`（回退 `WM_NAME`）、`_NET_WM_STATE_HIDDEN` 判最小化、`_NET_ACTIVE_WINDOW` 判前台；聚焦向根窗口发 `_NET_ACTIVE_WINDOW` ClientMessage。属性解析校验 `Format`（32 位列表用 `xgb.Get32`，8 位文本走独立路径）。
- **Wayland / macOS / 其它平台**：不实现，`ListWindows`/`FocusWindow` 返回 `window_unsupported`（Wayland 无 X 连接看不到别家窗口；macOS 需真机 + purego，本期不做）。
- **门控**：工具在 `share.go` 始终注册，但沿用 `s.enableDesktop`（`--enable-desktop`），不能绕过。
- **能力位**：`list_windows` / `focus_window` 计入静态 `toolCapabilities`（share 端据此通告；与 `screen_capture` 一样"平台未实现时调用返回 unsupported"，通告的是工具名而非平台保证）。
- **注解**：两者 `readOnlyHint=true`；`focus_window` 另加回执尾注（ok 只代表请求被接受，不代表真到前台）。

**验收（已达成）**：Windows 真机枚举到 4 个窗口、标题正确（`TestWindowsRealListWindows`）；反复枚举 3000 次无回调泄漏（`TestWindowsListWindowsManyCallsNoCallbackLeak`）；单测覆盖 ID 编解码、禁用/不支持/报错三条路径、空列表序列化为 `[]`。X11 与 macOS 仅经交叉编译验证（本机无 X11/macOS 真机），聚焦切前台留待真机回归。

---

## 5. 按键卡住兜底（最高优先级）

### 现状（已核实，证据见 `agent-05-key-release.md`）

- `heldInputs`（`desktop.go:446-500`）只跟踪**本批次**，批次成功就丢弃 —— 这是有意为之（支持跨批次 key_down/key_up）。
- **完全没有会话结束清理**：`Daemon` 无 cleanup 字段，`RunLoop` 退出直接 return；share 侧 `ensureDaemon` 里 `go d.RunLoop(context.Background())`（`share.go:2006`）用 Background → 会话断开 daemon 根本不退出。
- 无输入心跳 / 按键重同步。
- 三个平台里只有 macOS 有进程级状态 `macInput{mu, pressed, mods}`（`desktop_darwin.go:346-354`），且**从不清零** → 下一个会话继承上一个会话的修饰键状态。
- `click`/`dblclick` 内部成对 down+up（`desktop.go:569-587`），但 `note()` 不认这两种类型 → down 成功、up 失败时不会补抬。

最坏情形：用户按住 Ctrl，协助端浏览器崩溃 / 网络断 → 远端 Ctrl 一直按着，用户本地键盘行为全乱（Ctrl+点击、Ctrl+滚轮缩放等），且没有任何自动恢复。

### 设计

#### 5.1 进程级"已按下"跟踪器（P0）

在 `internal/agent/tools` 加一个包级跟踪器（与 `inputSem`、`inputWakeCh` 同风格），由 `InputTool.apply` 在**注入成功后**更新：

- `key_down` 成功 → 记入集合；`key_up` 成功 → 移出。
- `down` 成功 → 记入；`up` 成功 → 移出。
- `click`/`dblclick`：`apply`（`desktop.go:569-587`）内部是"move → down → up"连续两次 `o.Mouse`，down 成功、up 失败会直接 `return err`，外层拿不到中间状态。所以登记点必须放进 `apply` **内部**、紧贴每次 `o.Mouse` 调用：down 返回 nil 后立即登记，up 返回 nil 后立即移除；dblclick 循环里每一轮都做。（这一条是评审指出的：写在 `apply` 外层无效。）
- 失败/取消时原本的 `held.release()` 保留，作为第一层。

新增导出函数：

```go
// ReleaseAllInputs 抬起所有仍被按住的键与鼠标键（尽力而为，逐个忽略错误）。
// 在会话结束、进程退出前调用。
func ReleaseAllInputs() (released int)
```

实现走与正常注入相同的串行化通道（`inputSem`），避免与正在注入的 goroutine 竞争；对 macOS 额外清零 `macIn.pressed/mods`。

#### 5.2 会话结束挂点（P0）

挂点选在 `internal/client/share.go` 的 `waitAndHandleTunnel`（`share.go:1137`）里，因为那里是**唯一**准确知道"本轮协助结束"的地方。

精确的落点（Go 的 defer 是 LIFO，**后注册的先执行**；实际代码注册顺序与执行顺序相反，别写反）：

```
defer A: if busyMarked { s.releaseSessionBusy() }            // 先注册 → 后执行
defer B: 抬键 + 决定 P2P 去留                                 // 后注册 → 先执行
```

也就是说：**B 先跑，A 后跑**。B 里 `holdP2PForResume` 返回 false 时已经调了 `endP2PSession()`，它会把 `p2pAwaitingResume` 清掉；所以 A 里再问 `p2pHeldForResume()` 恒为 false，**不能**在 A 里判断。

另一个坑：`holdP2PForResume` **有副作用**（内部置 `p2pAwaitingResume = true`，`share.go:263`），它不是查询函数。把"要不要抬键"写成再调用一次它，会重复置位。

正确做法：新增一个**只读**判据 `s.p2pResumableNow(err)`（照 `p2pResumableLocked` + `errRelayServer` 判断，不写任何状态），在 B 里先取结果、再用同一个结果做两件事：

正确写法：

```go
defer func() {
    if busyMarked {
        tools.ReleaseAllInputs() // ① 抬键（不以"隧道保不保留"为条件）
    }
    if s.p2pResumableNow(err) { // 只读，不置 p2pAwaitingResume
        s.holdP2PForResume(err) // 保留续连（这里才置位；内部持锁复核一次判据）
        s.startResumeInputWatchdog()
        return
    }
    s.endP2PSession()
}()
```

`busyMarked` 只在协助端真的接入过时为 true（纯 SSH 轮次不触发）；没碰过桌面时 `ReleaseAllInputs()` 是空操作。

**P2P 保留期也必须抬键**（评审指出的真实漏洞）：`holdP2PForResume` 为真只说明"隧道还能续连"，不说明"协助端还在"。协助端浏览器崩溃时，relay 侧的断开会进到这里、隧道还通着，按旧写法键就一直按着 —— 恰好是本项要修的场景。所以抬键**不**以"是否保留"为条件。

保留期内另一道兜底是 `startResumeInputWatchdog()`：每 2s 采样一次，账本非空且距最近一次成功注入已超过 30s 时抬一次（抬完账本即空，后续 tick 是空操作）。去重用"看门狗在跑"显式标志而非 epoch——同一轮里"保留 → 续连成功 → 再次闪断保留"epoch 不变，按 epoch 去重会让第二次保留起不来看门狗；goroutine 退出时 `clearResumeInputWatchdog(epoch)` 校验 epoch 再清，`endP2PSession`/`beginP2PSession` 换代时主动清零。

再加一层兜底，覆盖"用户直接杀掉 share"的场景。核实结论与限制：

- share 侧**没有** `signal.Notify`（只有 relay 有）；Ctrl+C 在 Windows 上是 `CTRL_C_EVENT`，Go 运行时只对 SIGINT/SIGTERM 做默认处置。
- **Windows SCM 停服务是 `TerminateProcess`**（`cmd/remote/service_windows.go` 的服务控制处理），`defer` 和信号都不会跑，**无法拦截**。
- `share.Run()`（`internal/client/share.go` 的 `Run`）是无限循环，没有可取消的 ctx，收到信号也"返回不出去"。

最终实现（比"给 Run 加 ctx"更小，不需要改 `share.Run` 的形态）：信号处理器自己完成"抬键 + 以原信号默认语义退出"，不依赖 `Run` 返回。落在 `cmd/remote/input_release.go`、`input_release_unix.go`、`input_release_windows.go`：

1. `installExitInputRelease()` 在 `runShare` 里、`share.Run()` 之前装配：一个 goroutine 等信号 → `signal.Stop` → `tools.ReleaseAllInputs()` → 重投默认处置；
2. Unix 接 `SIGINT` / `SIGTERM` / `SIGHUP`（关终端窗口是 SIGHUP）；重投用 `syscall.Kill(os.Getpid(), sig)`，退出码仍为信号编号，systemd 判断不受影响；
3. Windows 只接 `SIGINT` 与 `SIGTERM`：Go 运行时已把 `CTRL_C_EVENT`/`CTRL_BREAK_EVENT` 映射为 SIGINT、`CTRL_CLOSE_EVENT`/`CTRL_LOGOFF`/`CTRL_SHUTDOWN` 映射为 SIGTERM（`runtime/os_windows.go` 的 `ctrlHandler`），**不需要**自己挂 `SetConsoleCtrlHandler`；运行时在 SIGTERM 后阻塞等待，正好留出走的约 5s 窗口。Windows 无"重投信号"，以 130 退出；
4. `selfUpdateExit`（`selfupdate.go`）在 `os.Exit(0)` 前先调 `releaseInputsOnExit()` —— 另一条绕过 defer 的退出路径；
5. **明确写进文档与发布说明**：服务强停、`taskkill /F`、断电这类无法拦截，只能靠"下次会话开始前清零残留状态"（§5.1）兜底。

另有一处实现差异：`p2pResumableNow` 的返回值**不**先于抬键求出，抬键只看 `busyMarked`，与"隧道保不保留"无关（协助端浏览器崩溃时隧道往往仍通着，正是要治的场景）；`busyMarked` 为 false 的纯 SSH 轮次不去抢注入锁。看门狗的判据是"账本非空且 30s 无成功注入"，而非"无工具调用到达"——`ReleaseAllInputs` 抬完账本即空，后续 tick 自然是空操作。

#### 5.3 按住心跳（已拍板：保持现状，不做）

> 用户已定此项不实施。原设计（能力位 `held_sync` + 前端每 5s 上报按住状态 + share 侧 15s 超时强制抬起）保留于此供参考。
>
> 若将来要做，必须注意：`validateEvent`（`desktop.go:502-531`）对未知 `Type` 返回 `unknown event type`，整批 `input` 调用会失败，所以**必须**用能力位控制发送端，不能让新 help 向旧 share 发未知事件类型。

### 兼容性

5.1/5.2 纯本地行为，无协议变更，旧端无感知。5.3 有协议增量。

### 验收

- 单测：跟踪器在 key_down/click 失败时不残留、`ReleaseAllInputs` 逐个调用后端（用 fake `DesktopOps` 断言调用序列）。
- 真机：Windows 远端按住 Ctrl → 本地强杀 share 进程 → 远端 Ctrl 立即抬起。
- 真机：Linux（X11 / uinput）同样验证。
- 回归：正常跨批次按住 Shift 再松开仍工作（不能被 5.1 误抬）。

**工作量**：5.1+5.2 小；5.3 中。

---

## 6. 抓屏光标

### 现状（已核实，见 `agent-06-cursor.md`）

- **Windows**：DXGI 与 GDI 都不含光标。但 DXGI 的 `frameInfo`（`desktop_dxgi_windows.go:117-125`）**已经收到** `ptrX/ptrY/ptrVisible/shapeSize`，只是没读。纯光标移动（`lastPresent==0`）被当作"无变化"直接丢弃。
- **macOS**：默认发布版（`CGO_ENABLED=0`，`release.yml:32`）走 `CGDisplayCreateImage`，不含光标；cgo 构建的 SCK 路径有 `showsCursor=YES`。用户已表示 mac 优化留待以后。
- **Linux**：X11 用 XFixes 把光标**烧进像素**（`desktop_linux_cursor.go`），Wayland 用 `overlay_cursor=true`，已可见。
- 前端只 `drawImage`，无任何光标绘制；canvas CSS 是 `cursor:default`。

### 关键约束（实测）

前端 `deskParseBinaryFrame` 遇到坏魔数 **直接终止整条流**（`assets.go:2193` 魔数校验、`assets.go:2194` 版本校验同理）。所以**不能**直接往流里塞新魔数帧 —— 新 agent + 旧 help 客户端会黑屏。

### 设计

**采用"能力协商 + 独立光标帧"**，不用帧头塞字段（放不下坐标+热点+形状）：

1. **能力位**：`internal/proto/handshake.go` 新增 `CapDeskCursor = "desk_cursor"`。`proto.Session` 增加 `DeskCursor bool`，share 侧用 `HasCapability(hello.Capabilities, CapDeskCursor)` 填充。
   - **它不能放进静态 `toolCapabilities` 表**（复审阻断 B1）：消费 `RATC` 的是页面脚本，页面归 GUI/webui 进程所有，而 help 的 cli 只是 GUI 拉起的子进程，两者独立构建、可独立替换。cli 无条件通告会让「新 cli + 旧页面」错配时新 cli 替旧页面表态，share 发出旧页面不认识的 `RATC`、旧页面 `deskParseBinaryFrame` 见到未知魔数直接终止整条流（黑屏）。
   - 正确做法：只有**持有页面的进程**能声明该能力。GUI 拉起 help 时经环境变量 `REMOTE_FRONTEND_CAPS=desk_cursor` 传入（`Config.FrontendCapabilities` → `HelpMode.frontendCaps` → `proto.NewHello(minProto, caps...)`），cli 仅在收到声明时才用 `ToolCapabilitiesWith` 把它并入 hello。命令行 help / 未声明时一字不变。**用环境变量而非命令行旗标**：`flag.ExitOnError` 遇到旧 cli 不认识的旗标会直接 `os.Exit(2)`，于是「新 GUI + 旧 cli」（自升级只换 cli，二者可独立替换）一旦带新旗标就每次启动即退出、连接整体不可用；环境变量旧 cli 读不到按空处理，行为与改造前一致。
   - `toolCapabilities` 的字面量断言（§14）要**确保不含** `desk_cursor`，并另加一条「显式声明后才出现」的用例。
2. **能力传到工具层**：现在 `d.reg.Dispatch(ctx, &req, sink)`（`agent.go:429`）只传 ctx，工具拿不到 `Session`。新增 `proto.SessionContext(ctx)` / `proto.WithSession(ctx, sess)`，在 `handleReq` 里把当前会话放进 ctx，推流工具据此决定发不发 `RATC`。用 ctx 而不是包级变量，是因为推流是长调用、绑定在本会话的 ctx 上，多会话交错时天然不串。
3. **帧格式**：新魔数 `RATC`，复用现有 `[4B 大端长度][body]` 外框与同一 chunked HTTP 流：

   ```
   偏移 0-3   "RATC"
   4         版本(1)
   5         flags（bit0=可见；bit1=含形状，v1 不允许置位，解码端见到即拒）
   6-7       保留
   8-11      display（u32，显示器序号，与画面帧的 Displays 口径一致）
   12-13     seq（u16，单调递增，前端丢弃非单调帧）
   14-17     x（i32，**该显示器本地物理像素**，原点=该屏左上角）
   18-21     y（i32）
   22-23     热点 x（i16，P2 用）
   24-25     热点 y（i16，P2 用）
   26-27     该显示器物理宽（u16）
   28-29     该显示器物理高（u16）
   ```

   v1 整帧恒 30 字节、**不带形状**。形状留给 v2：真要做时升版本号并重排帧头，不复用 v1 的保留字段（同一版本号两套格式 = 解码端必然错配）。v1 解码器遇到置了 bit1 的帧直接拒绝。

   后端**只在 help 通告了 `desk_cursor` 能力时**发送该帧；否则完全不发，旧客户端行为不变。

   **三个必须遵守的约束**（均为评审指出）：
   - **坐标用显示器本地坐标，不用虚拟桌面坐标**。前端 canvas 只对应所选显示器（`assets.go:2511`，尺寸来自帧头的 `CanvasW/H`），用虚拟桌面坐标在副屏或原点非 0 时会整体偏移。帧里带 `display` 让前端把光标画到正确的 canvas 上。
   - **坐标要按 画布/物理 比例换算**（复审阻断 B2）。`x` 是物理像素，画布却可能被缩放（`max_width` / 自动降档 / 窗口非全屏时都小于物理宽）。前端必须用 `x*画布宽/物理宽` 映射，否则窗口比屏幕小时指针恒被夹到右下角。物理宽高由光标帧自带（26-29 字节）——光标帧可能先于首个画面帧到达，那时前端还拿不到帧头的 `screen_width/height`。
   - **光标帧不能参与多 lane 轮转**。`agent.go:576-589` 对 desktop 流做 lane 0/1 交替，两条 lane 到达顺序任意，旧光标帧可能晚于新帧到达，指针会回跳。做法：前端用 `seq` 丢弃非单调帧（u16 回绕/重开流按"远小=新纪元"收下）。
4. **GUI 重排层**：`desktop_stream_order.go` 对 `RATC` **显式识别并原样透传**（`push` 首行 `isCursorFrame` 直接返回，不进入按 Seq 重排）。不能依赖旧的隐式路径（`frameSeqOf` 因长度/魔数不符对 30 字节 RATC 返回 false → 放行）——那是「解析失败兜底」，日后有人改动帧头长度或 `frameSeqOf` 判据，光标帧就会悄悄走进重排逻辑被打乱。光标帧与 `RATF` 是两套序号、互不依赖，透传无需等缺口、不受迟到/重复判定影响。

   > 复审阻断 H1：旧实现虽因隐式兜底而事实上正确，但门是「意外打开」的。显式化后语义清晰、有测试锁定（`TestReorderPassesCursorThroughVerbatim`）。
5. **前端**：`deskRunBinaryStream` 里在 `deskParseBinaryFrame` 之前先判魔数；`RATC` 走独立分支 → 校验 `display` 与当前 canvas 一致后存 `desk.cursor`；`drawImage` 之后按 `CanvasW/ScreenW`（物理像素）与 CSS 缩放映射，用 `ctx.drawImage`（形状）或 `ctx.fill`（无形状时画简单箭头）叠画。
   - 光标帧**不走画面帧"最新覆盖"的 mailbox 槽**，而是单独的游标槽（`desktopLatestMailbox.putCursor`）：画面帧/心跳走 `put` 只覆盖画面槽，不会顶掉光标；光标槽自身"最新覆盖"（旧位置被新位置覆盖无害），也不会反过来顶掉待发画面帧（保 P 帧参考链）。
6. **后端实现分期**：
   - **P1（Windows 坐标）**：读已到手的 `fi.ptrX/ptrY/ptrVisible`，纯光标移动时也要发一帧 `RATC`（否则光标不动画面就不动，前端光标就卡住）。成本最低，收益最大。
   - **P2（Windows 形状）**：补 `IDXGIOutputDuplication::GetFramePointerShape`（vtable 11，只在 `AcquireNextFrame` 后、`ReleaseFrame` 前有效，大小在 `shapeSize`），按形状哈希缓存、变化时再发。
   - **macOS / Linux**：不改。Linux 已烧进像素（要避免重复绘制 → 只发坐标不发形状，或干脆不发；建议 Linux **不发**，保持现状）。macOS 待用户后续处理。

**注意**：光标帧不应参与 `seqGap` 统计（画面帧与光标帧 seq 独立）。

### 实现结果（P1）

- 能力位 `CapDeskCursor`（`proto/handshake.go`，**不进静态表**）、`Session.DeskCursor`、`proto.WithSession`/`SessionContext`（`proto/session_context.go`）。通告方：GUI 经 `helpSpawnEnv` 设环境变量 `REMOTE_FRONTEND_CAPS=desk_cursor` → `Config.FrontendCapabilities` → `HelpMode.frontendCaps` → `proto.NewHello(minProto, caps...)` → `ToolCapabilitiesWith`。share 在 `buildHelloAck` 读 `hello.Capabilities` 填 `DeskCursor`——**这是唯一有效的门控点**；help 侧 `sessionFromAck` 也填同名位，但 help 不跑 desktop_stream，本侧无人读取（只为两端字段语义对称、便于排障，已在代码注释写明）。
- 帧编解码在 `tools/desktop_cursor.go`（纯函数，`EncodeDesktopCursorFrame` / `DecodeDesktopCursorFrame` / `IsDesktopCursorFrame`），v1 整帧 30 字节、不带形状，带物理宽高。
- 采样：`desktop_dxgi_windows.go` 的 `noteCursor` 在 `AcquireNextFrame` 后（含 `lastPresent==0` 的纯光标移动分支）记录 `ptrX/ptrY/ptrVisible`；`dxgiCursorSample` 返回采样连同该显示器物理尺寸，供 `DesktopOps.Cursor` 读取。
- 发送：`desktop_stream.go` 的 `maybeCursor` 在**静止分支与每个画面帧之后**各调一次，只在坐标/可见性/尺寸变化时投递；用 `mb.putCursor` 走独立游标槽，不被画面帧顶掉、也不顶掉画面帧。`cursorSeq` 在整次 `Run` 内单调递增，不每轮重置。
- 前端：`deskIsCursorFrame` 分流 → `deskTakeCursor`（`seq` 单调，带 u16 回绕/新纪元处理；记下显示器物理尺寸 `cursorSw/Sh`）→ `deskDrawCursor`（物理坐标乘 `画布宽/物理宽` 换算，两条绘制路径之后叠画箭头，`visible=false` 或 `display` 与所选显示器不符时不画）。每轮流开始（`deskRunBinaryStream` 循环头）清空 `desk.curSeq/desk.cursor/desk.cursorSw/desk.cursorSh`——否则新流从小 seq 起算会被旧游标全当陈旧帧丢弃，指针冻结；`cursorSw/Sh` 也必须清，免得上一轮流来自不同分辨率显示器时，本轮光标帧未带物理尺寸（`cw==0`）会拿旧流的物理宽做换算（复审应修 S2）。

### 实现结果（P2 光标形状）

- 帧格式升 **v2**（不复用 v1 保留字节，按 §6 第三约束「同版本号两套格式必错配」）：34 字节头 + shapeLen 字节 RGBA 位图（行优先、无行内填充，与浏览器 `ImageData` 内存布局一致）。布局：`0-3 RATC / 4 版本(2) / 5 flags(bit0 可见,bit1 含形状,bit2 彩色) / 6 形状宽(u8) / 7 形状高(u8) / 8-11 display / 12-13 seq / 14-17 x / 18-21 y / 22-23 热点x / 24-25 热点y / 26-27 屏宽 / 28-29 屏高 / 30-33 shapeLen / 34.. RGBA`。v1 解码路径原样保留，解码器按 `pkt[4]` 分发。
- 采集：`desktop_dxgi_windows.go` 的 `noteShape` 在 `AcquireNextFrame` 后、`ReleaseFrame` 前调 `IDXGIOutputDuplication::GetFramePointerShape`（vtable[11]，参数顺序 `(size, buffer, info)`），把彩色（BGRA）或单色（1bpp XOR+AND 双位图）统一转 RGBA；按原始缓冲哈希去重，形状没变就复用缓存。`shapeSize` 为 0/超 `desktopCursorMaxShapeBytes`(64KiB) 时跳过，绝不影响坐标。
- 采样接口：`DesktopOps` 新增可选字段 `CursorShape func(display int) (CursorShapeInfo, bool)`；`desktop_windows.go` 接 `dxgiCursorShape`。返回时复制形状像素，避免锁外读取被下次采样改写。
- 发送：`desktop_stream.go` 的 `maybeCursor` 有形状发 v2、无形状发 v1；去重键含「坐标/可见性/尺寸/形状哈希」，形状变化即使坐标没动也重发（否则拖窗口边缘换形状前端看不到）。游标槽语义不变。
- 前端：`deskTakeCursor` 解析 v2 形状段（长宽 0、长度≠w*h*4、超上限、越界都只丢形状保留坐标）；`deskDrawCursor` 有形状时用 `ImageData`+离屏 canvas `drawImage`，左上角 = 指针位置 − 热点×缩放，按 `画布/物理` 比缩放；无形状/异常退回默认箭头。
- 兼容：**旧前端**（`deskTakeCursor` 有 `u8[4]!==1 → return`）遇 v2 帧直接丢弃，不崩不污染画面流；新前端 + 旧 agent 收 v1，照常画默认箭头。二者都不改既有行为。

### 兼容性

- 新 agent + 旧 help：旧 help 不通告能力 → agent 不发 → 完全不变（**关键安全点**）。
- 新 help + 旧 agent：旧 agent 不发 → 前端 `desk.cursor` 为空 → 不画（canvas 保持 `cursor:default`，"指针不可见"现状不变，但也不恶化）。
- **新 GUI + 旧 cli**（自升级只替换 cli、GUI 资源不随之更新，二者可各自更新）：页面能力必须经**环境变量** `REMOTE_FRONTEND_CAPS` 传递，不能用命令行旗标——`flag.ExitOnError` 遇到旧 cli 不认识的旗标会 `os.Exit(2)`，导致每次连接子进程即退出、连接功能整体不可用（比黑屏更严重，复审阻断 H2）。环境变量旧 cli 读不到就按空处理，行为与改造前一致。

### 验收

- `internal/proto`：`toolCapabilities` 字面量断言**不含** `desk_cursor`，并覆盖 `ToolCapabilitiesWith` 显式追加后才出现（§14）。
- `internal/client`：`buildHelloAck` 仅在 hello 通告 `desk_cursor` 时开 `Session.DeskCursor`；`HelpMode` 的 `frontendCaps` 经 `Config.FrontendCapabilities` 生效。
- `internal/gui`：`helpSpawnEnv` 必设 `REMOTE_FRONTEND_CAPS=desk_cursor`（走环境变量，不经命令行旗标）；命令行参数里**不得**出现能力旗标（旧 cli 会 ExitOnError）；`NewMCPClientEnv` 把该变量落到子进程 `cmd.Env`，真子进程环境里可见（`TestFrontendCapsEnvReachesChild`）。
- `internal/gui` 重排：`TestReorderPassesCursorThroughVerbatim` 锁定 `RATC` 帧无条件逐字节透传、不扰动画面帧重排（复审阻断 H1）。
- 前端：模拟器/单测覆盖 `RATC` 解析边界（长度、越界），**坐标缩放**（物理坐标 > 画布宽时按比例缩进），**跨流 seq 复位**，后台标签页看门狗顺延。
- 真机：Windows 远端只移动鼠标不动画面 → 本地指针跟随；拖动窗口时指针形状变化。
- **坐标回归**：让被控端主屏不在原点（或抓第二块屏），确认指针位置不偏移。
- **多 lane 回归**：开启双 lane 后快速移动鼠标，确认指针不回跳。

**工作量**：坐标 P1 小；形状 P2 中。

---

## 7. 按需关键帧 / 解码器快速恢复

### 现状（已核实，见 `agent-07-keyframe.md`）

- **`forceIDR` 是空参数**：`ffmpegVideoEncoder.Encode(rgba, _ bool)`（`video_encoder_ffmpeg.go:776`）直接丢弃。
- 实际 IDR 来源只有两个：编码器启动/`Reconfigure` 重启、GOP 周期 `-g fps*2`（30fps → 2s）。
- 前端一旦解码报错：`badCodecs.add(cName)` + `closeVdec()` + `onChange()` → **重开整条流**，且该 codec 本会话永久禁用（`badCodecs` 声明在 `deskRunBinaryStream` 开头，错误回调与 `onChange` 也在同一函数内）。
- 列出 4 层改动才能做到真正的"请求 IDR"；且 ffmpeg 是**子进程**（`exec.Command`），stdin 被 rawvideo 占用，**没有运行时强制 IDR 的通道** —— 只能 `Reconfigure` 重启编码器（有 3.5–6s 首帧等待）或调小 GOP。

### 设计（拆成两步，先做便宜的那步）

**Step A（P1，前端，不动协议）**：
把"解码错误 → 换 codec + 重开整条流"改成：

1. `closeVdec()`；
2. 重建 VideoDecoder，在收到 `DESK_FLAG_KEY` 帧之前丢弃所有 delta（沿用 `vdecConfigured` 分支既有的"未配好只吃关键帧"逻辑）；
3. 不重开流、不加入 `badCodecs`；
4. 退避后重建并喂进一个关键帧，另起 4s 看门狗：到点仍没出画才记一次失败（计数→退避→到阈值判废换 codec），**不是**"到点就重开整条流"。

**必须加退避**（评审指出）：同一 codec 反复失败时不能立刻反复重建解码器（会形成"重建→失败→重建"的循环，CPU 与画面都废掉）。做法：记录连续失败次数，按 1s→2s 退避；连续失败 3 次即判定该 codec 在本流不可用，**这时才**加入 `badCodecs` 并走原有"换 codec / 降 JPEG"路径。成功出画即清零计数。

> 退避表最终取 1→2 两档而非最初的 1→2→4→8：GOP 是 2s，看门狗窗口 4s，第 3 次失败已经该换 codec，4s/8s 这两档永远走不到；砍掉后与"2s 内恢复"的验收口径一致。

这一步把"一次解码抖动 = 黑屏数秒 + 本会话禁用 codec"降为"≤2s 内自愈"，同时不会因为持续坏流而死循环。

**Step B（P2，后端，可选）**：
- 把 GOP 从 `fps*2` 调成 `fps`（1s）—— 冷启动与恢复的最差等待减半，代价是码率约 +5~10%（可按需加参数 `--desktop-gop-ms`，默认保持 2s，显式开启才缩短）。
- 真"按需 IDR"需新增 `desktop_keyframe` 工具 + `desktopKeyframeSignal()`（照 `desktopInputSignal` 模式）+ `Reconfigure` 重启。**成本高、收益被 Step A 大部分覆盖**，本方案**列为不做**，除非后续实测 Step A 不够。

> **现状说明**：Step A 没有单独的拍板项（§17 只列了 5 项），二期默认实施；Step B 未列入拍板，按"不做"处理。若复评时希望 Step A 也不做，请直接指出。

### 兼容性

Step A 纯前端（随 GUI 发布，与 agent 无版本耦合）。Step B 新增参数默认关闭。

### 验收

- 前端：模拟一次解码错误，确认流不中断、2s 内恢复出画面、codec 未被禁用。
- 真机：弱网下拔插网线，观察恢复时间（目标 <3s，现状 >5s 且可能永久降级到 JPEG）。

**工作量**：Step A 小；Step B 中。

---

## 8. 防休眠（**暂缓，本期不做**）

> 用户 2026-12-10 决定：本节含阻断项（持锁判据），暂不实施。下面内容保留作为背景。

### 现状（已核实）

- 全仓无 `SetThreadExecutionState` / `IOPMAssertion` / inhibit。
- 不适用 `d.OnDesktopUse`：该钩子**每个工具每会话只触发一次**（`agent.go:490-510` 的 `deskSeen`），做不了续期。
- 真正的每次使用挂点已存在：`touchDesktopIdle()`（`desktop_idle.go`）在每次抓屏/注入时被调用，并已有 `time.AfterFunc` 空闲回收机制。

### 设计

**持锁时机（评审后修正）**：不能用"桌面被使用过"做判据。推流循环每一帧都调 `touchDesktopIdle()`（`desktop_stream.go:438` 在 `for` 里），只要协助端把桌面页开着，续期就永不停止，屏幕整夜不睡 —— 这与"5 分钟无使用即释放"直接矛盾。原稿还说"续期点复用 `touchDesktopIdle`"，更是把这个问题写死了。

改为按**本机用户是否真的在操作**判断：

| 判据 | 实现 |
|---|---|
| Windows | `GetLastInputInfo()`（本机键鼠最后一次输入的时刻） |
| macOS | `CGEventSourceSecondsSinceLastEventType` / `IOHIDSystem.HIDIdleTime` |
| Linux | logind 的 `IdleHint`（D-Bus 属性）；无 systemd 时退回 `systemd-inhibit --what=idle` 自带语义 |

规则：

- **持有条件** = 协助会话存活 **且** 本机空闲时间 < 5 分钟；
- 每 30s 采样一次，本机空闲 ≥ 5 分钟 → 释放（这样"协助端只看不操作"时，本机真的没人动，屏幕该灭就灭）；
- 本机一旦有输入 → 立即重新持有；
- 会话结束 → 立即释放（见 §5.2 的 `releaseInputInhibit()`）。

**必须写清楚的定义**（评审要求）：「协助端长时间只看画面、本机无人操作」时**不保持**防休眠。理由是"仅被远程查看"不等于"用户在用这台机器"，而防休眠的目的正是避免用户本地操作时被息屏。这一取舍写进发布说明，避免用户误解。

**平台实现**（零新依赖）：

| 平台 | 方案 |
|---|---|
| Windows | `SetThreadExecutionState(ES_CONTINUOUS\|ES_SYSTEM_REQUIRED\|ES_DISPLAY_REQUIRED)`。它是**线程级**的，必须 `runtime.LockOSThread()` 并让该线程常驻（一个专用 goroutine 里 `select{}` 住）；释放时在该线程上调 `SetThreadExecutionState(ES_CONTINUOUS)`。**别在别的线程调**——清的是那个线程的状态。 |
| macOS | 两条断言都要：`kIOPMAssertionTypePreventUserIdleSystemSleep`（防系统睡眠）+ `kIOPMAssertionTypeNoDisplaySleep`（防熄屏）。用已有 `purego` 动态调用 IOKit，`IOPMAssertionRelease` 释放。只持前者，屏幕仍会按节能设置熄灭。 |
| Linux | 起 `systemd-inhibit --what=idle:sleep --mode=block --who=<程序名> sleep infinity` 子进程。**必须设 `SysProcAttr.Pdeathsig = SIGKILL`**：否则 share 崩溃/被杀后 `sleep infinity` 被 init 收养，唤醒锁永久残留（评审指出的孤儿问题）。无 systemd 时打日志跳过。**不引入 godbus 依赖**。 |

**开关（已拍板）**：**默认开启**，提供 `--no-sleep-inhibit` 关闭。这是本方案唯一"默认改变行为"的地方，用户已确认。

注意与红线 3（默认不降级）的关系：持锁条件是"协助会话存活 + 本机 5 分钟内有输入"，本机没人操作就释放，所以不是"整夜不睡"。参数加在 share 侧；服务模式（systemd unit / SCM）也要带上，否则升级后行为不一致 —— 执行计划里要检查服务模板的默认参数表。

**服务模式的额外问题**：Windows 服务把 share 拉在用户会话里（`service_windows.go:912` 的 `winsta0\default`），`GetLastInputInfo` 在该会话内有效；但如果 share 跑在 session 0 或没有交互桌面，该 API 返回值不可信 —— 这种情况下直接**不持锁**并打一条日志，比持一个永不释放的锁安全。

### 兼容性

纯本地，无协议变更。

### 验收

- Windows：设 1 分钟息屏，**本机持续操作**时确认屏幕不灭；本机停手 5 分钟后确认恢复自动息屏（这一条是评审要求的反例验证，必须做）。
- Windows：协助端只看画面、本机无人操作 → 5 分钟后允许息屏。
- Linux：`systemd-inhibit --list` 能看到条目，结束时消失；**强杀 share 后条目必须消失**（验证 `Pdeathsig`）。
- macOS：`pmset -g assertions` 能看到两条断言，释放后消失。

**工作量**：中（三平台各半天）。

---

## 9. ~~MCP 观察/控制分离~~（用户已定：保持现状，不做）

## 10. 隐私屏（**暂缓，本期不做**）

> 用户 2026-12-10 决定：本节含两条阻断（fail-open 双向监控、WDA 跨进程复核），暂不实施。下面内容保留作为背景。

### 现状（已核实）

- 全仓无遮罩实现；也没有任何窗口创建代码（grep `CreateWindowExW` / `RegisterClassExW` / AppKit 均无结果）。
- 只有锁屏（`LockWorkStation` / macOS Ctrl+Cmd+Q / Linux 不支持）。
- GUI 是浏览器界面（`cmd/gui/main.go` 起 HTTP server + 开浏览器），**没有一个长期存在的原生窗口进程**可以借来当遮挡层。

### 拍板结论

形态：**仅遮挡，不阻断本地输入**。硬要求（用户原话）：**没有焦点、鼠标穿透、不可被截图捕获、仅物理屏可见**。

平台：**Windows + macOS**；Linux 不做（Wayland 无通用方案，X11 需要自绘 override-redirect，收益低）。

隐私屏涉及的关键 API 均已核实例，下面逐项说明做法。

### 关键结论 1：Windows 可以做，遮挡层用独立进程

`WDA_EXCLUDEFROMCAPTURE`（值 `0x11`）是**窗口级**属性，作用于窗口本身，不要求"必须在独立进程里创建"——share 自己创建的窗口同样可以用。

用独立进程的真实理由有三条（评审纠正了原稿的推理）：

1. share 是控制台程序，**没有消息循环**，而遮挡窗口需要持续泵消息（响应 `WM_DISPLAYCHANGE`、热键、重绘）；
2. 遮挡窗口的窗口线程一旦卡死，会把 share 的工具通道一起拖住；分开后 share 还能继续服务；
3. fail-open 更容易做对：子进程可以独立判断父进程是否还活着。

遮挡层采用独立进程实现（主模块 + 守护模块）。

推荐形态（Windows）：

- 新进程 `remote privacy-cover`（同一二进制的新子命令，`--display N`、父进程 PID）：创建一个覆盖该显示器全屏的窗口：
  - 样式：`WS_POPUP` + `WS_EX_TOPMOST | WS_EX_NOACTIVATE | WS_EX_TOOLWINDOW | WS_EX_LAYERED | WS_EX_TRANSPARENT`
    - `WS_EX_TRANSPARENT` = **鼠标穿透**
    - `WS_EX_NOACTIVATE` = **永不获得焦点**（配合不调用 `SetForegroundWindow`）
    - `WS_EX_TOOLWINDOW` = 不进任务栏/Alt+Tab
    - `WS_EX_LAYERED` + `SetLayeredWindowAttributes(0, 255, LWA_ALPHA)` = 可控制不透明度、整窗黑色
  - **捕获排除**：`SetWindowDisplayAffinity(hwnd, 0x11)`（`WDA_EXCLUDEFROMCAPTURE`），并在**同一进程内**用 `GetWindowDisplayAffinity` 复核；失败即销毁窗口、退出子进程并报错（**不允许"遮了但没排除"这种假安全**）。
  - **从缩略图/任务视图排除**：`DwmSetWindowAttribute(hwnd, DWMWA_EXCLUDED_FROM_PEEK, TRUE)`。
  - **层级**：可选尝试 `CreateWindowInBand` + band `18`（`ZBID_ABOVELOCK_UX`，业界方案 同款），但**该能力需要进程带 UIAccess 且二进制经可信签名**，普通 `remote.exe` 必然失败（评审指出）。因此默认直接走普通 `HWND_TOPMOST`，并在文档/发布说明里明确"**不覆盖 UAC 安全桌面与锁屏界面**"；band 18 只作为"检测到 UIAccess+签名环境"时的增强项，不做承诺。
  - **光标**：遮挡窗口 `WS_EX_TRANSPARENT` 但系统光标仍会显示在其上——这正是"仅物理屏可见"期望的。另有一套光标隐藏/复绘的做法，**我们不做**：那是为了让远端画面里的光标位置正确，我们这一期只做遮挡。
- **存活与双向监控（评审修正的关键设计）**：
  - 父 → 子：share 监控子进程退出，仍在协助则重新拉起；协助结束则杀掉子进程。
  - **子 → 父：子进程必须自己盯着父进程**。否则 `share` 被 `taskkill /F` 或 SCM `TerminateProcess`（`service_windows.go:767`）杀掉时，没有任何一方会解除遮挡，屏幕会一直黑着。实现：父进程创建时建立一个 **Job Object**（`JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE`），子进程加入该 Job；父进程死亡时句柄关闭，Job 自动杀子进程。这是最可靠的方式（不依赖子进程轮询）。再补一层 `OpenProcess` + `WaitForSingleObject` 兜底（Job 在某些受限环境下创建失败时）。
  - 健康判据分三层：① 子进程仍存活；② **子进程自检**写入共享内存的错误码为 0；③ 子进程心跳（`GetTickCount64` 与写入值差 < 1.5s）。只判进程存活会把"窗口线程卡死"当健康。
  - **WDA 复核必须由子进程做**：`GetWindowDisplayAffinity` 只对本进程拥有的窗口返回有效值，父进程查子进程的 HWND **必然失败**（评审指出）。所以：子进程每 2~3s 自检各窗口 `WDA == 0x11`，结果写共享内存；父进程只读共享内存与心跳。发现被改掉 → 子进程销毁并重建窗口（对同一 HWND 重复 `SetWindowDisplayAffinity` 不可靠，重建最稳）。
  - 遮挡创建失败或中途失效时，**必须让本地用户可见**：控制台打印醒目的中文告警（服务模式下写日志），不能静默 fail-open 让用户以为已经被遮住了。
- 多显示器：每块屏一个窗口，显示配置变化（`WM_DISPLAYCHANGE`）时重建。
- **本地解锁热键**：`RegisterHotKey(Ctrl+Alt+Shift+F12)`（业界通行做法），按下即解除遮挡并写日志；这是"遮挡层卡住时用户最后的出口"。父、子进程**各注册一次**并检查返回值（注册在子进程的热键随子进程退出即失效，父进程那份是最后保障）；热键解除后不自动重新布防，避免用户刚解锁又被遮住。

### 关键结论 2：macOS 默认发布版做不了，需要先解决构建形态

核实结果：

- 默认发布用 `CGO_ENABLED=0`（`.github/workflows/release.yml:32,78`），macOS 抓屏走 `CGDisplayCreateImage`（`desktop_darwin.go:311`）——**没有 ScreenCaptureKit，也就没有 `SCContentFilter.excludingWindows`**，无法把遮挡窗口排除出抓屏。
- 即使有 SCK，本仓库的 SCK 路径写死 `initWithDisplay:target excludingWindows:@[]`（`desktop_darwin_sck_darwin.m:229`），也要改。
- 创建遮挡窗口需要 AppKit（`NSPanel` + `ignoresMouseEvents=YES` + `collectionBehavior`），同样需要 cgo。
- macOS 方案正是"NSPanel 遮挡 + SCContentFilter 排除这些 windowNumber"，**前提就是 cgo + SCK**。

所以 macOS 隐私屏有三种走法，需要选一个：

| 方案 | 内容 | 代价 |
|---|---|---|
| **M1** | 给 macOS 发布构建**切到 `CGO_ENABLED=1`**，抓屏统一走 SCK（本仓库 SCK 代码已存在，只是发布没启用），隐私屏用 NSPanel + `excludingWindows` | 必须新增 macOS runner（现状 ubuntu runner 编不了 darwin/cgo）；本仓库 SCK 代码从未在发布版验证过；`CGDisplayCreateImage` 兜底路径要保留（SCK 失败时用，但那时遮挡无法排除，必须**退化成不遮挡**并明说） |
| **M2** | macOS 隐私屏**本期不做**，先只做 Windows | 用户要求的 Mac 延期 |
| **M3** | macOS 用非 SCK 的近似方案（如截图前临时隐藏遮挡窗口 —— 不可行，会闪屏且有时间窗） | 不建议，违背"不可截图捕获" |

调研结论倾向 **M1 需要 macOS 构建机**（GitHub 的 `macos-latest` runner，或自建），这是一条独立的构建改造任务，不是隐私屏本身的代码量问题。**这一条必须在执行计划前先定。**

补充事实：本仓库的 SCK cgo 代码从未在任何发布版跑过（发布版一直 `CGO_ENABLED=0`），所以 M1 实际包含两个风险：构建链路改造 + 一条从未上线过的抓屏路径。建议 M1 上线前先在 Mac 真机完整跑一遍 SCK 抓屏（`REMOTE_DESKTOP_MAC_SCK` 环境变量已有开关，`desktop_darwin_sck_cgo.go:19-23`）。

### 兼容性

纯本地新功能。无协议变更。开关：`--privacy-screen`（默认关闭，显式开启才遮挡；与防休眠不同，遮挡会改变用户本机可用性，**不应该默认开**）。

解除遮挡的四条路径（必须全部实现，缺一条就可能把用户屏幕锁黑）：

1. 协助会话正常结束 → share 主动杀子进程；
2. share 被强杀 → Job Object 随父进程句柄关闭自动杀子进程；
3. 子进程自身异常 → 子进程退出（窗口随之销毁），share 侧健康检查发现后决定重建或报告失败；
4. 本地热键 `Ctrl+Alt+Shift+F12` → 立即解除。

### 验收

- Windows 真机：开启后本机屏幕全黑；协助端看到的仍是正常桌面；本机截图工具（Snipping Tool / `PrintScreen`）截到的是黑块或桌面而非遮挡内容；遮挡窗口不出现在 Alt+Tab、任务栏、任务视图；点击会穿透到下层窗口；**窗口不抢焦点**（打开遮挡前的前台窗口在遮挡后仍是前台）。
- **四条解除路径逐条验证**：会话正常结束 / `taskkill /F` 杀 share / 杀遮挡子进程 / 按热键。
- **子进程自检验证**：手工用 `SetWindowDisplayAffinity(hwnd, 0)` 清掉 WDA，确认 3s 内重建窗口。
- 多显示器：插拔第二块屏，确认新屏被遮、拔掉的屏窗口被清理、无残留黑块。
- macOS：按选定方案验证（M2 则跳过）。

**工作量**：Windows 中（独立进程 + 窗口 + Job Object + 双向监控 + 热键 + 多屏，约 3~4 天，比原估多一天是评审指出的 fail-open 与自检工作量）；macOS 若走 M1，额外一条构建改造任务（1~2 天 + 需要构建机验证）。

---

## 11. relay 限流维度

### 现状（已核实，见 `agent-11-13-relay.md`）

- 失败计数维度 = **单连接**（`client.joinFailures`，达 `MaxJoinFailures=5` 断连）；持久封禁只有 IP 与设备两种键。
- 只有 `code_invalid`/`code_expired`/`not_found` 计入封禁评分。
- **按 IP 限流的 key 是原始 host，未做 IPv6 /64 聚合** → IPv6 轮换地址可绕过 Join/Create/Heartbeat 限流（只有 blocklist 走了 /64）。
- 无热加载，改限制必须重启 relay。

### 关键结论：不要新增"按协助码指纹"的桶

调研时我曾设想给 relay 加一个"目标码维度"的失败桶。核对后确认**不可行**：输入错误码时 relay 根本不知道它对应哪个真实 share（那个码不存在），按"本次尝试的码"分桶只能防"重复猜同一个错码"，防不了"每次换一个码"的扫描。要防扫描，真正有效的是**来源维度**（已有 IP/设备计数）+ **全局错误率熔断**，而不是按目标分桶。

### 设计（只做两件小事）

**11a（P0）IPv6 限流 key 聚合到 /64**：把限流键从原始 host 换成 `blocklist.KeyOf(host)`（`blocklist/ip.go:86`，做 `Unmap` + 特殊前缀处理 + IPv6 /64 归并；`NormalizeKey` 是同文件的管理端输入解析，**不要用于限流键**——它带 CIDR 语义且会拒绝某些输入）。解析失败时**回退原始 host**，不能因此放行或拒绝。

覆盖范围要全（评审指出原稿漏了两处）：`joinLimiterPerIP`、`createLimiter`、`heartbeatLimiter`、**连接槽 `connPerIP`**（`acquireConnSlotWithReason` / `releaseConnSlot`）、**并发会话上限 `MaxActiveSessionsPerIP`**（`handleRegister` 传给 `createPendingSession*` 的 shareIP）。漏掉后两者，IPv6 轮换地址仍可绕过连接数与并发会话上限。

实现上统一由 `Server.limitKey(host)` 求键：默认原样返回；开启 `AggregateIPv6Limits`（命令行 `--aggregate-ipv6-limits`、Windows 服务配置 `aggregate_ipv6_limits`）后走 `blocklist.KeyOf`，解析失败回退原值。`handleRegister` 一次注册内多处计费，只求一次键并复用。**会话事件与审计里的 `ShareIP` 会因此变成 `/64` 前缀**（`CreatorIP` 同为计费键，保证 acquire/release 与 per-IP 会话计数成对），这是可接受的取舍：该字段本就用于来源归因，且原始地址仍在 `ClientConn.remoteIP`。

**注意**：共享出口的 IPv6 用户会被合并计数（当前默认 5/20 加入速率、10 并发会话，一个 /64 可能是一个园区）。因此**做成可配置，默认保持"按原地址"不聚合**（红线 3：默认不降级），由运维显式开启。这样零风险。

**11b（P1）错误码洪水观测**：增加一个内存滑动窗口，记录拒绝原因分布（只计数，不持久化），超阈值时打日志 + 通过审计日志留痕。**不自动封禁**，避免误伤：码输错是正常用户行为，自动全网熔断会造成大面积不可用。是否要接成自动告警，等评审定。

**热加载（可选，单独确认）**：调研确认 relay 现在**完全没有**上限热加载（只读一次 / 仅 `update-info-file` 热替换）。如果要在不重启 relay 的前提下调阈值，需要：(a) 监听 SIGHUP 重读 limits 文件；(b) 校准已存在的 limiter 实例（`KeyedLimiter` 的速率是构造时传入的）——(b) 比 (a) 麻烦得多，且"重启 relay"对线上会话的代价本来就不高（有过热升级通道）。**建议不做**，保留"改配置 = 重启"，只补一条文档说明。

**明确不做**：按目标/协助码分桶（原理上无效）；relay 热加载（超出范围）。

### 兼容性

11a 默认关闭（不聚合）= 行为完全不变。11b 只加观测。

### 验收

- 单测：`KeyOf` 在 /64 模式下的聚合边界（v6 轮换地址落同一桶、v4 不变、特殊前缀不归并、解析失败回退原值）。
- 单测：拒绝原因分布的窗口计数。

**工作量**：小。

---

## 12. 自升级启动确认与超时回滚（已拍板：保持现状，本期不做）

> 用户已定此项保持现状，**12a / 12b 均不实施**。下面内容保留作为背景资料：这里描述的风险是真实存在的（Linux 上换版后旧映像即刻删除、无启动确认），将来若要处理可从这里直接接手。

### 现状（已核实，见 `agent-12-selfupdate.md`）

- `InstallSwapping` 成功后**立即删除备份**（`apply.go:103-104`）。
- 没有任何"新进程启动成功确认"；唯一判据是"文件换好了"。
- Linux：备份删了 → 新版本崩溃即进入 systemd 失败循环，磁盘上无旧版可回退。
- Windows：备份通常删不掉，但**没有代码读它恢复**；服务主体每 2s 重拉坏新版，无限崩溃循环，SCM 仍显示 RUNNING。
- 对照：通道内升级路径**有**确认与回滚（连上新 share 比对版本），只有 selfupdate 缺。

### 设计

#### 12a（P1）备份保留 + 启动确认标记

1. `InstallSwapping` 成功后**不再立即删备份**，改为保留，并在暂存目录写一份切换状态：`{from_version, to_version, backup_path, target_path, armed_at, service_unit}`。
2. 新进程启动时检查是否存在该状态文件：
   - 若 `target` 已经是新版本且状态未确认 → 启动 90s 后写 `confirmed` 标记（表示"我起来了且活够了 90s"），随后由自己清理备份与状态文件。
   - 90s 内崩溃 → 状态文件残留，下次启动（systemd / SCM 重拉）时**发现是"未确认的切换"** → 进入 12b 的恢复分支。
3. 仅 **auto 模式**启用；stage 模式不承诺（它本就不在控制点切换）。

#### 12b（P2）独立回滚守卫进程

问题：Linux 上新进程崩溃时，旧进程已经 `os.Exit`，没有存活者执行回滚。需要**第三方**。

**难点**：自升级的退出路径是 `selfupdateExit` → 直接 `os.Exit(0)`（`cmd/remote/selfupdate.go`），没有 defer 可挂；守卫必须在**换文件成功之后、`os.Exit` 之前**启动，且必须脱离本进程的进程组，否则随 share 一起退出。

设计：

- 在 `switchApply` 的 auto 分支里，`InstallSwapping` 成功后、`beforeExit()` 之前，**spawn 分离的守卫子进程**（Unix `Setsid`；Windows `DETACHED_PROCESS`），参数：`selfupdate guard --state <file> --timeout 90s`，并把 `now` 时刻、备份路径、target 路径、服务 unit 名写进状态文件。
- 守卫逻辑：
  - 轮询（1s）`confirmed` 标记 → 打日志、退出。
  - 超时仍未确认 → `rename(backup, target)` 还原，然后按形态重启：
    - Linux：通过状态文件记录 unit 名，先 `systemctl reset-failed` 再 `start`（直接 restart 可能因 StartLimitBurst 被拒）。
    - Windows：按服务名走服务控制通道重启服务；先确保坏子进程的 2s 重拉循环已经被打断（`sc stop` 会连带杀掉子进程）。
  - 守卫自身有**总上限 10 分钟**，到点无论如何退出，防止永久驻留。
- `confirmed` 标记由新进程在启动 90s 后写，前提是它自己认为"活着"（启动成功 + 没立刻退出）。写标记后立刻删除状态文件与旧备份，清理干净。

**风险**：
1. 守卫要改安装目录文件，需要管理员/root 权限。切换本身在该权限下完成，子进程继承即可；但服务模式（SYSTEM）下 spawn 到 DESCENDANT 进程会落在哪个 session 需要单独真机验证。
2. 状态文件本身也是攻击面（有用户态写权限就能骗守卫回滚）。要求状态文件放在暂存目录（权限已收紧，`stage.go` 已有 `EnsureDir`），并对路径做"必须在暂存目录下"的校验。
3. `beforeExit` 失败（换文件成功但拉起继任者失败）时，**不能**启动守卫 —— 因为旧进程还活着，守卫会与它打架。这个分支要显式跳过。

### 兼容性

无协议变更。旧版本不认识状态文件 → 忽略。回滚是新增代码路径。**必须**：`--self-update` 默认行为不因本方案变化（除保留备份到确认，属行为收紧，需评审同意）。

### 验收

- Linux 真机：故意放入一个 `--version` 通过但启动即 `panic` 的候选 → 90s 后自动恢复旧版并拉起。
- Windows 服务模式：同上，验证不会无限崩溃循环。
- 正常升级路径回归：确认后备份被清理，不留垃圾。

**工作量**：12a 小；12b 中偏大（涉及派生进程 + 服务控制）。

---

## 13. 直连细节

### 现状（已核实）

- dial.go：TCP + QUIC **两路竞速**（quicRaceDelay 3s 在 `dial.go`，总预算 20s 在 `client.go:33`），不是多地址轮询。
- P2P/STUN **实际只支持 IPv4**（UDP 用 `"udp4"`，STUN 拒绝 v6 字面量）。
- 打洞认证**不绑 IP**，绑 sessionID + 协助码 MAC（`punch.go`）—— 与我们"协助码就是密钥"的模型一致，安全性上没有发现需要照搬的点。

### 设计

**不改代码**。本项结论是：我们现有的直连实现与业界关键设计（源地址桶、reservation-before-verify、HostOnly ICE）相比，**没有明显可优化的缺口**；其优势主要在于信令模型（ID 模式 + 目标密码服务端校验），与我们"协助码即会话密钥"的模型不同，不能直接套。

需要做的只有两件**记录性**的事：

1. 在 `docs/design/DESIGN.md` 明确写清"P2P/STUN 仅支持 IPv4"，避免后续误判。
2. 把 IPv6 双栈 P2P 列为已知限制（不做）。

**工作量**：文档。

---

## 14. 线上格式金标准测试

### 现状（已核实，见 `agent-14-15-tests-docs.md`）

- 已有金样的只有点状几处：`directory_fields_test.go`、`p2p_alive_test.go`、`compat_golden_test.go`、`pkg/relayext` 的 `-update` 金样。
- **零覆盖**：`MessageType` 全部字符串、信封形态、AAD 固定字节、桌面帧 36 字节布局、`StreamChunk` 字段名与 base64 语义、`Hello` 能力串。
- 现有 `message_test.go` 全是"常量比常量"，改名时测试跟着改，等于没锁。

### 设计

**新建 3 个测试文件**（同包，才能访问未导出项）：

1. `internal/proto/wire_golden_test.go`（P0）
   - 表驱动：每个 `Msg*` 常量 → 期望字符串字面量（`register_request` 等 19 个，现为 message.go:10-38）。
   - 信封形态：`json.Marshal(Message{Type:..., Payload:...})` → 断言完整 JSON 串。
   - `RegisterRequest`/`RegisterResponse`/`JoinRequest`/`JoinResponse`/`Heartbeat`/`SessionReady`/`UpdateInfo`/`StreamChunk` 的字段名与 omitempty（照 `directory_fields_test.go` 的写法）。
   - 全部 `ErrCode*` 字符串、`ErrJoinUnavailable`、`BlockedMessage`。
   - AAD 四个标签 + 拼接顺序 → **冻结 hex 向量**（`fmt.Sprintf("%x")` 对比固定串）。
   - `toolCapabilities` **现有**全表字面量（`exec`…`pty_close` + `stream_lanes`）。**一期只锁现有的**；`desk_cursor`、`list_windows`、`focus_window` 在对应期落地时再加 —— 不能一期就把二期能力写进断言，否则一期测试会红。
2. `internal/agent/tools/desktop_frame_golden_test.go`（P0）
   - 一份 `want := []byte{0x52,0x41,0x54,0x46,0x01,...}` 36 字节固定数组，**双向**：`Encode` 后逐字节比对；拿固定数组反喂 `Decode` 断言字段值。
   - codec 1/2/3、flag 1/2/4、Reserved 高低 nibble。
   - 顺带断言 `desktopFrameHeaderSize == 36` 与 GUI 侧 `desktopFrameHeaderLen` 一致（用注释 + 各自断言，不强行跨包引用）。
3. `internal/gui/desktop_stream_test.go` 增补（P1）
   - 4 字节长度前缀的固定字节。
   - **`RATC` 解析不放在这里**：`RATC` 的解析在前端 JS（`assets.go`），本仓库没有 JS 测试框架。做法：把 `RATC` 的**校验/取字段**实现成一个导出到前端的纯函数（现有 `deskParseBinaryFrame` 已是这个形态），用一份 node 脚本（或 §14 之外的轻量 harness）跑边界用例；或在 Go 侧新增一个同格式的解析函数供测试用，两边靠 §14 的固定字节数组对齐。

注释里显式写"改这些值 = 改线上格式，必须先改对应 spec 章节"，照 `compat_golden_test.go:16` 的先例。

### 兼容性

纯测试。

### 验收

`go test ./internal/proto/... ./internal/agent/tools/... ./internal/gui/...` 通过；故意改一个常量确认测试变红（RED 证明）。

**工作量**：中（机械但量大）。

---

## 15. 文档规范

### 现状

- spec 骨架在演进，近两份（11-29、12-04）已收敛为：元信息头 → 背景/目标（新版含"硬约束（红线）"）→ 设计主体（协议变更作 x.y 子节直接贴 struct）→ 兼容性 → 测试计划 → 分期 → 待确认/风险 → 不做。
- `docs/design/DESIGN.md:78-92` 的消息类型表**已落后于代码**（缺 tool_*、p2p_resume_ack、目录字段）。

### 设计

1. 新增 `docs/design/specs/README.md`，把上述骨架写成一页**轻量约定**（不强制模板，避免形式主义），并说明 specs 与 plans 的分工（specs = 契约与为什么；plans = 谁在哪行做什么、怎么验证、怎么提交）。
2. 修正 `DESIGN.md` 的消息类型表，使其与 `message.go` 一致。
3. 约定：协议相关 spec 的"协议变更"子节必须直接贴 Go struct/tag，并在对应金标准测试注释里交叉引用。

### 验收

- 新 spec 按约定评审一次。
- `DESIGN.md` 的表格与 `message.go` 逐条对齐（可由 §14 的测试间接保障）。

**工作量**：小。

---

## 16. 分期与优先级

| 期 | 内容 | 风险 | 依赖 |
|---|---|---|---|
| **一期（低风险、高收益）** | §5.1+5.2 按键卡住、§2 注解、§3 文案、§14 金标准测试、§11a（默认关闭）、§15 文档 | 低 | 无 |
| **二期（桌面体验）** | §7 Step A 解码自愈、§6 P1 Windows 光标坐标 | 中 | 一期 |
| **三期（能力扩展）** | §4 窗口枚举、§6 P2 光标形状、§11b 观测 | 中 | 二期 |
| **暂缓** | §8 防休眠、§10 隐私屏（各含阻断项，未解决前不做） | — | 用户 2026-12-10 决定 |
| **不做** | §5.3 按住心跳、§6 macOS 光标、§9 观察/控制分离、§12 自升级确认、§7 Step B GOP 调整、§13 直连（无代码改动） | — | 已拍板 |

## 17. 已拍板 / 待定

**已拍板（2026-12-09）**：

1. §8 防休眠：**默认开启**，`--no-sleep-inhibit` 关闭。
2. §10 隐私屏：**仅遮挡**，平台 **Windows + macOS**；硬要求"没有焦点、鼠标穿透、不可截图捕获、仅物理屏可见"。不做阻断本地输入。
3. §5.3 按住心跳：**保持现状，不做**。
4. §6 macOS 光标：**保持现状，不动**。
5. §12 自升级启动确认与超时回滚：**保持现状，整项不做**（12a/12b 配套，见 §12 状态行）。

**仍待定（1 项，阻塞隐私屏执行）**：

- **§10 macOS 构建形态**。拍板说的是"平台 Windows + macOS"，但核实后 macOS 必须先把发布构建切到 cgo + 新增 macOS runner 才可能实现（M1）；不做这个改造就只能 M2（macOS 本期不做），**而 M2 与拍板冲突**。所以这不是"二选一"，而是：要么批准 M1 的构建改造，要么明确把拍板口径改成"仅 Windows"。

**独立性**：Windows 隐私屏不依赖这一项，可以先做。

**说明**：§12 用户选"保持现状"，§16 分期表里已无 12a/12b；§12 章保留作为背景与后续参考。

## 18. 不做 / 非目标

- 观察/控制分离 + 人工接管（用户已定保持现状）。
- 断开锁屏（用户已定不动）。
- 按住心跳 `held_sync`（§5.3，已拍板不做）。
- macOS 抓屏光标（§6，已拍板不动）。
- 自升级启动确认与超时回滚（§12，已拍板不做）。
- 隐私屏阻断本地输入（§10 只做遮挡）。
- Linux 隐私屏（§10 不做）。
- UAC 安全桌面 / 锁屏界面也被遮挡（§10 band 18 需 UIAccess + 签名，不承诺）。
- 完整可访问性树（UIA/AX）。
- 帧头扩长 / 版本 2。
- relay 热加载（见 §11，建议保留"改配置 = 重启"）。
- 按协助码/目标维度的失败桶（原理上无效，见 §11）。
- IPv6 双栈 P2P。
- 引入第三方依赖（除非单独立项批准）。

## 19. 复评记录（2026-12-09，独立评审）

评审结论：方向与取舍成立，事实引用 4 处小错已修，但有 3 条**阻断**必须改，现已全部改入正文：

| # | 问题 | 修正位置 |
|---|---|---|
| 1 | 隐私屏只设计"父监控子"，share 被 `taskkill /F` / SCM `TerminateProcess` 杀掉后遮挡不解除 | §10 存活与双向监控：Job Object `KILL_ON_JOB_CLOSE` + 四条解除路径 |
| 2 | 父进程跨进程读 `GetWindowDisplayAffinity` 必然失败，健康判据无法实现 | §10 改为子进程自检 WDA 写共享内存，父进程只读共享内存+心跳 |
| 3 | 防休眠用"工具被调用"续期会无限持锁（推流循环每帧都调 `touchDesktopIdle`），且与"5 分钟释放"自相矛盾 | §8 改为按本机输入空闲判断（`GetLastInputInfo` / HIDIdleTime / logind IdleHint） |

其余已修：§5.2 defer LIFO 方向写反 + `holdP2PForResume` 有副作用；§5.2 P2P 保留期不抬键的漏洞；信号兜底补 `RunContext`/`SetConsoleCtrlHandler` 并写明服务强停不可控；§5.1 click 登记位置；§6 坐标系改显示器本地 + lane 0 固定 + 序号单调；§7 解码重建退避；§4 macOS ObjC 需 purego + 补注册与门控点；§11a 补 `connPerIP`/`MaxActiveSessionsPerIP` 并改用 `blocklist.KeyOf`；§14 一期不锁二期能力、RATC 测试方案；§17 M1/M2 与拍板的冲突写明。

**未采纳**（记录理由）：评审建议"11b 复用 `RejectAuditSampleEvery`"——它只控制**审计采样率**，不是计数窗口，语义不同；仍按 §11b 新建轻量计数。

## 20. 执行目标清单（2026-12-10 定）

范围：**§8 防休眠、§10 隐私屏暂缓**（各含阻断项，未解决前不动）；其余按下列目标推进。

### 一期：低风险、可独立验收（先做）

| 目标 | 内容 | 主要改动点 | 验收 | 规模 |
|---|---|---|---|---|
| **G1** 按键不卡住（跟踪器） | 进程级"已按下"集合 + `ReleaseAllInputs()`；click/dblclick 的 down 在 `apply` 内部登记；macOS `macIn` 一并清零 | `internal/agent/tools/desktop.go`、`desktop_idle.go`、`desktop_darwin.go` | 单测：fake `DesktopOps` 断言释放序列；跨批次按住 Shift 不被误抬 | S |
| **G2** 会话结束必抬键 | `p2pResumableNow()` 只读判据；`waitAndHandleTunnel` 的 defer 里无条件释放；P2P 保留期 30s 看门狗；`cmd/remote` 退出信号处理 + `selfUpdateExit` 前置抬键 | `internal/client/share.go`、`cmd/remote/input_release*.go`、`cmd/remote/main.go`、`selfupdate.go` | 真机：远端按住 Ctrl → 强杀 share → 立即抬起；P2P 保留场景不被误抬 | M |
| **G3** MCP 工具注解 | `Schema.Annotations`（指针字段）+ 逐工具取值 | `internal/mcp/schema.go` | `schema_test.go` 逐工具断言；`tools/list` 人工比对 | S |
| **G4** 回执语义文案 | 三段共用尾注，按工具类型追加 | `internal/mcp/schema.go` | 断言描述包含尾注 | S |
| **G5** proto 金标准测试 | 19 个 `Msg*` 字面量、信封、字段名/omitempty、错误码、AAD hex 向量、现有能力集 | 新建 `internal/proto/wire_golden_test.go` | 故意改一个常量测试变红（RED 证明） | M |
| **G6** 桌面帧金标准测试 | 36 字节固定数组双向（编码 + 解码反喂）；codec/flag/nibble | 新建 `internal/agent/tools/desktop_frame_golden_test.go` | 同上 | S |
| **G7** IPv6 限流键聚合 | 限流键改用 `blocklist.KeyOf`，覆盖 5 处限流器；解析失败回退原值；**默认关闭** | `internal/relay/limits.go`、`server.go`、`ratelimit` 调用点 | 单测：v6 轮换落同桶、v4 不变、特殊前缀不归并 | M |
| **G8** 文档规范 | `docs/design/specs/README.md` 轻量约定；修正 `DESIGN.md` 消息类型表 | `docs/design/` | 表格与 `message.go` 逐条对齐 | S |

### 二期：桌面体验

| 目标 | 内容 | 主要改动点 | 验收 | 规模 |
|---|---|---|---|---|
| **G9** 解码自愈 | 解码错误 → 重建解码器等关键帧（不重开流、不禁用 codec）；1s→2s 退避 + 4s 看门狗兜底静止画面，连续 3 次才换 codec | `internal/gui/assets/assets.go` | 模拟解码错误：流不断、2s 内恢复、codec 未被禁用；持续坏流不死循环 | M |
| **G10** Windows 光标坐标 | `CapDeskCursor`（前端进程显式声明，非静态表）+ `Session.DeskCursor` + ctx 传会话；`RATC` 帧（display/seq/显示器本地坐标 + 物理宽高）；光标帧走独立游标槽（不被画面帧顶掉、也不顶掉画面帧）；前端按 `seq` 丢旧帧、按 画布/物理 比例换算后叠画 | `proto/handshake.go`、`proto/session.go`、`proto/session_context.go`、`client/client.go`、`client/help*.go`、`cmd/remote/main.go`、`gui/server.go`、`agent/agent.go`、`tools/desktop_stream.go`、`tools/desktop_cursor.go`、`tools/desktop_dxgi_windows.go`、`gui/assets.go` | 只移动鼠标不动画面指针跟随；副屏不偏移；窗口小于屏幕时指针不贴角；双 lane 不回跳；新 cli+旧页面不黑屏 | M |

### 三期：能力扩展

| 目标 | 内容 | 主要改动点 | 验收 | 规模 |
|---|---|---|---|---|
| **G11** 窗口枚举 ✅ | `list_windows` / `focus_window`；Windows + X11 已实现，Wayland/macOS 返回 unsupported | `tools/desktop_window*.go`、`schema.go`、`handshake.go`、`share.go` 注册 + `--enable-desktop` 门控 | Windows 真机枚举通过；X11 交叉编译通过 | M |
| **G12** Windows 光标形状 ✅ | `GetFramePointerShape` + 形状哈希缓存 + v2 RATC 帧 + 前端叠画 | `tools/desktop_dxgi_windows.go`、`tools/desktop_cursor.go`、`tools/desktop_stream.go`、`tools/desktop.go`、`gui/assets/assets.go` | 拖动窗口时指针形状变化；v2 编解码单测 + 前端缩放/热点路径测试 | M |
| **G13** 拒绝原因观测 ✅ | 内存滑动窗口计数拒绝原因，超阈值告警（不自动封禁） | `internal/relay/reject_window.go`、`internal/relay/server.go`、`internal/relay/limits.go` | 单测窗口计数/阈值/上限；relay 全测通过 | S |

### 暂缓（不做，等阻断解决）

- **§8 防休眠**：持锁判据需改为"本机输入空闲"，且要处理 session 0 / 无交互桌面。
- **§10 隐私屏**：需 Job Object 双向监控 + 子进程自检 WDA + macOS 构建形态决策。

### 交付方式

- 新功能走**单独分支 + 单独 worktree**，不直接提交 `master`；合入等确认。
- 每个目标单独提交；提交前完成 Code Review 与修复循环。
- 每期结束跑 `go build ./...` + `go test ./...`（本机，不做全仓 gofmt）。
