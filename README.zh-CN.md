# Remote Assist Tool

[English](README.md) | 简体中文

![demo](docs/images/demo.gif)

> 本仓库 Release 仅包含 `remote-assist-cli` 客户端产物：
> - **relay 中转服务器**：已独立发布至 [kegechen/remote-assist-relay](https://github.com/kegechen/remote-assist-relay)
> - **WebUI 桌面控制台 & 纯浏览器 WASM 静态站点**：已独立发布至 [kegechen/remote-assist-webui](https://github.com/kegechen/remote-assist-webui)

命令行远程协助工具：通过中转服务器（或 LAN 内直连 / NAT 穿透 P2P）建立安全隧道。既支持传统 SSH 远程协助，也支持让本地的 **AI agent 通过 MCP 工具通道直接调试远端机器** —— Claude Code、Codex、豆包等，只要支持 MCP 都能用。

## 特性

- **两种协助通道**：经典 SSH 隧道；MCP 工具通道（12 个远程工具，含文件上传/下载），适用于任何支持 MCP 的 AI agent。
- **三种连接方式**：公网 relay 中转；LAN 内 `--standalone` 进程内 relay 直连；NAT 穿透 P2P 直连（STUN 打洞，失败自动回落中转）。
- **分层加密**：relay 链路 TLS；MCP 工具通道额外以协助码派生密钥做 XChaCha20-Poly1305 AEAD，防的是 relay 之外的网络路径。**relay 本身是可信边界**（协助码由它生成，见下方[安全特性](#安全特性)），请使用自己部署的 relay。
- **桌面流数据报（工具协议 v3 + relay 2.0）**：两端协商到 v3、都通告 `desk_datagram`、relay 2.0 通告会话级数据报可用且都走 QUIC 时，`desktop_stream` 的视频帧改走 QUIC DATAGRAM（整帧 AEAD 后 RS(32+8) 分片 + 发送端 pacing，P2P 直连可用时优先走 P2P）；按 help 反馈的坏帧率自适应 FEC 与 ABR，停摆自动切回可靠流；任一端或 relay 不满足条件时行为与原可靠流完全一致。`--transport auto` 改为 TCP 与 QUIC 并行竞速（QUIC 有 150ms 宽限），UDP 可用时优先 QUIC。
- **护栏**：exec 命令黑/白名单；可选 `--root` 把文件工具限制在某子树内（防手滑，非安全边界 —— exec 不受其约束）。
- **relay 加固**：连接数限流（全局 + 每 IP）、读/写超时、单消息大小上限，抵御资源耗尽型 DoS / slowloris。

## 快速开始

### 一键安装 remote

脚本会从 GitHub 最新正式 Release 下载当前系统与架构对应的客户端，并安装为
`~/.local/bin/remote`（Windows 的 Git Bash / MSYS2 / Cygwin 中为 `remote.exe`）：

```bash
curl -fsSL https://raw.githubusercontent.com/kegechen/remote-assist-tool/master/install.sh | sh
```

也可以使用 `wget`，或通过 `REMOTE_INSTALL_DIR` 指定安装目录：

```bash
wget -qO- https://raw.githubusercontent.com/kegechen/remote-assist-tool/master/install.sh | sh
REMOTE_INSTALL_DIR=/usr/local/bin sh install.sh
```

已经装过时，脚本会用 `remote --version` 对比最新 Release 的 tag：一致就跳过下载，不一致就原地更新到
最新版。无论哪种情况，最后都会直接启动 `remote`（无参数即 `share` 协助端模式）。`sh -s --` 之后的参数
原样透传给 `remote`；只想安装/更新不启动时设 `REMOTE_INSTALL_NO_RUN=1`：

```bash
curl -fsSL https://raw.githubusercontent.com/kegechen/remote-assist-tool/master/install.sh | sh -s -- share --standalone
curl -fsSL https://raw.githubusercontent.com/kegechen/remote-assist-tool/master/install.sh | REMOTE_INSTALL_NO_RUN=1 sh
```

没有可用终端（CI、无人值守部署）时只安装、不启动。

支持 Linux、macOS 的 amd64、arm64 架构以及 Windows（Git Bash / MSYS2 / Cygwin）的 amd64 架构；
Linux/macOS 下载后会自动添加可执行权限；Windows 中 `curl` / `wget` 下载失败时会自动回退到
系统 PowerShell。

安装前脚本会拉取同一个 Release 的 `SHA256SUMS` 核对下载到的二进制，对不上就中止，不会留下
任何文件。校验拿不到清单时同样中止 —— 需要绕开时显式设 `REMOTE_INSTALL_SKIP_CHECKSUM=1`。

手工下载的话，可以自己核对：

```bash
curl -fLO https://github.com/kegechen/remote-assist-tool/releases/latest/download/SHA256SUMS
sha256sum -c SHA256SUMS --ignore-missing   # macOS: shasum -a 256 -c SHA256SUMS --ignore-missing
```

需要说明的是，`SHA256SUMS` 和二进制来自同一个 Release、走同一条 HTTPS，所以它挡的是"下到的
东西不完整/被中途换掉"，而不是"Release 本身被换掉" —— 后者要靠签名，本项目暂未提供。

### 构建

用仓库自带脚本，产物输出到 `bin/`（Windows 为 `.exe`）：

```bash
# Windows
scripts\build.bat
# Linux / macOS
./scripts/build.sh
# 在 Windows 上交叉编译 Linux 产物
scripts\build-linux.bat
```

产物都带平台后缀（`<组件>-<os>-<arch>`），一眼看得出这个二进制给谁跑，也不会跟 PATH 里
别的东西撞名：

| 产物 | 说明 |
|---|---|
| `bin/remote-assist-cli-windows-amd64.exe` | 客户端，share / help 两种角色，也是 MCP 入口 |
| `bin/remote-assist-webui-windows-amd64.exe` | 浏览器控制台（可独立运行内置 Go help 引擎，也可优先复用同目录/`bin/` 下的 cli） |
| `bin/remote-assist-relay-windows-amd64.exe` | 中转服务器 |
| `bin/remote-assist-{cli,relay}-linux-{amd64,arm64}` | `scripts/build-linux.bat` 交叉编译产出 |

Windows 产物内嵌产品信息（右键属性可见产品名/描述/版本），由 `goversioninfo` 按
`git describe` 生成。该工具已用 `tools.go` 钉进 `go.mod`：`go mod download` 一次之后
**离线也能构建**，不必每次联网。

> 提示：纯编译检查用 `go build ./...`（不产出文件）；要产物务必 `-o bin/` 或用上面的脚本，别让可执行文件散落到仓库根。

### Web UI 内升级 share

Web UI 连接后会比较 help 与 share 的版本；确认 share 较旧时，顶部显示升级提示。选择与
远端系统和架构匹配的 CLI 二进制后，后端按“先建后断”完成交接：

1. 经 old 通道探测 PID、原可执行文件路径、系统与架构；上传前检查候选文件的 ELF/PE
   machine，确认 Linux/Windows 与 amd64/arm64 均匹配后才分块上传，再在远端执行
   `--version` 验证。
2. 复用 old 的 share 参数，以隔离 `HOME`（独立 ClientID）和固定 `--code-file` 启动 new。
   升级默认实例时，隔离 `HOME` 不改变其单实例锁：old 持锁期间 new 排队等待接管，因此
   升级交接过程中再次启动默认 share 仍会直接报错。
3. 仍经 old 通道读取 new code，主动连接 new 并核对版本。
4. Linux 在 new 验证成功后原子替换原文件，再按 PID 终止 old。Windows 先把运行中的 old
   改成备份名、让候选文件占回原路径，再启动 new；new 验证成功后按 PID 终止 old 并删除
   备份，切换失败则经 old 通道恢复原文件。

切换前任一步失败都不会终止 old；连接 new 失败会尝试自动回连 old。当前仅支持使用外部
relay 的 Linux/Windows amd64/arm64 share，`--standalone` / `--no-auth` 会被拒绝。
如果配置了 `--allow-exec`，升级所需的 `sh`/`powershell.exe`、`mkdir`、`chmod`、`kill` 及候选二进制也必须
获准执行。原路径替换后，已有 systemd/开机启动配置无需改文件名；当前临时接管进程继续
使用隔离 ClientID，下一次由原路径正常启动时恢复标准 HOME/ClientID。

> 从不认识节点列表的旧版本（v1.2.3 及更早）升级上来的 share，命令行里带着旧版写入的 `--server <当时连的地址>`，
> 因此是显式模式：不按节点列表选节点，节点排空、下线时也不迁移，之后的链式升级也一直保持显式。重启一次 share
> （或机器重启后由自启项按原始命令行拉起）即进入自动模式。新版本之间的升级不受影响。

### 用法一：经典 SSH 远程协助（经 relay）

被协助端（分享本机 SSH）：

```bash
remote share --server relay.example.com:8443
```

> `--server` 不是必填：省略它会按官方节点列表自动选 relay（拿不到列表时用内置公共 relay `23.95.78.14:8443`），见下文「默认 relay、节点列表与自建」；只有连接自建 relay 时才填写自己的地址。

程序显示协助码，例如：

```
协助码已生成: ABCD-EFGHIJ
有效期至: 2026-02-28 18:30:00
等待协助端连接...
```

同一用户下默认只允许一个 share。需要额外分享不同 SSH 服务或不同工具策略时，显式创建
独立实例：

```bash
remote share --ssh 127.0.0.1:22 --server relay.example.com:8443
remote share --new-instance --ssh 127.0.0.1:2222 --server relay.example.com:8443
```

默认实例重复启动会直接报错，不会断开已运行的实例。每次使用 `--new-instance` 都会创建
独立协助码；在协助码有效期内，该进程网络断线重连时保持原码，但进程退出后再次启动会
生成新码。连接外部 relay 时 share 只建立出站连接，无需为每个实例分配本地监听端口；
`--ssh` 端口只是其代理的本地 SSH 服务。standalone 模式下每个实例内嵌一个 relay，因此
还必须分别设置不同的 `--standalone-listen` 端口。

协助端（用协助码连接，默认走 MCP 模式；要传统 SSH 隧道加 `--legacy-ssh`）：

```bash
remote help --server relay.example.com:8443 --code ABCD-EFGHIJ --legacy-ssh
# 也可以省略 --server：按协助码的第一位在节点列表里找到发码的 relay
# 然后在另一个终端：
ssh -p 2222 user@127.0.0.1
```

> `--insecure` 默认 **true**：内置/standalone relay 使用自签证书，开箱即用。对接装有受信 CA 证书的 relay 时，请显式传 `--insecure=false` 启用证书校验。
>
> 跳过校验不等于没有身份认证：首次连上某个 relay 地址时会把它的证书指纹记到 `~/.remote_assist_known_hosts`（TOFU，同 SSH 的 known_hosts），之后指纹变了就拒连。relay 确实换过证书时加 `--trust-new-cert` 重新信任，或删掉文件里对应的那一行。连 `localhost` / `127.0.0.1` 不做钉扎（回环没有中间人可防，且本机上多个 relay 会共用同一个地址键）。

### 用法二：LAN 直连（standalone，无需外部服务器）

被协助端进程内启动一个自签 TLS relay 并监听 LAN，help 端直接连这台机器，全程不依赖任何外部服务器：

```bash
remote share --standalone --standalone-listen :8443
```

控制台会打印 help 端连接命令（自动探测 LAN IP）：

```
================ standalone (LAN) mode ================
Relay (TLS, self-signed) listening at: 192.168.1.23:8443 (LAN reachable)
Help side connects exactly like a normal relay (no --plain needed):
    remote help --server 192.168.1.23:8443 --code <code> --p2p disabled
=======================================================
```

> standalone 自签证书只覆盖 `localhost`，LAN 场景请保持默认 `--insecure=true`（勿用 `--insecure=false`，会因证书 SAN 不含 LAN IP 而失败）。
>
> 该证书存放在 `~/.remote_assist_standalone_certs/`，跨次启动复用（临近过期才重新生成），这样 help 端的指纹钉扎才能稳定命中。删掉这个目录会换新证书，届时老的 help 端需要 `--trust-new-cert`。

### 用法三：AI agent 通过 MCP 远程调试

让本地的 AI agent 直接调试远端机器，无需在远端开 openssh-server。`remote help --mcp-stdio`
是标准的 stdio MCP server，Claude Code、Codex、豆包等任何支持 MCP 的 agent 都能接入。
首次接入可直接把 [`MCP_SETUP.md`](MCP_SETUP.md) 交给你的 AI 助手，让它自动完成
`remote` 下载与 `remote-debug` MCP 配置。

远端启动 share（带沙箱）：

```bash
remote share --server relay.example.com:8443
```

本地把它配成一个 MCP server。以 Claude Code 为例（项目根 `.mcp.json` 或 `~/.claude/mcp.json`）：

```jsonc
{
  "mcpServers": {
    "remote-debug": {
      "command": "remote",
      "args": ["help", "--server", "relay.example.com:8443", "--mcp-stdio"]
    }
  }
}
```

配置中的 `--server` 也可以省略；省略时 MCP server 连 `connect` 传入的 `server`（协助信息里的「中转服务」），只给协助码时按码的第一位在节点列表里找到发码的 relay。只有自建 relay 才需要填写 `--server <host>:<port>`。

其他 agent 按各自的配置方式填同样的内容即可：命令 `remote`，参数 `help --server <relay> --mcp-stdio`，
MCP server 名建议用 `remote-debug`。

注意 **不带 `--code`** —— 这是 bootstrap 模式，MCP server 启动时还不知道协助码。

每次调试会话：

1. 远端跑 `remote share`，拿到协助码 `ABCD-EFGHIJ`；
2. 对你的 AI 助手直接说：“**协助码 ABCD-EFGHIJ，连上去**”（`remote share` 启动时已把整段协助文案复制到剪贴板，直接粘贴也行）；
3. agent 调用 `remote-debug:connect("ABCD-EFGHIJ")` 完成握手；若是 standalone/LAN，可加地址：`connect("ABCD-EFGHIJ", server="192.168.1.23:8443")`；
4. 之后所有调用直接走真实工具，无需重启 agent。

对端若是 0.0.x 旧版，`connect` 会被拒并说明原因；征得用户同意后，在同一会话里调用 `connect("ABCD-EFGHIJ", min_proto="1")` 即可以兼容模式连上，无需重启 agent 或 MCP（风险见下文「兼容性」）。写死 `--code` 的旧用法没有 `connect` 这一步，仍需在启动参数里加 `--min-proto=1`。

旧用法（写死协助码）仍支持：在 args 里加 `"--code", "ABCD-EFGHIJ"` 跳过 bootstrap。

> 若 `connect` 直接报 `Transport closed`，且没有返回 `session_id` / `peer_host`，请求通常
> 尚未到达 `remote` CLI。不要据此判断协助码失效或 relay 故障；先重启受影响的 agent
> 进程（Claude Code、Codex 等），再用同一码重试。旧 stdio 句柄一旦被宿主取消，反复调用 `connect`
> 无法恢复。详细证据与排查步骤见 [`MCP_SETUP.md`](MCP_SETUP.md#4-排查-transport-closed)
> 和 [`remote-debug` MCP 接入参考](docs/remote-debug-MCP接入参考.md#6-错误码与排错)。

## 架构

![remote-assist-tool 架构](docs/images/architecture.svg)

- **协助端**：AI agent（或浏览器控制台）经 MCP stdio 调用本地的 `remote help`，后者把请求封成加密工具帧；
- **relay**：发协助码、配对会话、转发消息、辅助打洞。它是可信边界，见[安全特性](#安全特性)；
- **被协助端**：`remote share` 只主动连出，工具 daemon 执行命令和文件操作，每条调用实时显示在终端上；
- **P2P 优先**：NAT 穿透成功则直连，失败自动回落 relay；经典 SSH 隧道模式走同一套连接。

## 命令行参考

### 默认 relay、节点列表与自建

`remote share` / `remote help` 不传 `--server`、也没设环境变量 `REMOTE_RELAY_SERVER` 时是**自动模式**，按一份签名的节点列表选 relay：

- 列表由官方根密钥签名，客户端用内置的根公钥验签，验不过的一律不用。列表从 `https://relay-list.ifly.qzz.io/v1/directory`
  获取（超时 3 秒），连上的 relay 也会随响应转发更新的列表；验过的列表缓存在 `~/.remote_assist_relays.json`，取不到时用缓存。
- share 按列表的策略选节点：默认节点优先，或同时拨几个候选、谁先完成握手用谁。连上的证书必须与列表里该节点的指纹一致，
  不一致的地址直接跳过（不走 TOFU）。协助码的第一位是所在节点的前缀；协助信息里的「中转服务」写实际所在的节点，旧版 help 照这个地址连即可。
- help 只给协助码时，按码的第一位在列表里找节点；列表里没有这个前缀时连默认节点。
- 节点排空、停用或移出列表时，没有协助端连着的 share 会自动换到别的节点（协助码随之变化，剪贴板和 `--code-file` 一并更新）。
- 没有可用列表（第一次运行且取不到列表）时，连内置的默认节点 `23.95.78.14:8443`（部署在**海外**），与以前的版本一致。
- 环境变量 `REMOTE_RELAY_DIRECTORY=off` 不从网络取列表，只用缓存和 relay 转发的；也可以设成另一个 https 地址。

写了 `--server`（或设了 `REMOTE_RELAY_SERVER`）就是**显式模式**：只连这一台，不按列表选节点、不迁移，写的是内置地址也一样。

开箱即用，但有两种情况建议自建：

- **连不上或很慢**：部分网络访问海外服务器不稳定；
- **要自己掌控信任边界**：relay 能推导出工具通道的会话密钥（见[安全特性](#安全特性)），敏感环境应只用自己的 relay。

自建很简单：从 [relay 仓库的 Release](https://github.com/kegechen/remote-assist-relay/releases/latest) 下载对应平台的
`remote-assist-relay-<os>-<arch>`（Linux / macOS 的 amd64、arm64 以及 Windows amd64；relay 产物现已由
[kegechen/remote-assist-relay](https://github.com/kegechen/remote-assist-relay) 发布），在一台两端都能访问的机器上运行，
放行 TCP 8443；两端用 `--server <host>:8443`，或设置环境变量 `REMOTE_RELAY_SERVER=<host>:8443` 指向它。
两端在同一局域网时，更省事的是直接用 `remote share --standalone`，不需要单独的 relay。
想让自建 relay 进官方节点列表、被自动模式选中，按[部署说明](docs/DEPLOYMENT.md#节点模式加入节点列表)申请入网。

### relay — 中转服务器

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--listen` | `:8443` | 监听地址 |
| `--cert` / `--key` | - | TLS 证书 / 私钥文件 |
| `--ttl` | `30m` | 协助码有效期 |
| `--code-max-age` | `24h` | 协助码绝对寿命：从首次签发起算，重连/复用都不重置，share 一直在线也到期。`0` 关闭上限（泄露的码将在其 share 在线期间一直有效） |
| `--state-dir` | 空 | 把「码复用令牌」的签名密钥落盘（`reuse-secret`，权限 0600）。为空时密钥只在内存：relay 重启后所有 share 换新协助码、任何人都无法取回旧码（泄露的码因此不会被第三方抢占）。希望 relay 重启后 share 的码不变就设置它，只有持有复用令牌的原 share 才能取回原码。Windows 服务默认开启。节点模式下节点列表也存在这里（`directory.json`） |
| `--length` | `12` | 协助码长度（节点模式要求保持 12） |
| `--audit` | `audit.log` | 审计日志文件 |
| `--stun` | 空 | STUN/UDP relay 监听地址；例如 `:3478`，空则禁用 |
| `--advertise-stun` | 空 | 下发给新版客户端做公网地址发现的 STUN（`host:port`，单播 IPv4 或域名，逗号分隔，最多 4 个），用于本机 UDP 3478 被云安全组挡住等情况 |
| `--trust-source-ip` | `true` | Relay 是否能从 TCP 连接看到真实来源 IP；SNAT 后端设为 `false` |
| `--limits-file` | `$REMOTE_RELAY_LIMITS_FILE` | JSON 限流配置文件；未设置则使用安全默认值 |
| `--print-default-limits` | `false` | 输出完整默认限流 JSON 后退出 |
| `--latest-version` | relay 自身版本 | 下发给客户端的最新版本号；客户端版本更低时打印升级提示（只提示，不拒绝连接）。必须是 `v1.2.3` 这样的正式 tag，非正式构建的 relay 不下发。`none` 关闭 |
| `--download-url` | GitHub 该版本产物 | 升级提示里的 HTTPS 下载链接模板；建议把版本 tag 直接写入链接（例如 `v1.1.0`），只保留 `{os}`/`{arch}`/`{ext}` 占位符，配置者需确保最终 URL 可访问。
| `--release-page` | GitHub 该版本 Release 页 | 平台未知或该平台无发布产物时的兜底链接 |
| `--update-info-file` | 空 | 独立加载升级公告 JSON 文件；relay 每 5 秒检查元数据，文件变更后重新解析，删除文件时恢复启动时配置。 |
| `--sha256` | 空 | 客户端产物的 sha256（64 位十六进制）。配合 `--auto-update` 下发，供客户端自升级下载后校验；多平台发布用 update-info 文件的 `sha256_by_platform`。与 `--latest-version none`（或非正式构建又没显式给 `--latest-version`）同用时不会下发任何版本：relay 照常启动，只在日志里打一条说明原因的告警 |
| `--auto-update` | `false` | 声明允许客户端自升级（同时下发 `sha256` 与能力位）。客户端还要本地开 `--self-update` 才会下载，二者都满足才生效。缺 `--sha256` 时启动失败；只有「最终不会下发任何版本」的两种组合降级为告警——让整台 relay 起不来会让所有客户端都连不上。`sha256` 本身格式非法时始终启动失败 |
| `--directory-url` | 空 | 节点模式：签名节点列表的 https 地址（官方列表是 `https://relay-list.ifly.qzz.io/v1/directory`）。relay 按自己 TLS 证书的指纹在列表里认出自己，发以本节点前缀开头的协助码、执行管理员设的节点状态，并把列表转发给新客户端。要求 TLS 和 `--state-dir`，不能与 `--no-auth` 同用。入网流程见[部署说明](docs/DEPLOYMENT.md#节点模式加入节点列表) |
| `--directory-refresh` | `5m` | 节点模式拉取列表的间隔（不小于 `1m`）；拉不到时继续用手里那份，直到它过期 |
| `--no-auth` | `false` | 固定码无鉴权模式，仅限完全可信私网 |
| `--plain` | `false` | 非 TLS 模式（仅开发测试） |
| `--gen-certs` | `false` | 生成自签证书后退出 |
| `--certs-dir` | `./certs` | 证书目录（未指定 cert/key 时自动在此生成自签证书） |
| `--version` | `false` | 显示版本 |

新版客户端通过能力位声明可直接显示结构化升级提示。1.0.0 之前的客户端（包括 0.0.7）会把兼容提示附加到已有的对端标识字段：share 使用 SessionReady.PeerHost，help 使用 JoinResponse.PeerHost；这些字段会被 0.0.7 CLI 打印。已发布的 1.x 客户端即使没有新能力位，也保留原始对端标识，避免重复提示。

Relay 的来源 IP 判断、完整限流参数、默认值依据、公共 STUN 行为和部署监控方法见 [Relay 来源 IP、限流与监控指南](docs/RELAY_LIMITS.md)。

#### IP 黑名单

relay 内置 IP 黑名单，**默认开启**，不需要额外配置；它只按异常行为计分，正常连接、重连和各类限流拒绝都不计分：

| 异常行为 | 分值 |
|------|------|
| 往 TLS 端口发非 TLS 数据或畸形 TLS 记录 | 1 |
| 帧不是合法 JSON、register/join 解码失败、单行超长 | 2 |
| 协议状态违规（重复注册、注册前发业务消息） | 2 |
| 尚未注册/加入就发未知消息类型 | 1 |
| 协助码错误、过期或会话不存在导致 join 失败 | 1 |
| 单条连接 join 失败次数超限被断开 | 5 |

10 分钟内累计满 20 分即自动封禁：首次 1 小时，再犯依次翻倍，最长 24 小时；7 天没有再被封则次数清零。IPv4 按单个地址计，IPv6 按 /64 计。自动封禁不断开已有连接，只拒绝新连接；被拒的新版客户端会提示「访问受限，请联系管理员。」。同一出口 IP 下的其他用户也会一起被拒，所以办公网出口这类共享 IP 建议加入放行名单。

**按设备计分**：上表最后两项（协助码错误导致的 join 失败、单连接失败超限）能认出是哪台设备时记到设备上，按同样的阈值和时长封这一台设备，同一出口下的其他设备照常使用。新版 help 加入时带上设备标识，它由本机持久 ClientID 和该 relay 的证书指纹单向哈希得到（不发 ClientID 本身，它能用来接管同一台机器上 share 的会话；每个 relay 收到的值都不同。明文连接（`--plain`，仅开发测试）没有证书指纹，这台机器发给所有明文 relay 的值都一样，而且是明文传输：能看到流量的人可以拿它冒名制造失败，让这台设备被封）；旧版 help 没有，就按「身份串 + 来源地址」算一台设备；两者都没有仍记到 IP。被封设备再加入会直接收到「访问受限，请联系管理员。」并被断开，不影响它作为被协助端注册。设备标识是客户端自报的，可以伪造，所以已识别设备的失败每 5 次仍给来源 IP 记 1 分：不停更换标识的爆破约 100 次后照样封掉来源 IP。放行名单里的来源不按设备计分，也不按设备拦截。设备名单与 IP 名单共用开关和参数，文件由 `--blocklist-db` 派生（`blocklist.json` 对应 `blocklist-devices.json`），里面只存 `dev-` 开头的派生键，不存原始 ClientID。

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--blocklist-enabled` | `true` | 总开关；`--trust-source-ip=false` 时强制关闭（源 IP 不可信，封一个等于封全部） |
| `--blocklist-db` | `~/.remote_assist_relay_default_blocklist.json` | 封禁名单文件（权限 0600），重启后封禁仍然有效；设备名单和每次封禁的记录写在同目录的 `*-devices.json`、`*-records.json`（如 `blocklist.json` 对应 `blocklist-devices.json`、`blocklist-records.json`）。显式传空（`--blocklist-db=`）为纯内存模式。同一台机器跑多个 relay 时给每个实例指定不同文件 |
| `--blocklist-allow` | 空 | 放行名单：逗号分隔的 IP 或 CIDR（如 `203.0.113.7,198.51.100.0/24,2001:db8::/48`），命中的来源不计分、不被拒绝；启动时自动解除范围内已有的封禁。最多 256 条，不接受 `/0`。修改后需重启 relay |
| `--blocklist-threshold` | `20` | 窗口内触发自动封禁的分值 |
| `--blocklist-window` | `10m` | 计分滑动窗口 |
| `--blocklist-ban-base` | `1h` | 首次自动封禁时长，再犯翻倍 |
| `--blocklist-ban-max` | `24h` | 自动封禁时长上限 |
| `--blocklist-offense-decay` | `168h` | 多久没有再被封就清零再犯次数 |
| `--blocklist-unban-grace` | `24h` | 解除封禁后多长时间内不再自动封禁 |
| `--blocklist-max-tracked` | `4096` | 内存中跟踪的来源上限（64–8192） |

时长类参数都不能小于 `1m`。封禁、到期解除、放行解除都会写入 `--audit` 审计日志（事件 `ip_banned`、`ip_ban_expired`、`ip_unbanned` 等，含 IP、时长、分值和操作人；设备对应 `device_banned`、`device_ban_expired` 等，含设备键，自动封禁的 `device_banned` 另带触发时的来源地址 `via`）；每次封禁的起止时间和触发原因另存于封禁记录文件。

误封时把该地址加入 `--blocklist-allow` 后重启 relay：启动时会解除它的封禁并写审计日志（操作人记为 `config`）。误封设备时同样可以把它的来源地址加入放行名单（审计日志里的 `via`），或者等封禁到期。注意重启会让在线的 share 断开重连，未设置 `--state-dir` 时它们会换新协助码。Windows 服务的封禁名单默认在 `C:\ProgramData\RemoteAssistRelay\blocklist.json`，可在 `config.json` 中用 `blocklist_enabled`、`blocklist_db` 调整。

Windows 下直接双击无参数的 relay 会打开服务管理菜单。也可以使用非交互命令安装和管理原生 Windows 服务：

```powershell
remote-assist-relay-windows-amd64.exe service install
remote-assist-relay-windows-amd64.exe service start
remote-assist-relay-windows-amd64.exe service status
remote-assist-relay-windows-amd64.exe service stop
remote-assist-relay-windows-amd64.exe service uninstall
```

服务程序安装到 `C:\Program Files\RemoteAssistRelay`，配置、证书和审计文件位于 `C:\ProgramData\RemoteAssistRelay`，运行日志写入 Windows Application Event Log。服务模式、配置格式、权限和卸载行为见 [Windows Relay 服务部署](docs/WINDOWS_RELAY_SERVICE.md)。原有前台参数保持兼容；显式使用 `run` 可避免与服务管理命令混淆：

```powershell
remote-assist-relay-windows-amd64.exe run --listen :8443 --ttl 1h
```

### remote share — 被协助模式

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--server` | 按节点列表自动选 | 中转服务器地址（也可用环境变量 `REMOTE_RELAY_SERVER` 覆盖）。写了就只连这一台；不写时按节点列表自动选节点，见上方「默认 relay、节点列表与自建」 |
| `--insecure` | `true` | 跳过 TLS 校验（自签 relay 用；对接受信 CA relay 改 `false`） |
| `--ca` | - | CA 证书文件 |
| `--trust-new-cert` | `false` | 接受与首次连接时不一致的 relay 证书指纹并重新记录（relay 确实换了证书时用） |
| `--ssh` | `127.0.0.1:22` | 本地 SSH 地址（SSH 隧道模式） |
| `--new-instance` | `false` | 额外启动独立 share；生成新协助码且不影响默认实例 |
| `--p2p` | `auto` | P2P 模式：`disabled` / `auto` / `required` |
| `--stun` | - | P2P 与 UDP 中继兜底用的 STUN（默认同 relay 的 :3478）；relay 下发的与内置公共 STUN 会同时探测，谁先应答用谁 |
| `--bind-ip` | - | 指定 UDP 绑定 IP（绕过 TUN 代理自动探测） |
| `--standalone` | `false` | 进程内启动 relay 并监听 `--standalone-listen`，LAN 直连场景 |
| `--standalone-listen` | `:8443` | standalone relay 监听地址 |
| `--code-file` | - | 注册后把协助码+有效期以 JSON 原子写到该文件（供宿主程序读取） |
| `--log-file` | `auto` | 状态输出和日志另写一份到文件，协助码打码成 `********`：`auto` 写到 `<临时目录>/remote-assist-<用户>/share-<pid>.log`（5 MB 轮转，启动时删除 7 天前的旧文件），`off` 关闭，也可以写文件路径。也可用环境变量 `REMOTE_ASSIST_LOG` 设置，命令行优先 |
| `--root` | - | 可选：把文件工具限制在该子树（未设 = 不限制）。防手滑，非安全边界 |
| `--allow-exec` | - | exec 命令白名单（逗号分隔，空=仅受黑名单约束） |
| `--allow-pty` | false | 开启真终端（PTY）；默认关闭，因为 shell 能绕过 `--allow-exec`、`--deny-exec` 与 `--root` |
| `--deny-exec` | `rm,shutdown,reboot,mkfs,dd` | exec 命令黑名单 |
| `--elevate` | `false` | Windows：启动时经 UAC 请求管理员权限 |
| `--unsafe-exec` | `false` | **危险**：关闭 exec 黑/白名单，任意命令可跑（启动有 5 秒红色确认倒计时）。不影响 `--root` |
| `--self-update` | `off` | 自升级档位：`off`、`stage`（下载校验并装好，下次启动用新版，不退出）、`auto`（没有协助会话时换文件并重启自身）。需要 relay 开 `--auto-update` 并给出校验和 |
| `--plain` | `false` | 非 TLS（仅开发） |

### remote help — 协助模式

| 选项 | 默认值 | 说明 |
|------|--------|------|
| `--server` | 按协助码找节点 | 中转服务器地址（可用 `REMOTE_RELAY_SERVER` 覆盖）。写了就只连这一台；不写时按协助码的第一位在节点列表里找发码的节点 |
| `--code` | - | 协助码（SSH/直连模式必填；MCP bootstrap 模式留空，由 `connect` 工具提供） |
| `--insecure` | `true` | 跳过 TLS 校验（同 share） |
| `--ca` | - | CA 证书文件 |
| `--trust-new-cert` | `false` | 同 share |
| `--listen` | `127.0.0.1:2222` | 本地监听地址（SSH 隧道模式） |
| `--p2p` | `auto` | P2P 模式：`disabled` / `auto` / `required` |
| `--stun` | - | 同 share |
| `--bind-ip` | - | 指定 UDP 绑定 IP |
| `--mcp-stdio` | `false` | 作为 MCP stdio server 运行（供任何支持 MCP 的 AI agent） |
| `--legacy-ssh` | `false` | 强制传统 SSH 隧道模式（不加 `--mcp-stdio` 时即此模式） |
| `--log-file` | `auto` | 同 share（文件名 `help-<pid>.log`）；`--mcp-stdio` 下日志路径只打到 stderr，工具响应内容不进文件 |
| `--self-update` | `off` | 同 share，但 help 只装不切（下载校验后装好、下次启动生效）；替换正在运行的协助进程会断开 SSH/MCP 会话 |
| `--plain` | `false` | 非 TLS（仅开发） |

## MCP 工具一览（21 个）

| 工具 | 说明 |
|------|------|
| `connect` | 用协助码与远端配对，必须先调用；可选 `server=` 覆盖 relay 地址（用于 standalone/LAN） |
| `exec` | 远端按 argv 运行命令（不过 shell）；`detach=true` 后台启动并立即返回 `pid` 与 `log_path`（之后用 `tail_log` 看输出、`process_kill` 结束） |
| `read_file` / `write_file` | 读 / 写远端文件（设了 `--root` 则限于该子树；单次最多 1 MiB） |
| `list_dir` / `stat` / `glob` / `grep` | 远端文件系统探索 |
| `process_list` | 列远端进程；`stats=true` 还会采样每进程 CPU%/内存（含 NVIDIA 显存），结果带 `self_pid`（share 自身 PID） |
| `process_kill` | 按 PID 结束远端进程（Windows `taskkill`、POSIX `kill`）；尽力而为，失败时带回工具原话 |
| `tail_log` | 读远端日志末尾 N 行 |
| `upload_file` | 把本地文件分块（512 KiB）推送到远端 —— DLL/EXE/zip 等二进制 |
| `download_file` | 把远端文件分块拉到本地 —— crash dump / 日志归档等 |
| `screen_capture` | 截屏返回 JPEG（需 share 带 `--enable-desktop`）；支持 `region`（归一化 x/y/w/h）或 `window`（`list_windows` 的 id）只截局部，默认 q80 |
| `input` | 注入鼠标键盘（需 `--enable-desktop`）；坐标归一化 0..1，带 `region` 时相对该裁剪区域；长文本/多行/中文在 Windows 走剪贴板粘贴并恢复原剪贴板 |
| `list_windows` / `focus_window` | 枚举可见顶层窗口 / 把窗口切到前台（Windows 与 Linux X11）；锁屏或无头时结果带 `env` |
| `pty_open` / `pty_write` / `pty_resize` / `pty_close` | 真终端（PTY / ConPTY），默认关闭，需 share 带 `--allow-pty` |

`upload_file` / `download_file` 为 host 端复合工具，内部循环调用 `write_file` / `read_file`，share 端零改动。

想让 AI Agent 自动按最佳实践用这些工具，可运行 `remote skill install`：会把 `SKILL.md` 装到
`~/.claude/skills/remote-assist-debug/` 与 `~/.agents/skills/remote-assist-debug/`，并打印 MCP 配置片段。

## 安全特性

- relay 链路 TLS（自签或受信 CA）；`--insecure` 控制是否校验。跳过校验时退化为 TOFU 指纹钉扎（`~/.remote_assist_known_hosts`），把中间人窗口从「永远」压到「仅首次连接」；回环地址不钉扎。
- MCP 工具通道以协助码派生 session key（HKDF-SHA256）做 XChaCha20-Poly1305 AEAD：relay 之外的网络路径看不到、也改不了工具内容。
- **relay 是可信边界，不是不可信的管道**。协助码由 relay 生成，握手双方的 nonce 也经它转发 —— 派生会话密钥的全部输入在 relay 侧都看得到。因此控制了 relay 进程的人可以自行推导密钥，解密、伪造活动会话的工具数据。AEAD 挡得住 relay 的普通转发逻辑误读误改，挡不住失陷的 relay。结论：**只用自己部署、自己信得过的 relay**；局域网用 `--standalone` 时 relay 就跑在 share 进程里，没有第三方。详见 [docs/security/SECURITY_SR005_TRUST_MODEL.md](docs/security/SECURITY_SR005_TRUST_MODEL.md)。
- 工具通道协议 v2 在 AEAD 之上补了三件事（**与 v1 不兼容**，见下）：
  - **AAD 绑定明文字段**：`tool` / `id` / `deadline_ms`、响应的 `ok` / `error_code` / `error_msg`、流帧的 `seq` / `stream` 都是外层明文。它们进 AAD 之后，把一条捕获的密文改挂到别的工具（比如把 `read_file` 的参数挂到 `write_file`，让远端把文件截断成 0 字节）、改 ID、改超时、把成功翻成失败、把流帧重排或跨流投递，全部会解密失败。
  - **每条响应都要加封**（包括结果为空的错误响应），接收侧先验真再看 `ok`。否则中间人只要把一次成功的 `read_file` 的 `result` 清空，调用方就会拿到「空结果 + 成功」—— AI 会据此得出「这个文件是空的」，而它没有任何别的办法察觉。
  - **握手后 args 必须是密文**：包括「没有参数」的调用，host 也封一个 `{}`。此前的判据是「有 args 才解密」，等于留了后门 —— 发一条不带 args 的 `tool_req{tool:"process_list"}` 就能绕过全部解密直接触发远端执行。现在没有合法密文一律在 Dispatch 之前拒掉。
  - **抗重放**：nonce 由发送方给，AAD 挡得住改字段却挡不住原样重放。接收侧按调用 ID 做 1024 位滑动窗口去重（语义同 IPsec），重放返回 `replayed`。窗口每把 key 一份，重新握手时重置，P2P 热升级（不换 key）时保留。
- P2P 打洞包带协助码派生的 HMAC，并绑定发送方身份：只知道 sessionID（打洞时会主动喷洒到对端公网 IP 的一批端口上，本就不是秘密）伪造不出打洞包，也无法把自己冒充成对端。
- **兼容性：默认不与旧版（0.0.x）互通，需要时用 `--min-proto=1` 显式放宽。**
  - 工具通道版本号在 ToolHello/ToolHelloAck 里协商：双方各自通告支持的版本集，取交集里最高的一个。`0.0.1`~`0.0.9` 是 v1，`1.0.0` 起是 v2。
  - **默认拒绝降级**。允许自动降级的话，不可信的 relay 只要从 Hello 里删掉 `versions` 字段，就能把两个 v2 端悄悄打回 v1，白拿一条没有 AAD、没有抗重放的通道，而且事后无从察觉。所以放宽必须是用户的显式决定。
  - 遇到旧版时握手会失败，并给出可操作的提示（而不是一句 `unsupported tool protocol version`）。**参数永远加在新版本那一端** —— 旧版根本没有这个旗标：
    - 新版 help 连旧版 share → 在 **help 端**放宽，三种入口任选其一：
      - 命令行：加 `--min-proto=1` 重启（命令行模式遇到旧版时直接中止，不会自动降级）；
      - MCP（AI agent）：**不用重启 MCP，也不用改配置**。`connect` 被拒时报错会提示 AI 先向用户说明风险、取得同意，再在当前会话里调用 `connect(code, min_proto="1")` 重试。这个参数只对这一次连接生效（含传输中断后的自动重连），并覆盖启动参数 `--min-proto`。它只是下限：已有的 v2 会话满足它，重复带上不会断开重连；
      - GUI：勾选连接栏的「兼容旧版」后重新连接。断线自动重连会沿用这个设置；通过 GUI 把对端升级成功后会自动取消勾选，恢复默认的不降级。
    - 旧版 help 连新版 share → 在 **share 端**加 `--min-proto=1`（提示会同时打在 share 本机和旧 help 的终端上）。
  - 降级到 v1 后，MCP `connect` 的返回结果会带上 `proto_version:"1"` 和 `warning`，GUI 终端会打出警告，连接详情里的「工具协议」一栏也会标明处于兼容模式。正常连接时 `proto_version` 为 `"2"`。
  - 放宽只是降低下限，不是强制降级：两端都支持 v2 时仍然谈成 v2。真的降到 v1 时两端都会打印醒目告警，因为那意味着 AAD 绑定、强制密文参数、抗重放三项一起关掉了。
  - **与 0.0.x 互通时没有 P2P 直连，全程走中转**：协商到 v1 后新端不再发任何打洞包、也不会把流量切到隧道。原因是打洞认证只能单向生效——我们会拒绝旧版不带 MAC 的包，但旧版只比对 `session_id`、压根不认识 `mac` 字段，会照单全收我们的包并**单方面**认定 P2P 已通，然后把流量送进一条我们这边根本没建起来的隧道。不发包是唯一能让两端状态保持一致的做法。
    - 需要说明的是：share 侧的地址通告可能在工具握手之前就发出去了（`advertiseAddr` 在 `mgr.Start()` 内部，而握手要等 `SessionReady` 之后才到），所以旧对端仍可能自行打洞、空等到它自己超时。这部分浪费在对端、我们改不动它的代码；要彻底免掉就得推迟 P2P 启动，但握手到达前分不清这是工具会话还是 SSH 会话，推迟会让 SSH 的 P2P 一起失效。**不会**因此出现黑洞：新端始终不回包、也不切隧道。
    - `--p2p=required` 下两端都立刻报错说明原因（而不是干等打洞超时）。share 侧在**握手阶段**就回一条带理由的拒绝——"对端太旧"也是一种 P2P 失败，而用户已明确表示不接受中转，这个会话从一开始就不成立；先 Accept 再掐断的话，对端只看得到"握手成功 → tunnel_lost → 重连"的无理由循环。0.0.x 会把拒绝理由原样打印出来。
  - 即便开了 `--min-proto=1`，两个**都支持 v2** 的新端之间仍不会被降级：应答方的 `versions` 是它"我支持什么"的证词，若双方都能用更高版本却谈成了低版本，说明提议在途中被改过，发起方据此拒绝握手。真正的 0.0.x 不发这个字段，不受影响。
  - 打洞校验本身**不随 `--min-proto=1` 放开** —— 认证要是能被"自称是旧版"绕过，它就等于不存在。兼容模式下是功能降级，认证不降级。
- 协助码：安全随机生成（54 字符集 × 10 位，去除易混淆字符），默认 30 分钟过期。
- **信任边界是协助码**：share 由本机用户主动发起，码交给谁，就等于把这台机器交给谁。`--root` / exec 名单是防手滑的护栏，不是对抗恶意方的边界 —— exec 可跑任意程序，一句 `sh -c 'cp /etc/passwd <root>/'` 即可绕过 `--root`。需要真隔离请在进程外面套（容器 / 专用低权限账号）。
- relay 服务端加固：全局 + 每 IP 连接数上限、读/写超时、单消息大小上限。
- 完整审计日志。

## 与类似工具对比

| 特性 | 本工具 | frp | ZeroTier | ngrok |
|------|--------|-----|----------|-------|
| **核心功能** | SSH/MCP 远程协助 | 反向代理 | 虚拟局域网 | 内网穿透 |
| **使用场景** | 临时协助 / 远程调试 | 长期服务暴露 | 组建虚拟网络 | 临时公网访问 |
| **配置复杂度** | 极低（一个协助码） | 中等 | 中等 | 低 |
| **自建服务** | ✅ 支持 | ✅ 支持 | ❌（有自托管版） | ❌ 依赖官方 |
| **连接方式** | Relay / P2P / LAN 直连 | 仅 Relay | P2P 优先 | 仅 Relay |
| **单次使用** | ✅ 专为临时设计 | ❌ 偏长期 | ❌ 偏长期 | ✅ 临时 |
| **AI 集成** | ✅ MCP（任何支持 MCP 的 agent） | ❌ | ❌ | ❌ |

## 本工具的优势

1. **极简** —— `share` 生成码，`help` / AI agent 用码连接，两步搞定。
2. **协助码过期** —— 默认 30 分钟自动失效。
3. **三种连接** —— 公网中转、LAN 直连、P2P 直连按场景自动选择。
4. **完全自托管** —— 数据自己掌控。
5. **AI 原生** —— 标准 MCP server，挂到 Claude Code、Codex、豆包等任何支持 MCP 的 agent 上当远程调试工具。

## 许可证

[MIT](LICENSE)
