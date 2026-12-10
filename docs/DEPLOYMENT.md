# 部署与测试说明

本文使用占位符描述 relay 和客户端的部署流程。把 `<relay-host>`、`<relay-port>`、`<code>` 和文件路径替换成实际值；示例不会假设某台服务器已经在线。

## 构建产物

运行 `scripts\build.bat`（Windows）或 `scripts/build.sh`（Linux/macOS），产物位于 `bin/`：

- `remote-assist-relay-<os>-<arch>`：relay 服务端。正式发布时由独立仓库
  [kegechen/remote-assist-relay](https://github.com/kegechen/remote-assist-relay) 构建，
  从它的 Release 下载；下面的本地构建脚本产出的是同一种产物，供自测用；
- `remote-assist-cli-<os>-<arch>`：share/help 客户端；
- Windows 文件名带 `.exe` 后缀。

也可以按 [构建和测试指南](BUILD_GUIDE.md) 手动构建。

## 部署 Linux relay

relay 默认使用 TLS；未指定证书时会在 `--certs-dir` 下自动生成自签证书。生产环境应使用受信证书，并让客户端显式启用证书校验。

```bash
mkdir -p /opt/remote-assist/{bin,certs,logs}

# 前台验证
/opt/remote-assist/bin/remote-assist-relay-linux-amd64 run \
  --listen :8443 \
  --certs-dir /opt/remote-assist/certs \
  --audit /opt/remote-assist/logs/audit.jsonl

# 后台运行（证书已准备好时也可加 --cert 和 --key）
nohup /opt/remote-assist/bin/remote-assist-relay-linux-amd64 run \
  --listen :8443 \
  --certs-dir /opt/remote-assist/certs \
  --audit /opt/remote-assist/logs/audit.jsonl \
  > /opt/remote-assist/logs/relay.log 2>&1 &
echo $! > /opt/remote-assist/relay.pid
```

公网部署至少放行 TCP 8443；只有确实启用自建 STUN/UDP relay 时才放行 UDP 3478，并配置 `--stun :3478`。限流和来源 IP 设置见 [Relay 来源 IP、限流与监控指南](RELAY_LIMITS.md)。

如果本机 UDP 3478 对外不可达（例如云厂商安全组未放行 UDP、又改不了），用 `--advertise-stun host:port[,host:port...]`（Windows 服务配置为 `advertise_stun`；单播 IPv4 或域名，最多 4 个，客户端会丢弃的值启动时直接报错）让新版客户端改用别处可达的 STUN 发现公网地址，例如 `--advertise-stun 23.95.78.14:3478,stun.chat.bilibili.com:3478,stun.cloudflare.com:3478`。客户端会把它们与 relay:3478、内置公共 STUN 一起竞速，谁先应答用谁；UDP 中继兜底仍只走本机的 `--stun`。

**排障：确认 3478 到底通不通。** STUN 监听默认是关的（`DefaultSTUNAddr = ""`，帮助里的 `:3478` 只是示例），没加 `--stun :3478` 时 3478 上根本没有进程（UDP 无人监听时内核回 ICMP 端口不可达，Windows 上底层即 `WinError 10054`；Go 客户端日志里通常只表现为该候选 no-reply/超时）。加了 `--stun :3478` 后仍不通，按顺序查：

1. 进程是否真在听：`ss -ulpn | grep 3478`，日志里有没有 `STUN server listening on 0.0.0.0:3478`；
2. 云安全组/主机防火墙是否放行了 **3478/udp**。安全组通常按端口放行，临时监听一个没放行的随机 UDP 端口收不到包属预期，不能据此推断「UDP 整体被拦」；
3. 从外部发 STUN Binding Request（32 字节即可）看有没有应答，应答来自 3478 即通。

客户端日志里 `STUN: alternate NIC <网卡>: ... send-failed` 是**备选网卡**发不出去（例如 VirtualBox host-only 网卡没有默认路由），首选网卡照常 `answered via ...` 时属正常、可忽略；首选网卡先应答时这一行可能根本不会打印。首选网卡自己失败是 `STUN: preferred NIC ...`。`send-failed` 后面的 errno 文本可区分「没路由」与「被防火墙拦」。公网地址发现成功时若个别候选在竞速收尾前没应答，日志会以 `no answer on the NIC in use: ...` 点名；跨境公共 STUN 常在宽限期之后才回，不等于它挂了。

## 节点模式加入节点列表

节点模式让 relay 在官方签名的节点列表里登记自己，客户端不写 `--server` 时就能选到它，协助码首位也会变成该节点的前缀。开启前先准备好 TLS 证书（公网域名、有效期）、稳定地址和持久化目录；运营者把证书公钥和节点信息提交给管理员，不要把私钥发给任何人。

```bash
# 生成入网申请（name/operator 不能有空格、不写个人信息）
remote-assist-relay-linux-amd64 node-request \
  --cert <cert> --key <key> --name N --operator O \
  --tcp <relay-host>:8443 --out node-request.json

# 节点模式运行：按 TLS 证书指纹在列表里认出自己，发以本节点前缀开头的协助码
remote-assist-relay-linux-amd64 run \
  --listen :8443 --cert <cert> --key <key> --state-dir /opt/remote-assist/state \
  --directory-url https://relay-list.ifly.qzz.io/v1/directory \
  --directory-refresh 5m
```

要求 TLS、持久化 `--state-dir`、协助码长度 12（默认值），不能与 `--no-auth` 同用；`--directory-refresh` 不小于 `1m`。管理员用 `relay-admin sign-node` 签发节点证书后，把申请和证书通过管理页上传、设置状态（启用/排空/停用）并发布新的列表；列表发布成功后节点才会被新客户端选中。relay 拉不到列表时继续用手里验过签的那份，直到过期。

换证书的顺序：先把新证书传进管理页并发布列表，再重启 relay 用新证书。反过来先换 relay 会让列表里的指纹对不上，自动模式的客户端会跳过这个地址。节点排空时不再接新的 share，已经在上面的会话不受影响；停用或移出列表后，没有协助端连着的 share 会自动迁到别的节点。

### 申请成为节点

适合长期在线、地址稳定的自建 relay。只是临时测试的 relay 不必入网：客户端显式写 `--server` 就能连。

**准备**

- relay 已正常运行，TCP 8443 能从公网访问（有 QUIC 的话同样放行对应 UDP 端口）；地址最好是域名。
- 开启 TLS，并把证书（`--cert/--key`，或 `--certs-dir` 里的 `server.crt`、`server.key`）固定下来：节点列表按证书**指纹**认节点，证书被删掉重新生成，指纹一变，列表里登记的就对不上了。
- 配置持久化的 `--state-dir`，协助码长度保持默认的 12。

**步骤**

1. 在 relay 所在机器上生成入网申请：

   ```bash
   remote-assist-relay-linux-amd64 node-request \
     --cert <cert> --key <key> \
     --name <节点名> --operator <运营者> [--region <地区>] \
     --tcp <relay-host>:8443 [--quic <relay-host>:8443] \
     --out node-request.json
   ```

   Windows 服务的证书目录写在 `config.json` 的 `certs_dir` 里，可以用 `--certs-dir <目录>` 代替 `--cert/--key`。名称、运营者、地区都不能有空格；它们和地址会向用户公开显示，不要写个人信息或内网信息。申请文件里只有证书公钥、这些节点信息，以及用私钥对它们做的签名，不含任何秘密，私钥始终留在原机器上；已存在的输出文件不会被覆盖。

2. 提交申请：在本仓库的 Issues 页新建一个 Issue，标题写「节点申请：<节点名>」，把 `node-request.json` 的内容贴进去，再补充运营者、所在地区和预期的在线时长。申请内容本来就是公开信息，可以直接贴。
3. 管理员核对申请。签发时 `relay-admin sign-node` 会实际连接申请里的地址，确认它出示的证书与申请里的一致，然后分配一个协助码前缀（单个字符）、签发节点证书（默认有效 1 年），上传并发布节点列表，最后在 Issue 里回复。
4. 收到回复后，按上面的 `run --directory-url ...` 以节点模式重启 relay。relay 拉到列表后用自己 TLS 证书的指纹找到自己，之后发出的协助码首位就是分配给你的前缀。找不到自己时 relay 不进入节点模式，照旧发全随机的协助码并在日志里警告：先检查正在使用的是不是申请时的那张证书。

节点的启用、排空、停用由管理员设置，见上文。

### 节点证书续期

节点入网涉及两张证书，到期的后果不同：

| | 节点证书 | relay 的 TLS 证书 |
|---|---|---|
| 谁签发 | 目录管理员（`relay-admin sign-node`） | 运营者自己（自签或 CA 签发） |
| 作用 | 决定节点在不在节点列表里 | relay 对外出示的证书 |
| 有效期 | 默认 1 年，**到期要续** | 由运营者决定 |
| 到期后 | 节点被客户端丢弃（见下） | 节点列表的校验只比对指纹，不看有效期 |

**续期步骤（TLS 证书不变，最常见）**，建议到期前至少 30 天开始：

1. 在 relay 所在机器上，用和上次入网相同的名称、运营者、地区和地址重新生成一份申请（命令同上），按上一节的方式把 `node-request.json` 发给管理员。
2. 管理员运行 `relay-admin sign-node --renew <前缀> [--official] node-request.json`（官方节点要带 `--official`，否则新证书不再是官方节点）。`--renew` 要求申请由该前缀最新那张证书的私钥签名，所以必须由节点运营者在原机器上生成；名称、运营者或地址与上次不同时，会单独提示管理员核对。
3. 管理员把新证书上传到节点列表管理页并发布。
4. TLS 证书没换，relay 不用重启，拉到新列表后生效。

**同时更换 TLS 证书**时顺序不能错，先上传、后切换：

1. 生成申请时，`--cert/--key` 指向新证书，并加 `--prev-cert <旧证书> --prev-key <旧私钥>` 指向 relay 此刻还在出示的旧证书，由旧私钥共签，证明换证书的人就是节点的持有者；这时 relay 仍用旧证书。
2. 管理员运行 `sign-node --renew <前缀>`，签出同时含新、旧两个指纹的证书，上传并发布。
3. 等客户端拿到新列表后，relay 再切换到新 TLS 证书。
4. 管理员用同一份申请再运行一次 `sign-node --renew <前缀>`，签出只含新指纹的证书，上传并发布。

**不续期会怎样**

- 节点证书到期后，客户端校验列表时会丢弃这个节点，自动模式不再选它。只丢这一个，列表里其他节点不受影响。
- relay 在列表里找不到自己，不再发带节点前缀的协助码，改发全随机的，并在日志里警告。
- 已经建好的会话不受影响，显式写 `--server` 直连的用户也不受影响。续期并重新发布后一切恢复。

不要为了"更新证书"删掉 `server.crt` 让 relay 重新生成：指纹一变，列表里登记的就对不上，节点会被客户端跳过。

## 扩展接口（本机工具）

relay 可以在本机回环地址上开一个扩展接口，供同一台机器上的外部工具读取会话快照、事件流与进程状态，或在维护窗口暂停新加入。默认关闭；不开启时 relay 不监听额外端口、不生成任何新文件，行为与没有这个功能时相同。接口、鉴权与事件格式见 [relay 扩展接口设计](design/specs/2026-11-29-relay-ext-api-design.md)。

```bash
remote-assist-relay-linux-amd64 run \
  --listen :8443 --certs-dir /opt/remote-assist/certs \
  --state-dir /opt/remote-assist/state \
  --ext-listen 127.0.0.1:18444
```

| 参数 | 默认 | 说明 |
|---|---|---|
| `--ext-listen` | 空（关闭） | 回环 IP 字面量加端口，如 `127.0.0.1:18444`、`[::1]:18444`，端口 1–65535。格式或端口错误时 relay 启动报错；主机不是回环 IP 字面量时扩展接口不开启、只记日志，relay 照常服务 |
| `--ext-key-file` | `<state-dir>/ext-api.key` | 共享密钥文件，不存在时自动生成；既没有 `--state-dir` 又没给它时扩展接口不开启 |
| `--ext-buffer-mb` | 8 | 事件内存缓冲上限，1–256 MiB |
| `--ext-spill-mb` | 256 | 事件落盘上限，0 为不落盘，否则 16–65536 MiB；落盘目录 `<state-dir>/ext-events`，没有 `--state-dir` 时事件只在内存里 |

- 外部工具用同一份密钥文件签名请求（Go 程序可直接用 `pkg/relayext`），密钥不在线路上传输。换密钥只需改写文件（64 个十六进制字符），relay 1 秒内生效，不用重启。
- Linux 上密钥文件的属主必须是运行 relay 的用户，属组最多只读、其他用户无任何权限（如 `0600`、`0640`），否则视为无效。要让另一个系统用户读取密钥时，用 `--ext-key-file` 把它放到单独的目录（如目录 `0750`、文件 `0640`，属组为该用户），事件目录仍留在 `0700` 的状态目录里。
- 端口被占用、密钥文件不合格、事件目录不可写都不会让 relay 退出：端口在后台重试，密钥问题导致所有请求被拒直到修好，事件退化为只在内存里；原因都写进日志。
- 启动日志先出现 `Extension API enabled on 127.0.0.1:18444`，开始监听后出现 `ext api listening on 127.0.0.1:18444`（端口被占用时是 `listen on … failed, retrying in background`）；`ss -ltnp | grep 18444` 应只看到回环地址。
- 同一台机器跑多个 relay 时，各自使用不同的 `--ext-listen` 端口与 `--state-dir`。
- 判断某个 relay 程序是否支持扩展接口：`--version` 输出的第二行是 `capabilities: relay-ext-capable`；不运行程序时，在程序文件里搜索字面量 `relay-ext-capable`。
- 回滚到不支持扩展接口的旧版本前，先从启动命令里去掉 `--ext-*` 参数（旧版本不认识它们，会启动失败）。状态目录里的 `ext-api.key` 与 `ext-events/` 旧版本不会读取，可以保留。Windows 服务配置的回滚见 [Windows Relay 服务部署](WINDOWS_RELAY_SERVICE.md#服务配置)。

## 连接测试

在被协助端运行 share：

```bash
remote-assist-cli-linux-amd64 share \
  --server <relay-host>:8443 \
  --insecure=false
```

程序显示协助码后，在协助端运行 help。默认 help 是 MCP 工具模式；要测试传统 SSH 隧道，显式加 `--legacy-ssh`：

```bash
remote-assist-cli-linux-amd64 help \
  --server <relay-host>:8443 \
  --code <code> \
  --legacy-ssh \
  --insecure=false
```

> `--server` 不是必填：省略它会按官方签名节点列表自动选 relay（拿不到列表时用内置公共 relay `23.95.78.14:8443`）。上面的写法用于连接自建 relay；使用自动模式时可删掉 `--server <relay-host>:8443`，并保留默认的 `--insecure`。

如果 relay 使用自签证书，开发测试可把两端的 `--insecure=false` 改为 `--insecure`。这会跳过 TLS 证书校验；公网生产环境应改用受信 CA 或 `--ca`，不要使用 `--plain`。

同一局域网没有外部 relay 时，可以让 share 内嵌 TLS relay：

```bash
remote-assist-cli-linux-amd64 share --standalone --standalone-listen :8443
remote-assist-cli-linux-amd64 help --server <share-lan-ip>:8443 --code <code> --p2p disabled
```

## Windows relay 服务

Windows 推荐安装原生服务：

```powershell
.\remote-assist-relay-windows-amd64.exe service install
.\remote-assist-relay-windows-amd64.exe service start
.\remote-assist-relay-windows-amd64.exe service status
```

服务配置、证书目录、Event Log、升级和卸载行为见 [Windows Relay 服务部署](WINDOWS_RELAY_SERVICE.md)。

## 文件和日志

Linux 示例目录结构：

```text
/opt/remote-assist/
├── bin/
│   ├── remote-assist-relay-linux-amd64
│   └── remote-assist-cli-linux-amd64
├── certs/
│   ├── server.crt
│   └── server.key
├── logs/
│   ├── relay.log
│   └── audit.jsonl
└── relay.pid
```

Windows 服务默认使用：

- 程序：`C:\Program Files\RemoteAssistRelay\relay.exe`；
- 配置、证书和审计日志：`C:\ProgramData\RemoteAssistRelay\`；
- 普通运行日志：Windows Application Event Log。

## 运维操作

查看 Linux relay：

```bash
ps -ef | grep remote-assist-relay
ss -ltnp | grep ':8443'
tail -f /opt/remote-assist/logs/relay.log
```

停止并重启：

```bash
kill "$(cat /opt/remote-assist/relay.pid)"
nohup /opt/remote-assist/bin/remote-assist-relay-linux-amd64 run \
  --listen :8443 \
  --certs-dir /opt/remote-assist/certs \
  --audit /opt/remote-assist/logs/audit.jsonl \
  > /opt/remote-assist/logs/relay.log 2>&1 &
echo $! > /opt/remote-assist/relay.pid
```

Windows 服务使用 `service stop`、`service start` 和 `service status`，不要在服务已监听同一端口时再启动前台 relay。

## 建议的验收流程

1. 检查 relay 监听 TCP 8443，确认启动日志没有证书或配置错误。
2. share 创建协助码，help 使用该码连接；传统 SSH 测试加 `--legacy-ssh`。
3. 测试一个过期协助码（默认 TTL 为 30 分钟）和一个无效协助码。
4. 断开网络后确认客户端退出或按预期重连，并检查 relay 审计日志。
5. 公网环境确认客户端使用 `--insecure=false` 或 `--ca`，没有使用 `--plain` 或 `--no-auth`。

## 故障排除

- **无法连接**：确认 DNS、TCP 8443、防火墙和 relay 进程；再检查客户端与 relay 的地址、端口是否一致。
- **证书错误**：开发环境可使用 `--insecure`；生产环境配置受信 CA 并使用 `--insecure=false` 或 `--ca <file>`。
- **协助码无效或过期**：重新运行 share 获取新码；默认码有效期为 30 分钟。
- **P2P 失败**：将 `--p2p auto` 保持为默认值，客户端会回落到 TCP relay；需要诊断时可暂时使用 `--p2p disabled`。
- **服务端限流**：查看 relay 的采样日志和 [RELAY_LIMITS.md](RELAY_LIMITS.md)，只在确认合法流量被误限后调整 rate/burst。
