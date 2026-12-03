# H.265（HEVC）硬件编解码调研与落地方案

- **日期**：2026-12-03
- **分支 / Worktree**：`feat/desktop-evolution`（`D:/src/rat-desktop-evolution`）
- **状态**：调研完成，M10 + M11 已实施并真机验证（见第 9 节）

---

## 1. 结论

1. **值得做，但要"条件式启用"**：只有「服务端确实能启动硬件 HEVC 编码器」且「浏览器能硬解 HEVC」同时成立才走 H.265；任一不成立自动回落 H.264/JPEG。当前已有协商骨架，缺的是"真实可用性验证"和"自动选择硬件后端"。
2. **省流量有实测支撑**：本机 1080p 同 3 Mbps 下 HEVC(QSV) VMAF 71.2、x264 68.2；HEVC 降到 2 Mbps 仍有 69.7，即**同画质约省 33% 码率**。按现有码率阶梯乘 0.65 即可落地（4K 16M→10.4M、1080p 6M→3.9M、720p 3.5M→2.3M）。
3. **4K 场景硬编几乎是刚需**：本机 4K30 用 libx264 ultrafast 只有 **0.68 倍实时**（跑不满 30fps，CPU 117.8s/10s），QSV HEVC 为 **1.12 倍实时、CPU 9.5s/10s**。软件编码在 4K 下既卡又吃满 CPU。
4. **"ffmpeg 列出编码器"不等于可用**：本机 `hevc_mf` 出现在 `-encoders` 列表里，实际编码直接失败（`0x80004005`）；`hevc_amf`/`hevc_nvenc` 因无对应显卡不可用。必须做运行时 smoke 验证，不能只看列表。

---

## 2. 现状盘点（代码级）

| 环节 | 现状 | 问题 |
|---|---|---|
| 编码器探测 | [video_encoder_ffmpeg.go](file:///D:/src/rat-desktop-evolution/internal/agent/tools/video_encoder_ffmpeg.go) 用 `ffmpeg -encoders` 文本匹配 `hevc_*`/`h264_*` | 只看"是否编译进 ffmpeg"，不看驱动/硬件/系统编解码器是否真的能用 |
| 自动选择 | `selectVideoCodecName`：macOS 自动 `hevc_videotoolbox`；Windows/Linux 自动只选 `libx264` | Windows(Linux) 明明有 NVENC/QSV/AMF/MF 也不会自动用，H.265 只能靠 `REMOTE_DESKTOP_VIDEO_ENCODER` 手动指定 |
| 编码参数 | 统一 `-b:v`、`-g fps*2`、`-bf 0`；libx265 才加 preset/tune | nvenc/qsv/amf 没有低延迟预设；`hevc_vaapi` 缺 `hwupload`，指定了也起不来 |
| 码率阶梯 | `defaultVideoTiers` 固定 16M/10M/6M/3.5M/1.5M | 按 H.264 定标，HEVC 沿用等于浪费掉省下的 1/3 带宽 |
| 客户端探测 | `deskDetectVideoCodecs` 用固定 `hev1.1.6.L93.B0`（Level 3.1，约 720p 档）探测 | 4K 时 Level 不匹配，部分平台解码器会拒绝；也没要求 `prefer-hardware`，可能落到软解 |
| UI 展示 | 状态栏显示 `H.264`/`H.265` | 看不出是硬件还是软件编码，无法判断是否真的走了硬编 |

已有优势（不用重做）：二进制推流帧头带 codec 字段、流内无缝降级 JPEG、编码失败熔断器、录音/截图、H.265 参数集（hvcC）解析都已具备。

---

## 3. 本机实测（Intel Iris Xe，ffmpeg 8.0.1）

测试源为 `testsrc2` 合成画面（含细节与运动），1080p30 / 4K30，各 300 帧；VMAF 对比 lossless 参考。

| 场景 | 编码器 | 墙钟 | CPU 时间 | 实时倍率 |
|---|---|---|---|---|
| 1080p30 ×10s | libx264 ultrafast | 4.67s | 34.6s | 2.14x |
| 1080p30 ×10s | hevc_qsv | 5.74s | 5.2s | 1.74x |
| 4K30 ×10s | libx264 ultrafast | 14.77s | 117.8s | **0.68x** |
| 4K30 ×10s | hevc_qsv | 8.94s | 9.5s | **1.12x** |

同码率画质（1080p，6s）：

| 编码 | 目标码率 | VMAF |
|---|---|---|
| libx264 ultrafast | 3 Mbps | 68.23 |
| hevc_qsv | 3 Mbps | 71.21 |
| hevc_qsv | 2.4 Mbps | 70.63 |
| hevc_qsv | **2 Mbps** | **69.68** |

可用性探测：`hevc_qsv` 可用；`hevc_mf` 列表存在但编码报错；`hevc_amf`/`hevc_nvenc` 无对应硬件（本机为 Intel 核显）。

> 口径说明：单机、合成画面、含进程启动开销，只能作为方向性证据；真实收益需在目标机型上用屏幕内容（文字/滚动/视频）复测。屏幕内容通常比合成画面更容易压缩，HEVC 的相对优势一般不低于此。

---

## 4. 支持矩阵

### 4.1 服务端硬件编码

| 平台 | 可用后端 | 说明 |
|---|---|---|
| Windows | `hevc_nvenc` / `hevc_qsv` / `hevc_amf` / `hevc_mf` | NVENC 需 Kepler+；QSV 需 Skylake+ 核显；AMF 需 GCN+；MF 依赖系统 HEVC 编码器，虚拟机/远程桌面常不可用 |
| Linux | `hevc_nvenc` / `hevc_qsv` / `hevc_vaapi` / `hevc_v4l2m2m` | VAAPI 需 `/dev/dri/renderD*` 权限且必须 `format=nv12,hwupload`；ARM 设备走 v4l2m2m |
| macOS | `hevc_videotoolbox` | 已有自动启用；Intel 核显与 Apple Silicon 均支持 |

### 4.2 浏览器 HEVC 解码（WebCodecs）

| 浏览器 | 支持情况 | 备注 |
|---|---|---|
| Chrome | 107+ 支持 HEVC 解码；Windows/Linux **仅硬件解码**，macOS 软硬均可 | WebCodecs `VideoDecoder.isConfigSupported` 可探测；Windows 需系统 HEVC 解码能力 |
| Edge | 18+/Chromium 同 Chrome | Windows 需安装系统 HEVC 视频扩展 |
| Firefox | 137+ 部分支持（Windows 134+ 硬件、macOS 136+、Linux 137+） | 覆盖不完整，必须探测 |
| Safari | 13+（macOS/iOS 11+）支持 | Apple 平台最稳 |

来源：[MDN 视频编解码支持表](https://developer.mozilla.org/en-US/docs/Web/Media/Guides/Formats/Video_codecs)、[caniuse WebCodecs](https://caniuse.com/webcodecs)、[Chromium HEVC 硬解说明](https://github.com/StaZhu/enable-chromium-hevc-hardware-decoding)。

**推论**：局域网远控的主流客户端（Chrome/Edge/Safari）覆盖率足够；但不能假设，仍以 `isConfigSupported` 结果为准。Linux 桌面浏览器若无 VAAPI 硬解，会自动回落 H.264，不影响可用性。

---

## 5. 落地方案

### M10：服务端硬件编码自动选择 + 运行时校验

1. **运行时 smoke 探测**（替代纯列表匹配）：
   - 对候选编码器启动一次真实编码：`64x64`、8 帧、`-f null -`，2s 超时；
   - 成功才标记可用并缓存（进程内一次）；
   - 失败立即跳过，避免出现 `hevc_mf` 这种"列出可用、实际报错"的情况。
2. **自动选择顺序**：
   - Windows：`hevc_nvenc` → `hevc_qsv` → `hevc_amf` → `hevc_mf`；
   - Linux：`hevc_nvenc` → `hevc_qsv` → `hevc_vaapi`（自动加 `-vf format=nv12,hwupload`）→ `hevc_v4l2m2m`；
   - macOS：`hevc_videotoolbox`；
   - 全部不可用则回 H.264 家族，再不行回 JPEG 基线（复用现有熔断）。
3. **低延迟参数**：
   - nvenc：`-preset p1 -tune ull -rc vbr -zerolatency 1 -bf 0`；
   - qsv：`-preset veryfast -look_ahead 0`；
   - amf：`-quality speed -usage ultralowlatency`；
   - mf：默认参数，失败即跳过。
4. **显式覆盖保留**：`REMOTE_DESKTOP_VIDEO_ENCODER` 仍可强制指定/关闭，便于排障。

### M11：协商与省流量策略

1. **HEVC 码率系数 0.65**：阶梯改为按编码家族取系数（4K 10.4M / 2K 6.5M / 1080p 3.9M / 720p 2.3M / low 1.0M）；链路降级时优先降分辨率而不是把码率压穿。
2. **客户端 codec 字符串按分辨率分档**：≤720p 用 `L93`，1080p 用 `L120`，2K/4K 用 `L150/L153`；探测与 `VideoDecoder.configure` 使用同一字符串，并加 `hardwareAcceleration:'prefer-hardware'`。
3. **让用户看得见**：状态栏显示 `H.265 · QSV / NVENC / VT / MF`；帧头增加 1 字节编码器标识（旧客户端忽略即可，保持向后兼容），或通过状态接口下发。
4. **回退语义不变**：硬编启动失败/连续出错 → 同帧无缝回落 H.264 → JPEG，画面不中断。

---

## 6. 风险与边界

| 风险 | 影响 | 应对 |
|---|---|---|
| HEVC 专利池授权 | 商用/对外分发有法律成本 | 内部工具先评估；对外发布前需法务确认，必要时默认 H.264、H.265 仅内网开关 |
| 浏览器无系统 HEVC 解码（Windows 未装扩展） | 用户看不到画面 | 客户端探测失败自动 H.264，不做静默失败 |
| 虚拟机/远程桌面无 GPU 直通 | 硬编不可用 | 运行时 smoke 判定 + 自动回退，不报错 |
| 硬编低码率画质参差（NVENC/QSV/AMF 不同） | 4K 文字发虚 | 真机主观验收；必要时对硬编单独设最低码率下限 |
| Linux VAAPI 权限/格式 | 起不来 | `hwupload` + 自动跳过 + 日志提示 |
| H.265 软编性能 | 占满 CPU、掉帧 | 维持现状：libx265 仅显式指定时启用 |

---

## 7. 验收计划

- **单测**：自动选择顺序（按平台注入可用表）、smoke 失败跳过、0.65 码率系数、codec level 分档、熔断回退、旧客户端无 encoder 字段兼容。
- **真机矩阵**：
  - 本机 Intel Iris Xe（Windows，QSV）；
  - BTQE Windows 远端（GPU 未知，验证 MF/NVENC 路径与回退）；
  - v25 UOS（Linux，验证 VAAPI 与 X11 抓屏组合）；
  - macOS（VideoToolbox，已有自动路径回归）。
- **指标**：同场景对比 H.264，码率下降 ≥30%、帧率不低于原档、CPU 明显下降、清晰度主观不降；切换清晰度/全屏不冻结（复用上次修复的 resume 逻辑）。
- **回归**：JPEG 基线、旧版 share 连接、MCP `screen_capture` 不受影响。

---

## 8. 工作量与建议

| 阶段 | 内容 | 预估 |
|---|---|---|
| M10 | 运行时 smoke 探测、自动顺序、低延迟参数、VAAPI 修正 | 1~1.5 天 |
| M11 | 码率系数、level 分档、编码器标识展示 | 0.5~1 天 |
| 验证 | 四类真机 + 文档 | 0.5 天 |

建议先做 M10（收益最大：4K 从"跑不动"到"流畅且省流量"），M11 紧随其后。两项都保持"探测不到硬件就回落"的红线，不影响现有用户。

---

## 9. 实施结果（M10 + M11）

**M10 已落地**：`encoderUsable` 对候选编码器做 256x144×3 帧的真实试编并缓存结果；Windows 自动顺序 `hevc_nvenc → hevc_qsv → hevc_amf → hevc_mf`，Linux 为 `hevc_nvenc → hevc_qsv → hevc_vaapi → hevc_v4l2m2m`，macOS 为 `hevc_videotoolbox`，全部失败则回落 H.264/JPEG。各后端带低延迟参数（NVENC p1/ull/zerolatency、QSV veryfast/look_ahead=0/async_depth=1、AMF speed/ultralowlatency、VT realtime=1、VAAPI 自动 `hwupload`）。

**M11 已落地**：HEVC 码率系数 0.65（4K 16M→10.4M、2K 10M→6.5M、1080p 6M→3.9M、720p 3.5M→2.3M）；客户端 codec level 按分辨率分档（≤720p L93、1080p L120、2K L150、4K L153），并按探测结果传 `hardwareAcceleration`；状态面板显示实际编码器。

**真机实测（Intel Iris Xe + ffmpeg 8.0.1）**：

| 项目 | 结果 |
|---|---|
| 试编 | `hevc_qsv` 可用；`hevc_mf`/`hevc_nvenc` 探针失败被正确跳过 |
| 自动选择 | `newSystemVideoEncoder("h265")` 选中 `hevc_qsv` |
| 编码耗时 | 首帧 2.8s（QSV 设备初始化），后续 5~7ms/帧 |
| 端到端 | GUI 实连协商 **H.265**，面板显示 `硬编 QSV · 浏览器硬解`，采集 `DXGI 桌面复制` |
| 码率 | 720p 静止 4~105 KB/s、有变化时约 150 KB/s（此前 H.264 同条件 245~391 KB/s） |

**实施中修正的两个坑**：

1. 试编不能用 64x64：本机 QSV 驱动在极小分辨率下会卡死，改为 256x144。
2. QSV 默认 `async_depth=4` 会把首帧压住数帧导致超时：固定 `async_depth=1`；硬件编码器首帧等待放宽到 6s。

回归：H.264 默认仍为 `libx264`，行为不变；`REMOTE_DESKTOP_VIDEO_ENCODER` 显式覆盖保留，并扩展了 qsv/amf/v4l2m2m 别名。
