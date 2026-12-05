# 客户端自升级（Self-Update）设计

- **日期**：2026-12-04
- **状态**：已实现（P1）
- **分支 / Worktree**：`feat/self-update`（`D:/src/rat-self-update`，基于 `master` `eb11068`）
- **关联**：`docs/design/plans/2026-06-16-version-check-and-smooth-upgrade.md`（R0–R3 早期规划）、
  `docs/design/specs/2026-11-23-multi-relay-directory-design.md`（节点列表 / 官方节点）

---

## 1. 背景与目标

现在 CLI 既能前台运行也能作为系统服务（Windows SCM / systemd）长期驻留。新版本目前只有两条路：

1. **被动升级**：GUI 侧探测到远端 share 后，人工选择二进制文件、经 MCP 通道推送并切换；
2. **手工下载替换**：用户从 Release 页拿包自己换。

服务化之后长期无人值守，「等用户来点升级」越来越不成立。目标：

- **服务模式**（SCM / systemd）与**普通 share**、**help 端**都能在**发现新版本**后自行下载；
- 下载完成并校验通过后**暂存**，在**没有用户会话**时自动切换到新版本，尽量做到用户无感；
- 切换后**清理旧版本文件**（能清就清，不能清不阻塞）；
- 不破坏现有行为：**默认关闭**，显式开启才启用。

### 硬约束（红线）

1. **不影响用户会话**：有协助会话（SSH / MCP 工具 / 桌面）在用时**绝不切换**；只在空闲时换。
2. **协助码尽量不变**：服务模式重启由 SCM / systemd 拉起，使用持久 ClientID，relay 复用原会话与协助码
   （见 §4.2）；普通 share 用与现有通道内升级相同的继任机制，协助码可能变更但要提前告知。
3. **权限一致**：服务重启由服务监管方（SCM / systemd）执行，与当前服务同一账号与桌面会话，**不自我提权、不降权**。
4. **完整性校验**：从 relay 下发的 `sha256` 校验下载产物；不校验通过绝不落盘为可执行文件、绝不切换。
5. **旧版本兼容**：旧 relay 不传新字段时行为与现在完全一致（只提示不下载）。
6. **脱敏**：所有代码 / 注释 / 测试 / 提交信息不得出现内部管理界面、内部统计或采集类字样，
   不得含个人信息与真实内网地址。

---

## 2. 发现新版本：复用 relay 下发链路

现有链路（已实现）：

- relay 启动参数 `--latest-version` / `--download-url` / `--release-page`（或热更新文件 `--update-info-file`）
  决定下发的 `proto.UpdateInfo`；
- share 在 `RegisterResponse`、help 在 `JoinResponse` 里收到 `UpdateInfo`；
- 客户端用 `internal/update.Check(Self)` 比较版本并打印提示，**从不下载**。

自升级在此之上补三样东西：

1. `UpdateInfo` 增加 `SHA256`（下载产物校验和；可与 `{os}/{arch}{ext}` 按平台分别给出）；
2. `UpdateInfo` 增加 `AutoUpdate` 能力位（relay 声明「允许客户端自升级」，由运维显式配置）；
3. 客户端增加自升级执行器（下载 / 校验 / 暂存 / 空闲切换 / 清理），由本地开关控制。

> 采用 relay 下发而不是客户端直连 GitHub：内网 / 麒麟工作机常连不上 GitHub，而「连上 relay」是刚需；
> relay 在海外 VPS 访问 GitHub 畅通，运维还能通过 `--update-info-file` 热更新「最新版本 + 校验和」，
> 无需重启 relay 或重新打包客户端。第三方节点（`official=false`）不信任其下发的链接与校验和，
> 沿用 `updateLinks` 已有规则改为内置官方地址；自升级在第三方节点上默认**不启用**（除非本地显式信任）。

### 2.1 协议变更（`internal/proto/message.go`）

```go
type UpdateInfo struct {
    LatestVersion string `json:"latest_version,omitempty"`
    DownloadURL   string `json:"download_url,omitempty"`
    ReleasePage   string `json:"release_page,omitempty"`
    DeprecatedNotice string `json:"deprecated_notice,omitempty"`
    // 自升级相关（旧 relay 不发、旧客户端忽略）
    SHA256      string `json:"sha256,omitempty"`       // 下载产物校验和（hex，小写）；空 = 不允许自升级
    AutoUpdate  bool   `json:"auto_update,omitempty"`  // relay 声明允许客户端自升级
}
```

- `SHA256` 与 `DownloadURL` 成对出现；`DownloadURL` 含 `{os}/{arch}{ext}` 占位时，各平台产物不同、校验和也不同，
  应当用 `SHA256ByPlatform`（`"os/arch" → sha256`）逐平台给出。只给单值 `SHA256` 时**允许尝试**：校验和
  对不上就只是这次下载失败（客户端先校验 sha256 再落盘，绝不安装未校验产物），同产物的一批机器
  仍能靠一个 `--sha256` 生效——实机验证发现「严格拒绝单值」会让只配了 `--sha256` 的部署静默失效。
- `SHA256ByPlatform` 的键两侧写法都认：发布产物用的 Go 架构名（`amd64`/`arm64`）与运维手抄 uname
  的别名（`x86_64`/`aarch64`）。relay 解析时把键归一化成规范名（别名与规范名各给不同校验和视为
  配置冲突、整份拒绝）；旧 relay 原样转发别名键时，客户端查找也按「规范名优先、别名次之」兜底。
- `AutoUpdate` 默认 false：运维在 relay 配置里显式打开，避免「客户端一夜之间全都自己升级」。

### 2.2 relay 侧

- `cmd/relay` 增加 `--auto-update`（bool，默认 false）与 `--sha256`（字符串，默认空）。
- `--update-info-file` 的 JSON 同步支持 `sha256`、`sha256_by_platform`、`auto_update` 字段，热更新生效。
- 空 `SHA256` 或 `AutoUpdate=false` 时客户端只提示不下载，与当前行为一致。
- **部署顺序**：解析沿用既有 `DisallowUnknownFields`，旧 relay 二进制读到含 `sha256` 等新字段的文件会整份拒绝、
  继续用旧公告。共用同一份 update-info 文件的部署必须**先升级 relay 再改文件**。
- 热更新文件里显式写 `"auto_update": false`（不换版本号）即可临时关掉自升级；未写该字段时沿用启动参数
  的 `--auto-update`（bool 的「未写」与「写了 false」在解析层用指针区分）。
- 校验：`sha256` 必须是 64 位十六进制；非法值在启动/热加载时报错并保持旧值（沿用现有
  `parseUpdateInfoFile` 的「失败保留上一份」语义）。
- 「写了自升级字段，但这次不会公告任何版本」（`--latest-version none`，或 relay 自身不是
  正式 tag 且没显式给 `--latest-version`）**不拒启、只打一条 WARNING**：让整台 relay 起不来
  等于所有客户端都连不上，而这类配置错误最坏只是自升级不生效。告警里写明原因与改法；配了
  `--update-info-file` 时补充「以文件为准」，因为热更新文件可以整份改写公告。真正无法下发的
  配置错误（`--auto-update` 缺 `--sha256`、校验和非法）仍然拒启。

### 2.3 客户端启用条件（全部满足才下载）

1. 本地开关 `--self-update`（share / help 各自参数；服务安装默认写入 `auto`）；
2. relay 下发 `AutoUpdate=true`，且本平台有合法校验和（`SHA256ByPlatform["os/arch"]`，或模板不含平台占位时的 `SHA256`）；
3. 版本更高且是正式版（`update.Newer` + `update.IsRelease`）；
4. 平台在 `releasedPlatforms` 之列，且 `DownloadURL` 展开后是 `https`（沿用 `update.SafeURL`）；
5. 不在受限环境：`--standalone` / `--no-auth` / `--plain` 下不自动升级（它们通常是临时 / 排障场景，
   自动重启反而添乱；仅打印提示）；
6. 第三方节点（`official=false`）：`selfUpdateInfo` 把整份公告丢成零值，链接、版本、校验和一律不采信。

---

## 3. 下载与校验

新增 `internal/selfupdate` 包（纯逻辑可单测）：

```
internal/selfupdate/
  plan.go          // 判断是否应升级：版本比较、平台、按平台取校验和、老/新端兼容
  download.go      // HTTP 下载到 .part + 流式 sha256 校验 + 大小上限 + 原子落盘
  stage.go         // 暂存目录布局、元数据、FindStaged / Cleanup / RemoveStaged
  apply.go         // VerifyCandidate（Linux 执行自检 / Windows 只读 PE）、InstallSwapping、ExitSentinel
  lock_unix.go, lock_windows.go  // 替换全程的跨进程排它锁（flock / LockFileEx）
  runner.go        // 状态机：Offered → 下载暂存 → 空闲窗口 → 切换让位
  mode.go, mode_windows.go  // 候选文件权限（Unix 0755 / Windows 0600）
cmd/remote/
  selfupdate.go                    // 组装 runner、switchApply（stage/auto 两档）、退出让位
  selfupdate_successor_{unix,windows}.go  // 普通 share 的继任进程
```

### 3.1 下载

- `net/http` + `Context` 超时（响应头 30s、总时长 30min，弱网下 10MiB 可接受）。
- 流式读取写入 `<暂存目录>/remote-assist-new-<version><ext>.part-<pid>`，同时 `sha256.New()` 计算
  （带 pid：服务 share 与手工 share 可能同时下载同一版本，避免互相删对方的残片）；
- 大小上限 `MaxBinarySize = 256 MiB`（与通道内升级一致）；
- `Content-Length` 与实际字节不一致、或 sha256 不等 → 删除 `.part`、记日志、**不启用**；
- 支持 `http(s)_proxy`（`http.ProxyFromEnvironment`，默认 Transport 已带）。

### 3.2 暂存目录

按平台放在**执行用户可写、且能执行**的位置（与服务运行用户一致）：

| 场景 | 目录 |
|---|---|
| Windows 服务（LocalSystem） | `%ProgramData%\RemoteAssist\updates\` |
| Windows 普通 share | `%LOCALAPPDATA%\RemoteAssist\updates\`（无则 `%TEMP%`） |
| Linux / macOS 服务与普通 share | `$XDG_STATE_HOME/remote-assist/updates`，否则 `~/.local/state/remote-assist/updates`，再否则 `~/.cache` |
| help（临时进程） | 同上（普通用户目录），但只装不切（见 §4.4） |

目录权限：Unix `0700`，Windows 由 `os.MkdirAll` 默认 ACL（LocalSystem 下为 SYSTEM + Administrators）。

暂存文件命名与标记：

```
updates/
  remote-assist-new-v1.6.0[.exe]     # 已校验的候选，0600/0755
  remote-assist-new-v1.6.0.json      # {"version":"v1.6.0","sha256":"...","staged_at":"..."}
```

启动时清理：同目录下**版本不高于当前**的候选（含元数据）、`.part`、`.failed-*` 一律删除（best-effort）；
`.part` 只清停更超过 24 小时的（对方进程可能正在下载）。
`stage` 切换成功后 `RemoveStaged` 删掉已安装的候选，否则每次启动都会把同一份候选再装一遍；
`auto` 要等继任者拉起成功才删——先删会让「拉继任者失败后想重试」的 runner 无东西可装。

### 3.3 校验后再执行的**额外**自检（Windows 杀软 / Linux 可执行权限）

下载的二进制在 **Linux/macOS** 上：

- 以 `0755` 落盘（`os.Chmod`），否则 exec 会 `permission denied`；
- 切换前 `exec.Command(candidate, "--version")` 自检，输出版本必须等于 `SHA256` 对应的 `latest_version`，
  否则判定产物异常、删除候选（这也是防「下载到了错误的包」）。

**Windows** 上：

- 杀软 / Defender 可能在下载或首次执行时隔离文件。候选**不直接执行**，只读 PE 头（沿用
  `inspectUpgradeBinary` 的 `MZ`/PE 校验）确认是 Windows 可执行文件；
- 落盘走「目标同目录临时文件 + rename」：同卷 rename 是原子的，也避免跨越杀软扫描窗口的重命名；
- 若替换失败（被占用 / 被隔离），`InstallSwapping` 把备份 rename 回原路径，保留旧文件运行，记日志、
  下个空闲窗口重试；**不弹窗、不阻塞**。

---

## 4. 切换时机与方式

### 4.1 「空闲」判定

share 进程维护 `busy atomic.Int32`。**判据是「协助端是否在会话里」，不是「本函数是否在跑」**：
share / 服务绝大多数时间停在 `waitAndHandleTunnel` 开头的「等待协助端连接」上，把整轮都算忙
等于 auto 模式永远等不到切换窗口（实机验证发现日志停在下载完成、再无切换尝试）。

置忙时机（`waitAndHandleTunnel`）：

- `helpKept`：relay 保留了协助端配对（重连后协助端仍在线），进主循环前置忙；
- `waitSessionReady` 的 `onToolHello` 回调：协助端在等 SessionReady 的窗口里提前握手
  （会话重同步），视作协助端已到；
- `waitSessionReady` 返回 `SessionReady`：协助端正式接入；
- `defer` 在本轮结束时释放，覆盖所有返回路径。

两轮之间（`serveRound` 返回、原地等新协助端、退避重连期间）`busy` 回落到 0，等待协助端
也算空闲。**例外**：relay 断开后 P2P 直连被保留等续连（`p2pAwaitingResume`）时，协助端的
工具调用仍在直连上跑——这个窗口必须算忙，否则 relay 抖动超过两个空闲 tick 就会换文件退出、
打断活动会话（`Idle()` 同时要求 `busy==0 && !p2pHeldForResume()`）。

切换动作本身（换文件 + 退出）耗时毫秒级，且 runner 要求连续两个 tick（30s×2）都空闲才切，
与「协助端恰好在切换瞬间接入」的竞态窗口足够小；真撞上时协助端重连即可。

启动时已暂存的候选：`stage` 立即装好（不退出，用户无感）；`auto` **不在启动瞬间应用**——
此刻本进程可能连 relay 都还没接上、普通 share 的实例锁还没拿到，让位动作（拉继任者、交接
实例锁）依赖这些就位后的状态，候选交给空闲检查在就位后切换。

help：只暂存不让位（`auto` 一律降级 `stage`），stage 语义下 runner 从不查询 IsIdle，给恒
true 兜底。

### 4.2 服务模式（SCM / systemd）

服务模式下**不能**从 share 进程内部调 `sc stop` / `systemctl stop`——那会把发起切换的进程自己终止在半途。
实际实现是「换文件 → 正常退出 → 服务监管按原路径拉起」：

```
空闲 → 取 <target>.selfupdate.lock 排它锁 → 备份旧 exe（带 pid+时间戳）→ 放候选到原路径
       → 本进程 exit 0 → 服务监管方按原路径拉起新版
       （失败 → 锁内恢复旧 exe → 本进程续跑旧版，下个空闲窗口重试）
```

锁是跨进程的（Windows `LockFileEx` / Unix `flock`）：服务 share 与同一用户的手工 share
可以并存，两者可能指向同一个可执行文件，不加锁时一方的备份会被另一方的清理动作删掉，
回滚找不到源文件，最坏留下 target 路径上没有 exe 的坏状态。清理旧备份只动本进程留下的、
或停更超过 1 小时的。

拉起方两侧不同（都不经过 SCM 恢复动作）：

- **Windows**：服务进程 `shareService.Execute` 监听子进程句柄，`childDone` 触发后 2 秒
  `ensureChild` 用**原 exePath**（已被换成新版）重新 `spawnInSessionAsSystem`——权限仍是
  服务自己的 SYSTEM 令牌复制到活跃图形会话，SCM 的 5s/10s/30s 恢复动作只是服务进程本身
  崩溃时的兜底，与 share 子进程的让位无关；
- **Linux**：systemd `Restart=always`（`RestartSec=3`）对 exit 0 同样生效，按 `ExecStart` 拉起。

- Windows：运行中的 exe 不能覆盖但**可以改名**（已在本机实测确认），因此 `InstallSwapping` 先
  `rename(target → target.selfupdate-old-<pid>-<ns>)`，再放置候选。备份名带 pid 与时间戳——固定
  名字会因「旧备份仍被映射、删不掉」让之后的每次升级永久失败。
- **跨进程互斥**：服务 share 与同一用户手工 share 可能指向同一个可执行文件，两个进程同时
  替换会让备份互相覆盖、回滚找不到源（最坏目标路径上没有 exe、服务永远起不来）。替换全程
  持 `<target>.selfupdate.lock` 排它锁（Windows `LockFileEx` / Unix `flock`，阻塞排队）。
- 备份清理只动两种：本进程自己留下的，以及停更超过 1 小时的——**别的进程刚 rename 好的
  备份可能是它失败回滚的救命文件，绝不能删**。
- 不经过 GUI、不需要 MCP 通道，也不复制 `internal/gui` 的服务升级编排（那条路径靠 MCP 通道执行 PowerShell，
  进程内自升级没有对端可执行命令）：
- **协助码不变**：服务 share 用持久 ClientID（`--service-managed`），且 relay 会话在 `reconnectGrace`
  内复用（`ReuseSessionByClientID`），重启后使用**同一 ClientID + 原 `RequestCode` + `ReuseToken`** 重新注册，
  relay 返回**原协助码**。前提是 relay 开了 `--state-dir`（复用令牌密钥持久化），否则跨 relay 重启才失效，
  但进程重启不受影响（令牌密钥在 relay 内存中，relay 不重启就有效）。协助码文件 `--code-file` 在重启期间保持原内容不变；
- **权限一致**：Windows 的重新拉起走 `spawnInSessionAsSystem`——复制服务自己的 LocalSystem 令牌、
  以活跃图形会话 ID 拉起，与旧版完全同权；Linux 仍以 unit `User=` 指定的用户由 systemd 拉起。
  **自升级不自我提权、不降权**；
- **风险**：让位断开的是一条没有协助端的空会话（本来就没有用户），用户侧无感；若恰好有协助端接入，
  空闲判定会阻止切换。

> Windows 服务里真正拉起新版 share 的是服务进程自己的子进程监管循环（`childDone → 2s → ensureChild`），
> SCM 恢复动作（5s/10s/30s）只在**服务进程本身**崩溃时兜底。Linux 的 systemd 用 `Restart=always`。
> 换文件失败时旧文件已 rename 回来，share 子进程继续跑旧版，不进入重启循环。
> 注意 `--upgrade-successor` 与 `--service-managed` **不能**同时出现：前者是"排队等 old 退出再接管锁"，
> 而服务 share 退出后由监管方重新拉起，本来就有新进程；再起一个继任者会撞上服务专用锁。

### 4.3 普通 share（非服务）

与通道内升级不同，**不**用 make-before-break：普通 share 的辅助端由用户自己拉起，升级时旧进程
仍在、新进程先上线会短暂争用同一 ClientID 和实例锁。实际做法是「换文件 → 拉起继任者 → 让位」：

- 继任者原样继承 old 的命令行（`os.Args[1:]`），**追加 `--upgrade-successor`**：本进程此刻仍持有
  单实例锁，继任者必须走 `BeginShareInstanceLockHandover` 排队等 old 退出后接管，否则一启动就撞上
  「已有 share 正在运行」直接退出——新版永远起不来；
- `--upgrade-successor` 保留"接管后还原升级隔离的 HOME"，taskkill 与用户 Ctrl+C 不会连带终止；
  但旧的 `--enable-desktop` 会被剥掉——继任者没有可见控制台，远程桌面提示发不出去，
  需要时由用户带 `--enable-desktop` 重跑；
- **协助码可能变化**：普通 share 使用持久 ClientID（`GetOrCreateClientID`），若 relay 支持 `request_code` 复用
  且宽限内，协助码不变；否则会换新码，由继任者重新打印。继任者的输出会进到的终端如果已经关闭，就只剩日志；
- **前台窗口风险**：普通 share 常在前台终端里跑，自动重启后终端里那个进程会退出、新进程脱离终端（`setsid`），
  用户看到「进程消失」会困惑。因此普通 share `--self-update` **默认 off**：`stage` 只装好（不退出、下次
  启动生效，对前台进程完全无感），`auto` 才会在空闲时重启自己。

### 4.4 help 端

help 是协助方临时进程，常见形态：

- `--mcp-stdio`：由 Claude Code 等拉起，重启会断 MCP 连接，**默认只暂存不切换**；
- 命令行 SSH 模式：可以在空闲（未建立 SSH 连接）时切换，但用户通常手动重跑，收益有限。

因此 help 的策略固定为**后台下载并装好**，下次启动（用户/agent 再次拉起）自然使用新版；
`--self-update=auto` 也降级为同样行为并打印提示——替换正在运行的协助进程会直接断掉 SSH/MCP 会话。

### 4.5 空闲即切 + 宽限

- 下载校验完成 → 立即可装（stage 直接装好；auto 等空闲窗口再装并让位）；
- 每 30 秒检查一次；连续 **2 次**（约 1 分钟）空闲才切，避开两次会话之间的短暂空档；
- 一直有会话时不强制切换，继续等待；日志里有「已下载并校验 …，没有协助会话时切换」。

---

## 5. 开关与参数

客户端参数默认 `off`（服务安装默认 `auto`），relay 的声明默认 `false`，遵循「参数加在新端」：

| 端 | 参数 | 默认 | 说明 |
|---|---|---|---|
| share | `--self-update` | `off` | `off` / `stage`（校验后装好，下次启动生效、不退出）/ `auto`（空闲时切换并让位重启） |
| help | `--self-update` | `off` | 只装不切：`auto` 一律降级为 `stage`，否则会断开 SSH/MCP 会话 |
| service install | `--self-update` | `auto` | 服务长期无人值守，**安装时默认开启**；写入 share 命令行，`--self-update=off` 可关闭 |
| relay | `--auto-update` | `false` | 是否向客户端声明允许自升级（要求同时给 `--sha256`） |
| relay | `--sha256` | 空 | 当前版本产物校验和；多平台用 update-info 文件的 `sha256_by_platform` |

内部旗标（命令行写入，不展示在 `--help`）：

- `--service-managed`：已有，服务 share 使用（`service install` 写入）；
- `--upgrade-successor`：已有，通道内升级的继任者用；普通 share 自升级的继任者也带它，
  以便排队等 old 退出后接管单实例锁。

`--self-update=off|stage|auto` 用显式枚举，非法值直接报错退出（与 `--transport` 一致）。

---

## 6. 兼容性

- **旧 relay + 新客户端**：`AutoUpdate=false` / `SHA256=""`，只提示，不下载 —— 与现在一致；
- **新 relay + 旧客户端**：旧客户端忽略新字段，行为不变；
- **第三方节点**：`official=false` 时 `updateLinks` 换成内置官方地址；`SHA256` 也需是官方产物校验和，
  否则不升级（首版在第三方节点上直接禁用 auto 自升级，只提示）；
- **dev 构建**（`version.Info()` 非正式版）：`update.Newer` 返回 false，不会触发自升级；
- **standalone / no-auth / plain**：不自动升级。

---

## 7. 失败与恢复

| 失败点 | 处理 |
|---|---|
| 下载中断 / HTTP 非 200 | 删除 `.part`；同一版本最多试 3 次，仍失败就放弃该目标，等 relay 再次公告 |
| sha256 不符 | 删除 `.part`，**一次性放弃该版本**（校验和不会因为重试而改变；最常见原因是 relay 只给了单平台 `--sha256`，本机拿到的产物天然对不上），等公告换了校验和再重试。例外：响应是小体积 HTML/XML/JSON（代理、门户认证、拦截页回 200 的典型形态）时按普通失败处理，仍走 3 次重试 |
| 候选自检失败（Unix `--version` 不符） | 不换文件，本轮放弃；下轮重试（版本号对不上通常是被中间人换包或链接配错） |
| 替换文件失败（Windows 被映射 / 杀软隔离） | `InstallSwapping` 把备份 rename 回原名，旧版继续跑，下个空闲窗口重试 |
| 拉起继任者失败（普通 share） | 文件已换好、**暂存候选保留**，报错让 runner 下个空闲窗口重试整个「装 + 拉继任者」；当前进程继续跑旧版，下次重启自然用新版 |
| 服务重启后拉起失败 | 与自升级无关的既有行为：SCM / systemd 会按恢复策略重试，需看服务日志 |
| Windows 杀软隔离新版 | 服务会反复拉起失败；日志提示在「保护历史记录」里还原并加排除 |
| relay 复用令牌失效（换码） | 新码写 `--code-file` 并打印；旧协助端需新码重连 |

---

## 8. 测试计划

- **纯逻辑单测**（`internal/selfupdate`）：版本比较、平台展开、SHA 校验、暂存命名与清理、空闲状态机、
  服务/普通 share/help 的策略选择；
- **下载测试**：本地 `httptest` 服务模拟正常 / 截断 / sha 不符 / 超大 / 302 跳转；
- **替换测试**：临时目录里放假二进制，验证 Linux 权限、Windows PE 校验、失败恢复；
- **切换语义单测**：`stage` 装好不退出、`auto` 返回哨兵后记成已应用（不重试）、启动时已暂存候选
  （stage 立即装 / auto 空闲后才切）、连续两次替换不被上次备份卡住、替换锁互斥与备份保守清理、
  继任者失败时暂存保留、下载期间公告换目标不被清掉、同版本换产物重下、公告判重含下载地址；
- **空闲判定单测**（`internal/client`）：等待协助端时 `Idle()==true`、协助端接入后 `==false`、
  断开回到等待后恢复 `==true`（auto 曾因「整轮都算忙」在实机上永不切换，此测试是它的回归锁）；
- **跨平台编译**：`GOOS=windows/linux/darwin`（amd64/arm64）`go build ./...`；
- **race**：Linux `go test -race ./internal/selfupdate/...`；
- **真机 e2e（Windows 已通过）**：`relay --auto-update --sha256 <真值>` + `share --self-update=auto`：
  下载 → 校验 → 空闲切换 → 继任进程以新版启动，relay 复用原协助码（`Reusing existing session`）；
  `stage` 模式同样通过（装好不退出，下次启动即新版）。Linux（systemd）待真机验证。

---

## 9. 分期

- **P1（已实现）**：协议字段（`SHA256` / `SHA256ByPlatform` / `AutoUpdate`）+ relay 参数与热更新文件 +
  `internal/selfupdate`（下载、校验、暂存、切换）+ 服务 share / 普通 share / help 三端接线 + 单测；
- **P2（待办）**：relay 托管镜像下载（内网连不上 GitHub 时从 relay 取）、签名校验（cosign）替代单纯 sha256、
  切换后主动校验新进程是否真的起来了（当前依赖服务监管与下次启动日志）。

首版的已知边界：

- **没有**进程内 `sc stop` / `systemctl stop`：让位靠自身 exit 0 + 服务监管拉起（见 §4.2）；
- 普通 share 切换后终端里看得见的是旧进程退出、新进程脱离终端继续跑；新版协助码由 relay 复用（同 ClientID、
  同 `RequestCode`），relay 没重启时协助码不变；
- Windows 上候选只做 PE 头校验、不首次执行，因此"能换文件"不等于"杀软不拦"：切换后如果新版被隔离，
  服务监管会反复拉起失败，需在保护历史里还原并加排除（日志里有提示）；
- 下载失败上限 3 次后进入冷却（1 小时），期间 relay 重复公告同一「校验和 + 下载地址」不会重置
  计数；两者任一变化或进程重启后重新开始。切换失败同理：连续 3 次放弃，等 relay 公告新校验和。
  **例外**：sha256 不符不计数、不冷却，一次即放弃（见 §7）；
- Linux 服务安装时以服务用户身份检查 exe 所在目录能否替换（需要写 + 搜索权限；目录带粘滞位
  时还要看文件属主或目录属主），不能替换就**关闭**自升级并打印原因——服务通常以普通用户运行，
  而 exe 常由 root 装在 `/usr/local/bin`。关闭而不是降级到 stage：stage 同样要先改名旧 exe、
  往原路径写候选，权限要求与 auto 完全一样，降级只是把永远失败的 auto 换成永远失败的 stage；
- 同一目标 exe 被两个进程并发替换（Linux 服务 share 与手工 share 指向同一路径且都开 auto）由
  `<target>.selfupdate.lock` 跨进程排它锁串行（Windows `LockFileEx` / Unix `flock`）；暂存目录已按
  服务/普通分离（`updates` vs `updates-service`），下载残片按 mtime 防误删；备份清理只动本进程
  自己的或停更超 1 小时的，别的进程刚建的备份不动；
- 下载在空闲 tick 里同步执行（单请求上限 30 分钟），期间不复查空闲状态；runner 独立 goroutine，
  不影响协助会话。

---

## 10. 待确认 / 风险

- **relay 复用令牌跨 relay 重启**：需 relay 配置 `--state-dir`；否则 relay 重启后协助码会变。自升级本身不导致
  协助码变化（`reuse` 机制在 relay 进程内存内），但若切换恰好撞上 relay 重启，新码需重新告知。
- **Windows Defender 对「程序自我替换」的启发式**：需在真机验证；必要时用「先停服务、再换文件」而非进程内 `MoveFileEx`。
- **第三方节点信任**：首版只在官方节点/显式模式启用 auto 自升级。
