# 远程桌面（`--enable-desktop`）三梯队演进总设计

- **日期**：2026-12-02
- **分支 / Worktree**：`feat/desktop-evolution`（`D:/src/rat-desktop-evolution`，基于 `master` `5f2b5af`）
- **状态**：待设计评审

---

## 1. 背景与总目标

`remote-assist-tool` 当前的远程桌面（`--enable-desktop`）采用纯 Go、零 cgo 单二进制实现，已具备 Windows DXGI+GDI、Linux X11 MIT-SHM+XDamage、macOS CoreGraphics 抓屏，以及 `since` 版本号、长轮询 `wait`、增量块 `delta`、Web 前端 1~3 并发流水线与 EMA 延迟自适应。

本演进计划吸收三个同类项目的成熟实践：
- **轻量化浏览器远控实践**：Wayland `wlr-screencopy`、XFixes 光标叠加、空闲降频+输入唤醒、`/dev/uinput` 锁屏可控、WebCodecs 浏览器直解、Keyboard Lock API、零重编码 MP4 封装；
- **跨平台投屏工程实践**：Linux XRender 服务端 GPU 缩放、硬编耗时滑动窗口熔断回落、码率/IDR 节流、清晰度梯子与迟滞防抖、Windows MFT 硬编封装；
- **远控协议架构实践**：媒体流与控制通道解耦、PLI 按需关键帧、键码精确映射。

### 硬约束（红线）
1. **单二进制与零外部运行依赖基线**：不引入 cgo 强制依赖；任何平台增强（XRender/XFixes/Wayland/硬编）不可用时必须**透明回落**到现有基线，不破坏编译与开箱即用体验。
2. **MCP 与旧版兼容**：
   - AI 使用的 MCP 工具 `screen_capture` 与 `input` 语义和参数保持完全兼容；
   - 新能力（推流、二进制帧、H.264）仅在两端握手/探针确认支持时启用，旧版 `share` 或旧版浏览器自动回落。
3. **安全与隐私边界**：
   - 保持 `--enable-desktop` 显式开启与首次桌面访问提示；
   - 被控端返回的尺寸、像素、帧大小在前端与本端一律有界校验（延续 `DESK_MAX_DIM`/`DESK_MAX_PIXELS` 防护）；
   - 所有源码、注释、测试、提交信息严格脱敏（不含个人信息、真实内网地址等）。
4. **交付质量门禁**：每个里程碑执行「设计确认 → RED 证明 → 实现 → 复审/修复循环 → 跨平台编译 + `-race` + 前端检查 → 本地提交」。

---

## 2. 里程碑规划（梯队 1 → 梯队 3）

### 梯队 1：纯 Go 零依赖、立竿见影

#### M1：Windows DXGI 脏区 `CaptureHint` + 跨平台输入唤醒
- **问题**：
  - `desktop_dxgi_windows.go` 未读取 `IDXGIOutputDuplication::GetFrameDirtyRects`，`DesktopOps.CaptureHint` 在 Windows 为 `nil`；
  - `desktop.go` 中无 `CaptureHint` 平台退化为 `desktopWaitPollNoHint`（50~200ms 轮询）+ 整帧分块哈希；
  - 用户通过 `input` 注入键鼠事件后，长轮询仍在等待下一个轮询周期，增加操控首帧延迟。
- **设计**：
  1. **DXGI 脏区提取**（`internal/agent/tools/desktop_dxgi_windows.go`）：
     - 在 `AcquireNextFrame` 成功后，读取 `frameInfo.TotalMetadataBufferSize`；
     - 若 > 0，调用 `GetFrameDirtyRects`（与 `GetFrameMoveRects`，若存在 move rect 则将其源/目标并入脏包围盒）合并出本次变化的 `dirty image.Rectangle`；
     - 复用写时复制/双缓冲语义，保证已发布给上层的 `*image.RGBA` 不被后续帧覆写；
     - 实现 `DesktopOps.CaptureHint`：静止帧（超时或仅光标移动且未合成变化）直接返回 `(prev, bounds, prev, image.Rectangle{}, nil)`；有变化时返回 `(cur, bounds, prev, dirtyRect, nil)`；首帧/设备重建/元数据异常返回 `prev=nil` 触发整帧哈希。
  2. **跨平台输入事件唤醒**（`internal/agent/tools/desktop.go`、`desktop_idle.go`）：
     - 新增轻量广播唤醒信号（例如带版本计数或 non-blocking channel 通知 `notifyDesktopInput()`）；
     - `input` 工具完成鼠标/键盘/文本注入后调用 `notifyDesktopInput()`；
     - `screen_capture` 的 `wait` 长轮询在 `select` 中监听该信号，立即重置退避间隔并触发一次即时检查，缩短「操作 → 画面反馈」延迟。
- **验收**：
  - 单元测试覆盖：脏矩形合并、move rect 并入、缓冲区扩容、无变化返回空 dirty、元数据失败安全退回全帧、输入唤醒打断空闲退避（先 RED 证明）；
  - `GOOS=windows/linux/darwin go build ./...` 与 Windows `-race` 通过。

#### M2：Linux X11 三项补强（XRender 缩放 + XFixes 光标 + 合成器动态降频）
- **问题**：
  - 4K 显示器下 X11 每次读回整屏 32MB 再由 Go CPU 缩放，耗时长；
  - X11 抓屏不含鼠标光标，协助时看不到光标形状与位置；
  - 开合成器（如 kwin/ukui-kwin）时 XDamage 可能每帧报整屏变化，导致静止画面也高频抓屏。
- **设计**：
  1. **XRender 服务端 GPU 缩放**（`internal/agent/tools/desktop_linux_xrender.go`）：
     - 利用已有依赖 `github.com/jezek/xgb/render`（零新依赖），检测 XRender >= 0.6；
     - 当 `DesktopOps` 收到目标宽度 `maxWidth < screenWidth` 时，在 X Server 侧创建目标尺寸 Pixmap + Picture，配置 bilinear transform 从 root Picture `Composite` 到目标 Pixmap，再用 MIT-SHM 读回缩小后的图像；
     - 任一步失败（扩展缺失、多屏偏移不匹配等）无缝回落现有整屏 SHM + CPU 缩放。
     - 为避免破坏现有 `DesktopOps.Capture` 签名，新增可选字段 `CaptureScaled func(display, maxWidth int) (...)` 或扩展 Hint 参数（保持兼容）。
  2. **XFixes 光标叠加**（`internal/agent/tools/desktop_linux_cursor.go`）：
     - 利用已有依赖 `github.com/jezek/xgb/xfixes` 查询 `GetCursorImage`（按 `CursorSerial` 缓存 ARGB 光标像素）；
     - 将预乘 alpha 光标按热点偏移绘制到抓屏图像副本上（支持缩放坐标换算，不污染常驻帧缓冲）。
  3. **合成器场景动态频率与输入联动**（`internal/agent/tools/desktop_linux_damage.go`）：
     - 若连续多帧 XDamage 均报告整屏面积且逐块哈希判定画面未变，自动标记为「合成器整屏 damage 模式」，进入低频检测（如 5fps）；
     - 收到 `notifyDesktopInput()` 或画面出现真实像素变化时立即恢复全速并保持活跃窗口（如 1.5s）。
- **验收**：
  - 纯 Go 逻辑单测覆盖：光标 alpha 混合与边界裁剪、缩放坐标换算、合成器退化检测与输入唤醒状态机；
  - `GOOS=linux go build ./...` + `go test -race` 通过。

#### M3：二进制服务端推流 + 媒体/控制解耦 + Web 前端体验升级
- **问题**：
  - Web GUI 每次取帧走 `/api/call`（HTTP POST → JSON → MCP `screen_capture` → Base64 JPEG → JSON），既有 RTT 限制又有 33% Base64 膨胀；
  - 全屏时 `Alt+Tab`、`Win` 等系统键被本地拦截，且缺少一键锁屏与强制全帧刷新。
- **设计**：
  1. **被控端 `desktop_stream` 流式工具**（`internal/agent/tools/desktop_stream.go`、`internal/agent/agent.go`）：
     - 复用项目已有 `StreamChunk`（`CallToolStream`）基础设施，不改动 relay 协议；
     - 新增工具 `desktop_stream`，参数含 `display`, `max_width`, `quality`, `max_fps`, `codec`（M3 固定 `"jpeg"`，为 M7 `"h264"` 预留）；
     - 被控端按帧率上限与画面变化主动推送二进制帧头 + 裸 JPEG/Delta 字节（帧头采用紧凑固定二进制格式：magic/version/flags/seq/canvasW/canvasH/x/y/w/h/screenW/screenH/displays/procMs/payloadLen），静止不发帧，定期发心跳/unchanged；
     - 支持运行期参数调整（通过轻量控制调用或重开流）与强制关键帧/全帧刷新（`keyframe`）；
     - **流控防积压**：通道拥塞/写阻塞时丢弃中间待发帧，只保留最新状态，防止延迟雪崩。
  2. **协议二进制通道优化（可选协商）**：
     - 在本地 GUI Server → 浏览器 之间使用**裸二进制 HTTP 分帧流**（`POST /api/desktop/stream`，`application/octet-stream`，`[4字节长度][帧头+裸JPEG]`），彻底消除 GUI↔浏览器侧的 Base64 编解码；
     - `share` ↔ `help` 侧先复用 `StreamChunk` 保证 100% 兼容现有会话加密与路由（并在 M3 中评估是否通过 `Hello.Capabilities` 增加免 Base64 的二进制 chunk 帧类型，严格保持旧端兼容）。
  3. **媒体与控制解耦**：
     - `desktop_stream` 独立 goroutine 推流；`input` 走独立 `/api/call` 且不等待抓屏锁（仅在注入完成后发非阻塞唤醒信号），确保大帧传输不阻塞键盘/鼠标点击。
  4. **Web 前端体验升级**（`internal/gui/assets/assets.go`、`internal/gui/desktop_stream.go`）：
     - 打开远程桌面时优先尝试 `/api/desktop/stream`，若被控端是旧版（返回未知工具错误）自动无感回落现有 `screen_capture` 流水线；
     - 全屏模式调用 `navigator.keyboard.lock([...])`（不支持的浏览器静默降级）；
     - 工具栏新增「强制刷新全帧」与「锁屏」（按对端 OS 发送 Win+L / Super+L / Ctrl+Cmd+Q，带确认或显式按钮）。
- **验收**：
  - 端到端单元测试（mock `CallToolStream` + `httptest`）：二进制帧解包、畸形帧/超界尺寸拒绝、拥塞丢帧、旧版自动回落；
  - `node tests/frontend/check_gui_assets.js` 与 `assets_pagejs_test.go` 通过。

---

### 梯队 2：平台覆盖与现代采集升级

#### M4：Linux Wayland 采集（`wlr-screencopy`）+ `/dev/uinput` 注入 + 会话动态自愈
- **问题**：
  - deepin 25 (treeland)、Kylin/Ubuntu Wayland 环境下 `XDG_SESSION_TYPE=wayland` 直接报错。
- **设计**：
  1. **纯 Go Wayland Wire Client**（`internal/agent/tools/desktop_linux_wayland.go`）：
     - 直接通过 `net.DialUnix` 连接 `$XDG_RUNTIME_DIR/$WAYLAND_DISPLAY`，实现最小 Wayland 协议编解码（`wl_display`, `wl_registry`, `wl_output`, `wl_shm`, `wl_shm_pool`, `wl_buffer` + `zwlr_screencopy_manager_v1` / `zwlr_screencopy_frame_v1`）；
     - 优先使用 `copy_with_damage` 获取精确脏区并回填 `CaptureHint`；支持 `XRGB8888`/`ARGB8888`/`BGRX8888` 像素格式；
     - 若合成器不支持 `wlr-screencopy`（如纯 GNOME Mutter），返回明确、可操作的提示信息（而不是模糊的 X11 连接失败）。
  2. **`/dev/uinput` 键鼠注入**（`internal/agent/tools/desktop_linux_uinput.go`）：
     - 纯 Go `ioctl` 创建虚拟绝对坐标指针（`EV_ABS` `ABS_X`/`ABS_Y`）与虚拟键盘（`EV_KEY`），复用/对齐标准 Linux evdev keycode 映射；
     - 无 `/dev/uinput` 权限时给出明确提示（如加入 `input` 组或 udev 规则）。
  3. **会话动态探测与自愈**：
     - 将 Linux 后端抽象为可热切换的 `linuxSessionBackend`（X11 / Wayland），当连接断开或新桌面流启动时重新探测 `WAYLAND_DISPLAY`/`DISPLAY`，支持注销、切换会话、重登后自动恢复。
- **验收**：
  - 构造内存 Unix socket 伪 Wayland 合成器单测：完整覆盖 registry 绑定、screencopy 帧与 damage 回调、像素格式转换、断线重建；
  - `uinput` 键码映射与绝对坐标归一化单测；`GOOS=linux go build ./...` 通过。

#### M5：macOS 现代抓屏升级（`ScreenCaptureKit` / `CGDisplayStream`）
- **问题**：
  - `CGDisplayCreateImage` 在 macOS 15+ 已标记废弃且每帧整屏拷贝，无变化通知。
- **设计**：
  - 在保持纯 Go（`purego`，无 cgo）约束下，优先评估并实现基于 `CGDisplayStream`（或 ObjC runtime + `ScreenCaptureKit`）的事件驱动帧采集与脏区矩形（`CGDisplayStreamUpdateGetRects`）接入 `CaptureHint`；
  - 若系统版本不支持或权限/初始化失败，自动透明回落现有 `CGDisplayCreateImage` 路径，并保留详细诊断日志。
- **验收**：
  - 逻辑层（坐标/Retina 缩放/脏区合并/回落策略）可在非 macOS 平台通过独立 `_logic.go` 单测验证；
  - `GOOS=darwin go build ./...` 编译通过。

---

### 梯队 3：视频流级大跨步（H.264 + WebCodecs）

#### M6：视频编码抽象、平台硬编后端、熔断回落与自适应策略
- **设计**：
  1. **编码器抽象**（`internal/agent/tools/video_encoder.go`）：
     - 统一接口 `VideoEncoder`：`Encode(rgba *image.RGBA, forceIDR bool) (nal []byte, isKey bool, err error)`、`Reconfigure(w, h, bitrateBps, fps int)`、`Close()`；
     - 输出 Annex-B H.264 码流（关键帧前必带 SPS+PPS，便于 WebCodecs 直接解码与 MP4 封装）。
  2. **平台硬编探测（零硬依赖，按需启用）**：
     - **Windows**：纯 Go COM vtable 调用 Media Foundation H.264 MFT（优先硬件 MFT，备选系统自带软件 H.264 MFT，Windows 10/11 系统内置，零外部 DLL）；
     - **macOS**：`purego` 调用 `VideoToolbox`（`VTCompressionSession`）硬件 H.264；
     - **Linux**：探测可用硬件/系统编码管线（如系统已安装 `ffmpeg`+VA-API/libx264 作为可选子进程编码器，无则直接回落 JPEG/Delta，严格不强依赖外部安装）。
  3. **硬编耗时熔断与节流**（借鉴投屏工程实践）：
     - 滑动窗口统计最近 N 帧编码耗时与连续失败次数；若硬编连续失败或 P90 耗时超阈值，自动 latch 熔断回落到 JPEG/Delta（保证绝不因驱动 Bug 导致画面卡死）；
     - 码率变化 <5% 不重配编码器；升码率最小间隔 3s；按需 IDR 最小间隔防风暴。
  4. **清晰度梯子与迟滞防抖**：
     - 明确档位（如 2K / 1080p / 720p / 800w），结合网络延迟与帧发送队列积压做滞后升降档。
- **验收**：
  - 熔断器、码率节流、IDR 门控、Annex-B SPS/PPS 提取与档位梯子 100% 单元测试 + RED 证明；
  - Windows MFT 实机编码 smoke 测试（验证产出合法 H.264 Annex-B 帧）。

#### M7：H.264 + WebCodecs 双模协商、浏览器零重编码 MP4 录屏与总复审
- **设计**：
  1. **双模能力协商**：
     - 前端检测 `typeof VideoDecoder === 'function'` 与 H.264 `isConfigSupported`；
     - 启动 `/api/desktop/stream` 时带上 `codecs: ["h264", "jpeg"]`；
     - 被控端优先尝试 H.264（若开启且编码器可用），否则下发 `jpeg` 帧；运行中若 H.264 熔断，服务端可在流内无缝切回 `jpeg` 帧并通知前端切换渲染路径，用户无感知断流。
  2. **浏览器 WebCodecs 渲染**：
     - 收到 H.264 关键帧解析 SPS/PPS 配置 `VideoDecoder`，`EncodedVideoChunk` 送解后直接 `ctx.drawImage(videoFrame, ...)` 并立即 `videoFrame.close()` 防显存泄漏；
     - 支持「请求关键帧（PLI）」：切换标签页/解码报错时自动向被控端请求 IDR。
  3. **零重编码本地 MP4 录屏**：
     - 前端内置轻量 fMP4/MP4 muxer（纯 JS，零外部 CDN 依赖），点击「录屏」直接缓存收到的 H.264 关键帧起的裸 NAL 单元，点击停止瞬间封装 `.mp4` 下载，不消耗额外 CPU 编码。
  4. **总评审与全仓验收**：
     - 对 M1–M7 全部改动做一次端到端跨模块安全/并发/性能/脱敏总复审，输出完整成果清单。

---

## 3. 设计自审清单（已纳入设计）

1. **避免破坏 `screen_capture`（MCP）与旧版互通**：MCP 侧保持现有请求-应答 JPEG 接口不变；Web GUI 推流走新工具 `desktop_stream`，旧端不支持时自动回落。
2. **避免 `CallToolStream` 阻塞 `input`**：推流侧有非阻塞最新帧覆盖机制，且不持有跨网络 I/O 的全局抓屏互斥锁。
3. **避免引入 cgo 或强制外部依赖**：所有核心路径（Windows DXGI/MFT、Linux XRender/XFixes/Wayland/uinput、macOS purego）均保持纯 Go 编译；任何增强失败都有明确可测试的降级路径。
4. **避免前端安全回退**：二进制帧头解析后仍全部经过有界尺寸/面积/大小校验，且不向 `innerHTML` 拼接不可信字段。
