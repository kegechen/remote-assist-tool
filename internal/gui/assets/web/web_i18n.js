/*
 * Remote Assist Web 轻量国际化模块（中 / 英）：
 *   - 支持 `/`（控制端）与 `/share`（浏览器共享端）共享同一语言偏好（localStorage: rat_web_lang）；
 *   - 优先级：URL `?lang=zh|en` > localStorage 记忆 > 浏览器系统语言（zh* 默认中文，非中文默认英文）；
 *   - `/` 页面通过零侵入 DOM + MutationObserver 透明翻译静态与动态中文文案（保留原始中文以便随时无损切换回中文），
 *     不触碰桌面端 assets.go 核心逻辑与 Go 单测；
 *   - `/share` 页面通过 data-i18n-en 属性与 RatI18n.t() 原生适配。
 */
(function (root) {
  'use strict';

  var STORAGE_KEY = 'rat_web_lang';
  var SESSION_KEY = 'rat_web_lang_session';
  var HAS_ZH = /[\u4e00-\u9fff]/;
  var MAX_TR_LEN = 1024;
  var MAX_TR_LINES = 32;
  var MAX_TR_DEPTH = 6;

  function normalizeLang(v) {
    if (!v) return '';
    var s = String(v).trim().toLowerCase();
    if (s === 'zh' || s.indexOf('zh-') === 0 || s.indexOf('zh_') === 0) return 'zh';
    if (s === 'en' || s.indexOf('en-') === 0 || s.indexOf('en_') === 0) return 'en';
    return '';
  }

  function detectBrowserLang() {
    try {
      if (typeof navigator === 'undefined') return 'zh';
      var list = Array.isArray(navigator.languages) && navigator.languages.length
        ? navigator.languages
        : [navigator.language || navigator.userLanguage || ''];
      for (var i = 0; i < list.length; i++) {
        var s = String(list[i] || '').trim().toLowerCase();
        if (!s) continue;
        if (s === 'zh' || s.indexOf('zh-') === 0 || s.indexOf('zh_') === 0) return 'zh';
        return 'en';
      }
    } catch (_) {}
    return 'zh';
  }

  function detectInitialLang() {
    try {
      if (typeof location !== 'undefined' && location && location.search) {
        var q = normalizeLang(new URLSearchParams(location.search).get('lang'));
        if (q) {
          try {
            if (typeof sessionStorage !== 'undefined' && sessionStorage) {
              sessionStorage.setItem(SESSION_KEY, q);
            }
          } catch (_) {}
          return q;
        }
      }
    } catch (_) {}
    try {
      if (typeof localStorage !== 'undefined' && localStorage) {
        var saved = normalizeLang(localStorage.getItem(STORAGE_KEY));
        if (saved) return saved;
      }
    } catch (_) {}
    try {
      if (typeof sessionStorage !== 'undefined' && sessionStorage) {
        var sess = normalizeLang(sessionStorage.getItem(SESSION_KEY));
        if (sess) return sess;
      }
    } catch (_) {}
    return detectBrowserLang();
  }

  // 精确短语字典（中文 -> 英文）
  var EXACT = {
    // 顶部栏 & 连接状态
    '协助码': 'Assist Code',
    '协助码：直接输入或粘贴整串，自动按 4 位加“-”（也可粘贴 协助码@host:port）': 'Assist code: type or paste the full code (auto-formatted in groups of 4, or paste code@host:port)',
    '自定义中转': 'Custom Relay',
    '默认关闭（按协助码自动选择中转）；开启后可输入自定义中转地址': 'Off by default (auto-selects relay by assist code). Enable to enter a custom relay address.',
    '自定义中转服务地址，如 127.0.0.1:28443；关闭左侧开关时将按协助码自动找中转': 'Custom relay address, e.g. 127.0.0.1:28443. Uncheck to auto-select by assist code.',
    'NoAuth 说明': 'About NoAuth',
    'NoAuth（免协助码）': 'NoAuth (No Assist Code)',
    '不输入协助码直接连接。仅当被控端以 share --standalone --no-auth 启动、且网络完全可信（内网）时使用：任何能连到该中继的设备都能控制被控端。': 'Connect without an assist code. Use only when the remote peer runs "share --standalone --no-auth" on a fully trusted LAN: anyone reaching that relay can control the peer.',
    '连接': 'Connect',
    '断开': 'Disconnect',
    '连接中…': 'Connecting…',
    '连接中...': 'Connecting...',
    '进程': 'Processes',
    '远程桌面': 'Desktop',
    '查看并操控对端桌面（对端需 share --enable-desktop，且在已登录的图形会话中运行）': 'View & control remote desktop (requires peer running share --enable-desktop in an active GUI session)',
    '当前为兼容模式连接': 'Legacy compat mode',
    '兼容模式说明': 'About compat mode',
    '兼容模式（协议 v1）': 'Compat Mode (Protocol v1)',
    '对端是 0.0.x 旧版，已自动用 v1 兼容模式连接。该模式关闭了 AAD 绑定、强制密文参数与抗重放，仅限可信网络使用。建议升级被控端到新版。': 'Peer is an older 0.0.x version; connected using v1 compat mode. AAD binding, enforced cipher parameters, and replay protection are disabled. Trusted networks only — please upgrade the peer.',
    '未连接': 'Disconnected',
    '已连接': 'Connected',
    '已断开': 'Disconnected',
    '连接状态与版本信息': 'Connection status & version info',
    '收起远端目录树': 'Collapse remote file tree',
    '展开远端目录树': 'Expand remote file tree',
    '主题': 'Theme',
    '切换主题': 'Switch theme',
    '跟随系统': 'System',
    '浅色': 'Light',
    '灰色': 'Gray',
    '深色': 'Dark',
    '发起共享': 'Share Screen',
    '在浏览器中发起屏幕/文件共享并生成协助码': 'Share your screen or files directly from the browser and generate an assist code',
    'Remote Assist Web (WASM 应急入口)': 'Remote Assist Web (WASM Client)',
    '一键升级': 'Auto Upgrade',
    '将自动下载对端系统架构对应的最新官方版本、校验 SHA256 后上传并热升级远端 share。继续吗？': 'Download the latest official release for the peer architecture, verify SHA256, and hot-upgrade the remote share. Continue?',
    '自动下载对端系统架构对应的最新官方版本、校验 SHA256 后上传并热升级远端 share。继续吗？': 'Download the latest official release for the peer architecture, verify SHA256, and hot-upgrade the remote share. Continue?',
    '注意：Windows Defender 可能把 share 误报为威胁，结束进程并隔离文件，导致升级中断。建议先为 share 所在目录添加排除项。': 'Note: Windows Defender may flag share as a threat, terminate it, and quarantine the file, interrupting the upgrade. Consider adding an exclusion for the share directory first.',
    '自动下载对端系统架构对应的最新官方版本、校验 SHA256 后升级': 'Auto-download the latest official build for peer arch, verify SHA256, and upgrade',
    '选择升级包': 'Select Package',
    '纯浏览器应急模式暂不支持远端热升级，请使用本地客户端（remote-assist-webui）': 'Remote hot-upgrade is not supported in browser WASM mode. Please use the desktop client (remote-assist-webui).',
    '纯浏览器应急模式不支持远端热升级，请使用本地 WebUI': 'Remote hot-upgrade is not supported in browser WASM mode. Please use the local WebUI.',

    // 连接状态弹窗 & 断线提示
    '连接状态': 'Connection Status',
    '测量中...': 'Measuring...',
    '读取中...': 'Loading...',
    '服务器': 'Relay Server',
    '传输': 'Transport',
    '往返延迟': 'RTT Latency',
    '远端主机': 'Remote Host',
    '远端版本': 'Remote Version',
    '工具协议': 'Tool Protocol',
    'Help 版本': 'Help Version',
    'WebUI 版本': 'WebUI Version',
    '会话 ID': 'Session ID',
    '桌面通道': 'Desktop Channel',
    'WebRTC 局域网直连': 'WebRTC LAN Direct',
    'WebRTC P2P 直连': 'WebRTC P2P Direct',
    'WebRTC局域网直连': 'WebRTC LAN Direct',
    'WebRTC直连': 'WebRTC Direct',
    'WebRTC直连 ·': 'WebRTC Direct ·',
    '已连接 ·': 'Connected ·',
    '已连接 · WebRTC局域网直连': 'Connected · WebRTC LAN',
    '已连接 · WebRTC直连': 'Connected · WebRTC Direct',
    '已连接 · P2P': 'Connected · P2P',
    '已连接 · UDP中转': 'Connected · UDP Relay',
    '已连接 · 中转': 'Connected · Relay',
    'UDP 中继': 'UDP Relay',
    'P2P 直连': 'P2P Direct',
    '中继转发': 'Relay',
    '不可用': 'N/A',
    'WebRTC DataChannel（直连）': 'WebRTC DataChannel (Direct)',
    '数据报（QUIC）': 'Datagram (QUIC)',
    'QUIC 数据报': 'QUIC Datagram',
    '可靠流': 'Reliable Stream',
    '可靠流 / 中继': 'Reliable Stream / Relay',
    '重连中...': 'Reconnecting...',
    '丢失': 'Lost',
    '被协助端': 'Remote Peer',
    '按 Esc 或点「取消连接」可中止': 'Press Esc or click "Cancel" to abort',
    '取消连接 (Esc)': 'Cancel (Esc)',
    '取消': 'Cancel',
    '以兼容模式继续': 'Continue in Compat Mode',
    '已取消连接': 'Connection canceled',
    '已取消': 'Canceled',
    '连接超时': 'Connection timed out',
    '请求失败': 'Request failed',
    '失败': 'Failed',
    '连接失败': 'Connection failed',
    '网络错误': 'Network error',
    '未知错误': 'Unknown error',
    '未知': 'Unknown',
    '未知主机': 'Unknown host',
    '未知版本': 'Unknown version',
    '对端是旧版，正在以兼容模式重试…': 'Peer is an older version; retrying in compat mode…',
    '仅限可信网络；兼容模式安全性较低': 'Trusted networks only; compat mode has reduced security',
    '对端是旧版，已用兼容模式连接：安全性较低，仅限可信网络': 'Connected to legacy peer in compat mode: reduced security, trusted networks only',
    '协议版本 v1（AAD 绑定、强制密文参数、抗重放已关闭）': 'Protocol v1 (AAD binding, enforced cipher parameters, and replay protection disabled)',
    '对端似乎是旧版，需用户确认才能用兼容模式连接': 'Peer appears to be a legacy version; confirmation required for compat mode',
    '对端协议版本不兼容，请升级对端到新版。': 'Incompatible peer protocol version. Please upgrade the remote peer.',
    '同一协助码同时只允许一个协助端，请先在已连接的协助端（另一个 webui/CLI）断开后重试。': 'Only one helper is allowed per assist code at a time. Disconnect the active helper and retry.',
    '请核对协助码，确认被协助端已启动 share；也可能已有另一个协助端在连接。': 'Check the assist code and confirm the peer is running share (another helper may already be connected).',
    '中转服务暂时不接受新的连接，请稍后重试。': 'Relay server is temporarily not accepting new connections. Please retry shortly.',
    '被控端已断开': 'Peer disconnected',
    '被控端已退出，请确认对方程序仍在运行': 'Peer exited; verify the remote agent is still running',
    '被控端已重启': 'Peer restarted',
    '被控端已重启或热升级，正在重新连接': 'Peer restarted or upgraded; reconnecting…',
    '中继或隧道已断开': 'Relay or tunnel lost',
    '中继断开': 'Relay lost',
    '中继不可达或隧道中断，请检查网络与中继服务': 'Relay unreachable or tunnel lost; check your network and relay',
    '本地连接组件已退出': 'Local transport exited',
    '本地连接组件意外退出，正在重新连接': 'Local transport exited unexpectedly; reconnecting…',
    '网络不可达': 'Network unreachable',
    '无法连到中继，请检查网络、VPN 与中继地址': 'Cannot reach relay; check network, VPN, and relay address',
    '中继拒绝连接': 'Relay refused connection',
    '中继未启动或端口不对，请检查中继服务与地址': 'Relay is not running or port is wrong; check relay address',
    '网络较差或中继无响应，请检查网络': 'Poor network or relay unresponsive; check your connection',
    '被控端未在线': 'Peer offline',
    '协助码已失效或被控端已退出，请确认对方程序仍在运行': 'Assist code expired or peer exited; verify the remote agent is running',
    '该协助码已有协助端在连接': 'Assist code already in use',
    '可能是上一次连接在 relay 上尚未超时，稍后会自动重试': 'Previous session may still be timing out on the relay; retrying automatically',
    '被控端拒绝连接': 'Peer rejected connection',
    '对方拒绝了本次握手，请让对方确认授权后重新连接': 'Peer rejected handshake; ask the peer to approve and reconnect',
    '被控端版本不兼容': 'Incompatible peer version',
    '对端为旧版（0.0.x），请升级被控端': 'Peer is an older 0.0.x version; please upgrade',
    '访问受限': 'Access restricted',
    '访问受限，请联系管理员。': 'Access restricted. Please contact the administrator.',
    '服务暂时不可用': 'Service temporarily unavailable',
    '中转服务暂时不接受新的连接，稍后重试即可恢复': 'Relay is temporarily not accepting new connections; retry shortly',
    '与被控端的连接已断开，正在尝试重新连接': 'Connection to peer lost; attempting to reconnect',
    '被控端已断开，请确认对方程序仍在运行': 'Peer disconnected; verify the remote agent is still running',
    '中继或隧道已断开，请检查网络与中继服务': 'Relay or tunnel disconnected; check your network and relay',
    '连接已断开，请重新连接': 'Disconnected; please reconnect',
    '连接已断开': 'Disconnected',
    '连接已断开，请重新连接对端': 'Disconnected; please reconnect to the peer',
    '连接已中断，请检查被控端与网络': 'Connection lost; check the remote peer and network',
    '浏览器协议核心异常重启': 'Browser protocol core restarted unexpectedly',
    '请重新点击连接以恢复会话': 'Please click Connect again to resume the session',
    '纯浏览器 WASM 应急模式已启动，正在加载协议核心…': 'Browser WASM mode started; loading protocol core…',
    'Go WASM 协议核心已就绪': 'Go WASM protocol core ready',
    'Go WASM 共享协议核心已就绪': 'Go WASM share protocol core ready',
    '主动断开当前会话': 'Session disconnected by user',
    '启动远程桌面流（WSS 可靠流）': 'Starting remote desktop stream (WSS reliable stream)',
    '打开远端交互终端（PTY）': 'Opening remote interactive terminal (PTY)',
    '中继 WebSocket 已连通，正在进行端到端加密握手…': 'Relay WebSocket connected; performing E2EE handshake…',
    '无法连接中继 WebSocket': 'Failed to connect to relay WebSocket',
    '已忽略未登记的 ?relay= 参数（如需自定义中继，请在「中继地址」输入框手动填写）': 'Ignored unregistered ?relay= parameter (use the Custom Relay input to specify a custom relay)',

    // 目录树 & 文件浏览/编辑
    '远端': 'Remote',
    '路径回车跳转': 'Enter path & press Enter',
    '拖动调整目录树宽度': 'Drag to resize file tree',
    '本地磁盘': 'Local Drives',
    '加载中...': 'Loading...',
    '加载...': 'Loading...',
    '对端尚未授权共享目录（授权后回车刷新）': 'Peer has not shared a folder yet (press Enter to refresh after sharing)',
    '默认目录不可访问': 'Default directory inaccessible',
    '📖 读取': '📖 Open',
    '⬇ 下载到本地': '⬇ Download',
    '📜 Tail 日志': '📜 Tail Log',
    '📂 列出内容': '📂 List Contents',
    '🔎 在当前目录搜索': '🔎 Search in Folder',
    '⬆ 上传到此目录': '⬆ Upload Here',
    '缩小': 'Zoom out',
    '放大': 'Zoom in',
    '适合窗口': 'Fit to window',
    '适配': 'Fit',
    '另存为': 'Save As',
    '编辑': 'Edit',
    '保存': 'Save',
    '图片': 'Image',
    '图片预览': 'Image preview',
    '图片预览失败。': 'Failed to preview image.',
    '二进制': 'Binary',
    '二进制文件，不支持在线查看/编辑。右键树节点可下载到本地。': 'Binary file cannot be viewed or edited inline. Right-click in the file tree to download.',
    '按文本查看': 'View as Text',
    '加载下一段': 'Load Next Chunk',
    '加载全部': 'Load All',
    '按文本读取中...': 'Loading as text...',
    '(内容过长，已保留最新部分；可减少 lines)': '(Output truncated to latest lines; try a smaller line count)',
    '上传失败': 'Upload failed',
    '读取远端文件失败': 'Failed to read remote file',
    '远端文件数据解码失败': 'Failed to decode remote file data',
    '文件超过纯浏览器下载上限（64 MiB），请使用本地客户端下载': 'File exceeds browser download limit (64 MiB). Please use the desktop client.',
    '远端文件读取意外中断（返回空分块）': 'Remote file read interrupted unexpectedly (empty chunk)',
    '远端文件读取不完整': 'Incomplete remote file read',

    // 终端 & 搜索
    '终端': 'Terminal',
    '终端快捷键': 'Terminal shortcuts',
    '发送 Ctrl+C（中断）': 'Send Ctrl+C (Interrupt)',
    '发送 Ctrl+D（EOF）': 'Send Ctrl+D (EOF)',
    '发送 Ctrl+Z（挂起）': 'Send Ctrl+Z (Suspend)',
    '发送 Esc': 'Send Esc',
    '发送 Tab': 'Send Tab',
    '命令输入': 'Command input',
    '中断 (Ctrl+C)': 'Stop (Ctrl+C)',
    '运行中… 按 Ctrl+C 中断': 'Running… Press Ctrl+C to interrupt',
    '就绪': 'Ready',
    '终端未就绪': 'Terminal not ready',
    '终端会话已结束': 'Terminal session ended',
    '终端输入被阻塞，Ctrl+C 未能送达（被控端未读取输入，且无法旁路中断）': 'Terminal input is blocked; Ctrl+C could not be delivered.',
    '提示：Tab 补全路径，Ctrl+C 中断命令，Ctrl+L 清屏，上下键翻历史。': 'Tip: Tab completes paths, Ctrl+C interrupts, Ctrl+L clears screen, Up/Down navigates history.',
    '当前为浏览器共享模式，不支持执行终端命令。': 'Browser Share mode does not support terminal commands.',
    '当前为浏览器共享模式，不支持终端命令': 'Terminal commands are not supported in Browser Share mode',
    '当前模式不支持终端命令': 'Terminal commands are not supported in this mode',
    '当前为浏览器共享模式，不支持进程管理': 'Process management is not supported in Browser Share mode',
    '^C 已中断（已通知远端终止进程）': '^C Interrupted (remote process termination requested)',
    '命令已超时被终止（远端单条命令最长运行 5 分钟）；持续输出的命令请改用有限输出，如 tail -n 200。': 'Command timed out (5 min max per command). Use bounded output such as tail -n 200.',
    '提示：当前为非交互命令行模式（无 TTY），请改用 echo <密码> | sudo -S <命令>（或在被控端加 --allow-pty 启用真终端）。': 'Tip: Non-interactive exec mode (no TTY). Use "echo <pass> | sudo -S <cmd>" or restart peer with --allow-pty.',
    'cd: 没有上一个目录': 'cd: no previous directory',
    '当前对端为浏览器共享模式（Web·Share）：受浏览器沙箱限制，不支持终端命令与进程管理；已自动打开「远程桌面」（只看不控），左侧可浏览对端授权的目录文件。': 'Connected to a Browser Share peer (Web·Share). Due to browser sandbox limits, terminal and process manager are unavailable; Remote Desktop (view-only) is open and shared files are available in the left tree.',
    'WebRTC 直连已断开，已自动回退至中继通道。': 'WebRTC direct connection dropped; automatically fell back to relay.',
    '正则:': 'Regex:',
    '目录:': 'Dir:',
    '搜索': 'Search',
    '搜索中...': 'Searching...',

    // 进程管理
    '搜索名称 / 命令行 / 用户 / PID': 'Filter by name / command / user / PID',
    '搜索进程': 'Search processes',
    '每页条数': 'Items per page',
    '每页 20': '20 / page',
    '每页 50': '50 / page',
    '每页 100': '100 / page',
    '刷新': 'Refresh',
    '‹ 上一页': '‹ Prev',
    '下一页 ›': 'Next ›',
    '名称': 'Name',
    '用户': 'User',
    '内存': 'Memory',
    'GPU 显存': 'GPU VRAM',
    '命令行': 'Command Line',
    '无匹配进程': 'No matching processes',
    '正在加载进程列表…': 'Loading processes…',
    '远端未返回进程列表': 'Remote peer returned no process list',
    '被控端': 'Peer',
    '📋 复制 PID': '📋 Copy PID',
    '🔎 按名称筛选': '🔎 Filter by Name',
    'ℹ 进程信息': 'ℹ Process Details',
    '⏹ 结束进程': '⏹ Kill Process',
    '完整命令行': 'Full Command Line',
    '环境变量:': 'Environment:',
    '被拒绝或权限不足': 'Access denied or insufficient privileges',

    // 远程桌面工具栏、HUD、快捷键弹窗
    '连接状态与信号详情': 'Connection status & signal details',
    '清晰度': 'Resolution',
    '自动': 'Auto',
    '流畅': 'Smooth',
    '高清': 'HD',
    '超清': '2K',
    '原画': '4K',
    '帧率': 'FPS',
    '刷新 / 重新连接': 'Refresh / Reconnect',
    '截屏': 'Screenshot',
    '截取当前画面并保存为 PNG': 'Capture current frame as PNG',
    '录屏': 'Record',
    '停止录屏': 'Stop Rec',
    '开始录屏…': 'Starting…',
    '录屏（H.264/H.265 零重编码导出 MP4，JPEG 模式用 WebM）': 'Record screen (lossless MP4 for H.264/H.265, WebM for JPEG)',
    '传文件': 'Upload',
    '上传文件到远端桌面（也可直接把文件拖进画面）': 'Upload files to remote desktop (or drag & drop onto canvas)',
    '全屏': 'Fullscreen',
    '退出全屏': 'Exit Fullscreen',
    '全屏（顶部悬停唤出工具栏，支持拦截系统键）': 'Fullscreen (hover top edge for toolbar; supports system key capture)',
    '允许操控': 'Control',
    '关闭后只看画面，不向对端发送鼠标键盘': 'Turn off for view-only mode (no mouse/keyboard input sent)',
    '更多': 'More',
    '收起': 'Less',
    '展开更多工具': 'Show more tools',
    '显示器': 'Display',
    '显示器 1（主）': 'Display 1 (Primary)',
    '适应窗口': 'Fit Window',
    '原始大小': 'Original Size',
    '切换适应窗口 / 原始大小': 'Toggle Fit Window / Original Size',
    '发送快捷键': 'Send shortcuts',
    '快捷键': 'Shortcuts',
    '快捷键按钮': 'Shortcut buttons',
    '编辑快捷键：增删快捷键，或点软键盘挑选按键': 'Edit shortcuts: record combos or pick keys on the virtual keyboard',
    '画质': 'Quality',
    '低': 'Low',
    '中': 'Medium',
    '高': 'High',
    '编辑快捷键': 'Edit Shortcuts',
    '关闭': 'Close',
    '点「录制」后按下一个组合键，或直接在下方软键盘上点按键（可连续点单键，再点「添加」）。组合键必须至少含一个修饰键（Ctrl / Alt / Shift / Win，含右侧键），单键只允许 Esc、Tab、F1–F24 等系统键；Ctrl+Alt+Del 由系统安全桌面独占、普通注入伪造不了，因此不作为快捷键提供。配置保存在本机浏览器。': 'Click "Record" and press a key combo, or click keys on the virtual keyboard below and press "Add". Combos need at least one modifier (Ctrl/Alt/Shift/Win); single keys are limited to system keys (Esc, Tab, F1–F24). Ctrl+Alt+Del is reserved by the OS secure desktop and cannot be injected. Settings are saved locally in your browser.',
    '录制快捷键': 'Record shortcut',
    '录制': 'Record',
    '录制中…': 'Recording…',
    '点此并按下组合键': 'Click here and press a key combo',
    '按下组合键（Esc 取消录制）': 'Press a key combo (Esc to cancel)',
    '点「添加」保存这张组合键': 'Click "Add" to save this shortcut',
    '清空组合': 'Clear',
    '添加': 'Add',
    '恢复默认': 'Reset Defaults',
    '删除': 'Delete',
    '还没有快捷键，用下面的软键盘或录制添加': 'No shortcuts yet. Record a combo or use the virtual keyboard below.',
    '未设置快捷键': 'No shortcuts configured',
    '点击画面开始操控': 'Click screen to control',
    '键盘已捕获': 'Keyboard captured',
    '只看不控': 'View-only',
    '重试': 'Retry',
    '恢复中…': 'Recovering…',
    '出错': 'Error',
    '浏览器共享模式仅支持查看屏幕，不支持远程键鼠操控': 'Browser Share mode is view-only (remote input is not supported)',
    '对端未开启操控权限（如手机未开启无障碍），当前仅支持看屏': 'Remote control permission is not granted (e.g. Android Accessibility off); view-only',
    '对端未开启操控权限（如手机未开启无障碍或关闭了触控开关），当前仅支持看屏；开启后请重新连接': 'Remote control is disabled on the peer (e.g. Android Accessibility off). View-only; reconnect after enabling.',
    '对端尚未开启屏幕共享：请让对端在浏览器共享页点击「共享屏幕 / 窗口」或「共享摄像头」': 'Peer has not started screen sharing yet. Ask the peer to click "Share Screen / Window" or "Share Camera".',
    '对端未启用远程桌面：请让对端用 share --enable-desktop 重新启动': 'Remote desktop is not enabled on the peer. Restart peer with "share --enable-desktop".',
    '当前为浏览器共享模式：仅支持查看屏幕，不支持远程键鼠操控': 'Browser Share mode: view-only, remote mouse/keyboard input is unavailable.',
    '对端系统暂不支持远程桌面': 'Remote desktop is not supported on the peer OS',
    '对端系统暂不支持窗口枚举/聚焦（仅 Windows 与 Linux X11 支持）': 'Window list/focus is only supported on Windows and Linux X11',
    '对端版本过旧，没有远程桌面功能': 'Peer version is too old and does not support remote desktop',
    '对端不是 Windows，无法发送 Ctrl+Alt+Del': 'Peer is not Windows; cannot send Ctrl+Alt+Del',
    '远端响应较慢，操作可能已送达，画面恢复后请确认': 'Remote peer is responding slowly; input may have arrived',
    '尚未连接对端：请先在顶部输入协助码并点击「连接」': 'Not connected: enter an assist code above and click "Connect"',
    '尚未连接对端': 'Not connected to a peer',
    '正在获取画面…': 'Loading screen…',
    '正在恢复画面…': 'Recovering stream…',
    '已暂停推流，返回后自动恢复': 'Stream paused; will resume when you return',
    'WebRTC 桌面流失败': 'WebRTC desktop stream failed',
    '解析帧失败': 'Failed to decode frame',
    '对端返回的增量画面区域异常，已拒绝显示': 'Rejected invalid incremental frame region from peer',
    '对端返回的画面尺寸异常，已拒绝显示': 'Rejected invalid frame dimensions from peer',
    '对端返回的画面数据过大，已拒绝显示': 'Rejected oversized frame payload from peer',
    '对端返回的画面像素数超过上限，已拒绝显示': 'Rejected frame exceeding pixel limit from peer',
    '二进制帧头不完整': 'Incomplete binary frame header',
    '二进制帧魔数无效': 'Invalid binary frame magic',
    '二进制流帧长度非法': 'Invalid binary stream frame length',
    '录屏已停止（未采集到可保存帧）': 'Recording stopped (no frames captured)',
    '当前浏览器不支持 JPEG 模式录屏': 'This browser does not support recording in JPEG mode',
    '录屏已达 256MB 上限，自动停止保存': 'Recording reached 256 MB limit and was saved automatically',
    '当前浏览器不支持该录屏封装格式': 'This browser does not support the recording container format',
    '暂无画面可截屏': 'No frame available to capture',
    '截屏失败': 'Screenshot failed',
    '截屏已保存': 'Screenshot saved',
    '锁屏': 'Lock Screen',
    '组合键不能为空': 'Shortcut cannot be empty',
    '锁屏必须单独作为一项': 'Lock Screen must be a standalone shortcut',
    '组合键必须包含一个非修饰键': 'Shortcut must include a non-modifier key',
    '组合键里有重复按键': 'Shortcut contains duplicate keys',
    '组合键必须包含 Ctrl / Alt / Shift / Win，或使用 Esc、Tab、F1–F24 等系统键': 'Shortcut must include Ctrl / Alt / Shift / Win, or use a system key (Esc, Tab, F1–F24)',
    '未连接或已关闭“允许操控”，无法发送快捷键': 'Cannot send shortcut while disconnected or in view-only mode',
    '对端系统不支持远程锁屏（Windows 走 LockWorkStation，macOS 用 Ctrl+Cmd+Q）': 'Remote lock screen is not supported on this peer OS',
    '「Ctrl+Alt+Del」是系统保留键，不能作为快捷键': 'Ctrl+Alt+Del is reserved by the OS and cannot be added as a shortcut',
    '这个组合键已经存在': 'This shortcut already exists',
    '已连接（JPEG）': 'Connected (JPEG)',
    'JPEG(轮询)': 'JPEG (Poll)',
    '· JPEG(轮询)': '· JPEG (Poll)',
    '· 静止': '· Idle',
    '· 已降质': '· Degraded',
    '· WebRTC直连': '· WebRTC Direct',
    'JPEG（软件编码）': 'JPEG (Software)',
    '编码器未知': 'Unknown encoder',
    '软编 x264/x265': 'SW x264/x265',
    '硬编 NVENC': 'HW NVENC',
    '硬编 QSV': 'HW QSV',
    '硬编 AMF': 'HW AMF',
    '硬编 MediaFoundation': 'HW MediaFoundation',
    '硬编 VideoToolbox': 'HW VideoToolbox',
    '硬编 VAAPI': 'HW VAAPI',
    '硬编 V4L2': 'HW V4L2',
    'DXGI 桌面复制': 'DXGI Desktop Duplication',
    '远端系统': 'Remote OS',
    '传输通道': 'Transport',
    '网络延时': 'Network RTT',
    '帧延时': 'Frame Latency',
    '丢帧率': 'Frame Drop',
    '实时帧率': 'Live FPS',
    '画面分辨率': 'Resolution',
    '带宽占用': 'Bitrate',
    '编解码器': 'Codec',
    '编码模式': 'Encoder',
    '采集方式': 'Capture',

    // 底部日志栏
    '拖动调整日志区域高度': 'Drag to resize log panel',
    '运行日志': 'Logs',
    '展开 / 收起运行日志': 'Expand / collapse logs',
    '点击展开查看 WebUI 与 CLI 日志': 'Click to expand WebUI & WASM logs',
    '复制': 'Copy',
    '复制全部日志': 'Copy all logs',
    '清空': 'Clear',
    '清空日志': 'Clear logs',
    '当前没有可复制的日志': 'No logs to copy',
    '复制失败，请手动选中复制': 'Copy failed; please select and copy manually',
    '日志已清空': 'Logs cleared',

    // 移动端扩展按钮（web_mobile.js）
    '选项 ▾': 'Options ▾',
    '选项 ▴': 'Options ▴',
    '✕ 退出全屏': '✕ Exit Fullscreen',
    '右键': 'Right Click',
    '拖动': 'Drag',
    '拖动中': 'Dragging',
    '键盘': 'Keyboard',
    '缩放': 'Zoom',
    '直触': 'Touch',
    '触控板': 'Trackpad',
    '退格': 'Bksp',
    '回车': 'Enter',
    '发送': 'Send',
    '输入中英文后点发送或回车…': 'Type text and press Send or Enter…',

    // 升级相关
    '正在准备一键升级…': 'Preparing auto-upgrade…',
    '正在准备上传升级包…': 'Preparing upgrade package upload…',

    // PTY / 终端提示
    '[已断开连接]': '[Disconnected]',
    '[终端因长时间空闲已关闭，按回车重新开始]': '[Terminal closed due to idle timeout; press Enter to restart]',
    '[进程已退出，按回车重新开始]': '[Process exited; press Enter to restart]',
    '对端版本过旧，不支持真终端（缺少 pty_open 工具）。请升级被控端到最新版后重新连接；当前使用命令行模式，不支持 vim/top 等全屏程序。': 'Peer is too old for PTY (missing pty_open). Upgrade the peer for full interactive terminal; using command mode.',
    '被控端未启用真终端（默认关闭：shell 能绕过命令白名单/黑名单和 --root）。如确需真终端，请让被控端加 --allow-pty 重启；当前使用命令行模式，不支持 vim/top 等全屏程序。': 'Interactive PTY is disabled on the peer (restart peer with --allow-pty to enable). Using command mode.',
    '被控端系统不支持 ConPTY（需要 Windows 10 1809 或更新版本）；当前使用命令行模式，不支持 vim/top 等全屏程序。': 'Peer OS does not support ConPTY (requires Windows 10 1809+). Using command mode.',
    '对端不支持真终端，已回退到命令行模式': 'Peer does not support PTY; switched to command mode'
  };

  // 参数化模板匹配规则（按顺序匹配；严禁使用 (.*?)\s* 或 (.+?)\s* 等重叠量词避免 ReDoS）
  var PATTERNS = [
    // 主题按钮提示
    [/^主题：([^（]+)（当前([^）]+)）$/, function (_, a, b, d) { return 'Theme: ' + tr(a, d) + ' (Current: ' + tr(b, d) + ')'; }],
    [/^主题：(.+)$/, function (_, a, d) { return 'Theme: ' + tr(a, d); }],

    // 版本提示
    [/^WebUI 版本:\s*(.+)$/, 'WebUI Version: $1'],
    [/^Help CLI 版本:\s*(.+)$/, 'Help CLI Version: $1'],
    [/^默认:\s*(.+)$/, 'Default: $1'],

    // 连接进度与重连
    [/^正在连接中继\s+(.+)$/, 'Connecting to relay $1'],
    [/^正在连接\s+(.+?)(\.\.\.|…)?$/, function (_, target, ell, d) { return 'Connecting to ' + tr(target.trim(), d) + (ell || ''); }],
    [/^重连中（([^，]+)，第\s*(\d+(?:\/\d+)?)\s*次失败）$/, function (_, reason, n, d) { return 'Reconnecting (' + tr(reason, d) + ', attempt ' + n + ' failed)'; }],
    [/^重连中（([^）]+)）$/, function (_, reason, d) { return 'Reconnecting (' + tr(reason, d) + ')'; }],
    [/^丢失（([^）]+)）$/, function (_, reason, d) { return 'Lost (' + tr(reason, d) + ')'; }],
    [/^连接断开：([^。；]+)。([^；]+)；正在自动重连\.\.\.$/, function (_, a, b, d) { return 'Disconnected: ' + tr(a, d) + '. ' + tr(b, d) + '; auto-reconnecting...'; }],
    [/^连接断开：([^；]+)；正在自动重连\.\.\.$/, function (_, reason, d) { return 'Disconnected: ' + tr(reason, d) + '; auto-reconnecting...'; }],
    [/^连接断开（([^）]+)）；正在自动重连\.\.\.$/, function (_, reason, d) { return 'Disconnected (' + tr(reason, d) + '); auto-reconnecting...'; }],
    [/^连接断开；正在自动重连\.\.\.$/, 'Disconnected; auto-reconnecting...'],
    [/^重连失败：([^。]+)。(.+)$/, function (_, a, b, d) { return 'Reconnect failed: ' + tr(a, d) + '. ' + tr(b, d); }],
    [/^重连失败：(.+)$/, function (_, msg, d) { return 'Reconnect failed: ' + tr(msg, d); }],
    [/^自动重连失败：([^。；]+)。([^；]+)；请处理后重新点击连接$/, function (_, a, b, d) { return 'Auto-reconnect failed: ' + tr(a, d) + '. ' + tr(b, d) + '; please resolve and click Connect again.'; }],
    [/^自动重连失败：([^；]+)；请处理后重新点击连接$/, function (_, reason, d) { return 'Auto-reconnect failed: ' + tr(reason, d) + '; please resolve and click Connect again.'; }],
    [/^自动重连失败（([^）]+)）；请处理后重新点击连接$/, function (_, reason, d) { return 'Auto-reconnect failed (' + tr(reason, d) + '); please resolve and click Connect again.'; }],
    [/^自动重连失败；请处理后重新点击连接$/, 'Auto-reconnect failed; please resolve and click Connect again.'],
    [/^请检查中继地址「([^」]+)」与网络。$/, 'Please check relay address "$1" and your network.'],
    [/^当前中继\s*(\S+)\s*不在内网\/本机。兼容模式会关闭 AAD 绑定与抗重放，中继可能借此诱导降级或篡改。仅当确认对端确为旧版、且信任该中继时继续。$/,
      'Current relay $1 is not local/LAN. Compat mode disables AAD binding and replay protection. Continue only if you trust this relay and know the peer is a legacy version.'],
    [/^\[警告\]\s*(.+)$/, function (_, msg, d) { return '[Warning] ' + tr(msg, d); }],

    // 会话建立 & WebRTC
    [/^会话已建立：对端\s+([^(]+)\(([^)]+)\)，工具协议\s*v(\d+)，通道\s*WSS\s*中继$/,
      function (_, host, ver, proto, d) { return 'Session established: peer ' + tr(host.trim(), d) + ' (' + tr(ver.trim(), d) + '), protocol v' + proto + ', via WSS relay'; }],
    [/^已连接\s+([^(]+)\(([^)]+)\)\s*—\s*工作目录\s*(.+)$/, function (_, h, v, wd) { return 'Connected to ' + h.trim() + ' (' + v.trim() + ') — Working dir ' + wd; }],
    [/^已连接对端（未能探测系统信息：([^）]+)）$/, 'Connected to peer (failed to probe system info: $1)'],
    [/^已建立\s+([^（]+)（跳过中继服务器，低延迟桌面通道已激活）$/, function (_, lbl, d) { return 'Established ' + tr(lbl.trim(), d) + ' (bypassing relay, low-latency desktop stream active)'; }],
    [/^WebRTC 直连协商未就绪（([^）]+)），继续使用中继通道。$/, function (_, reason, d) { return 'WebRTC direct negotiation not ready (' + tr(reason, d) + '); continuing over relay.'; }],
    [/^WebRTC 直连握手超时（ice=([^）]+)），继续使用中继通道。?$/, 'WebRTC direct handshake timed out (ice=$1); continuing over relay.'],
    [/^WebRTC 直连尝试失败（([^）]+)），继续使用中继通道。?$/, 'WebRTC direct attempt failed ($1); continuing over relay.'],
    [/^对端未返回应答$/, 'no answer from peer'],
    [/^WebRTC直连\s*·\s*(.+)$/, function (_, rest, d) { return 'WebRTC Direct · ' + tr(rest, d); }],
    [/^已连接\s*·\s*(.+)$/, function (_, rest, d) { return 'Connected · ' + tr(rest, d); }],
    [/^已连接（([^）]+)）(.*)$/, function (_, codec, tail, d) { return 'Connected (' + tr(codec, d) + ')' + tr(tail, d); }],

    // 远程桌面状态 / HUD / 录屏 / 显示器 / 快捷键
    [/^([^（]+)（源\s*(\d+x\d+)）(.*)$/, function (_, a, src, tail, d) { return tr(a.trim(), d) + ' (src ' + src + ')' + tr(tail, d); }],
    [/^画面更新\s+([\d.]+)\s*帧\/秒，请求\s+([\d.]+)\s*次\/秒；往返\s+(\d+)\s*ms（被控端处理\s+(\d+)\s*ms，网络\s+(\d+)\s*ms）$/, 'Update $1 fps, Poll $2/s; RTT $3 ms (Peer $4 ms, Net $5 ms)'],
    [/^画面更新\s+([\d.]+)\s*帧\/秒，请求\s+([\d.]+)\s*次\/秒；往返\s+(\d+)\s*ms$/, 'Update $1 fps, Poll $2/s; RTT $3 ms'],
    [/^显示器\s*(\d+)（主）(.*)$/, 'Display $1 (Primary)$2'],
    [/^显示器\s*(\d+)(.*)$/, 'Display $1$2'],
    [/^([^·]+)·\s*浏览器硬解$/, function (_, a, d) { return tr(a.trim(), d) + ' · Browser HW Decode'; }],
    [/^([^·]+)·\s*浏览器软解$/, function (_, a, d) { return tr(a.trim(), d) + ' · Browser SW Decode'; }],
    [/^([^%]+)%（背压跳帧）$/, '$1% (backpressure skip)'],
    [/^已保存\s+(\S+)\s*零重编码 MP4\s*录屏(.*)$/, 'Saved $1 lossless MP4 recording$2'],
    [/^已保存\s+(\S+)\s*裸流\s*录屏(.*)$/, 'Saved $1 raw stream recording$2'],
    [/^已保存\s+(\S+)\s*录屏(.*)$/, 'Saved $1 recording$2'],
    [/^连接已断开：([^。]+)。(.+)$/, function (_, a, b, d) { return 'Disconnected: ' + tr(a, d) + '. ' + tr(b, d); }],
    [/^连接已断开：(.+)$/, function (_, msg, d) { return 'Disconnected: ' + tr(msg, d); }],
    [/^绘制帧失败:\s*(.+)$/, 'Frame render failed: $1'],
    [/^无法进入全屏:\s*(.+)$/, 'Failed to enter fullscreen: $1'],
    [/^不支持的二进制帧版本:\s*(.+)$/, 'Unsupported binary frame version: $1'],
    [/^快捷键发送失败：(.+)$/, 'Failed to send shortcut: $1'],
    [/^发送方向键\s+(.+)$/, 'Send arrow key $1'],
    [/^发送\s+(.+)$/, function (_, k, d) { return 'Send ' + tr(k, d); }],
    [/^([^（]+)（对端系统不支持远程锁屏）$/, function (_, a, d) { return tr(a.trim(), d) + ' (remote lock unsupported on peer)'; }],
    [/^([^（]+)（Ctrl\+Alt\+Del 已不再作为快捷键，请删除）$/, '$1 (Ctrl+Alt+Del is no longer supported; please remove)'],
    [/^([^（]+)（macOS 对端为 Cmd\+([^）]+)）$/, '$1 (Cmd+$2 on macOS peer)'],
    [/^「([^」]+)」是系统保留键，不能添加为快捷键：(.+)$/, '"$1" is reserved by the OS and cannot be added: $2'],
    [/^右 Alt（Right Alt）$/, 'Right Alt'],
    [/^右 Win（Right Win）$/, 'Right Win'],
    [/^右 Ctrl（Right Ctrl）$/, 'Right Ctrl'],
    [/^远程桌面上传完成:\s*(.+)$/, 'Desktop upload complete: $1'],
    [/^远程桌面上传失败:\s*(.+)$/, 'Desktop upload failed: $1'],
    [/^已上传到:\s*(.+)$/, 'Uploaded to: $1'],
    [/^读取本地文件失败（暂不支持直接拖入文件夹）:\s*(.+)$/, 'Failed to read local file (dropping folders is not supported): $1'],
    [/^(\d+)\s*小时\s*(\d+)\s*分钟$/, '$1h $2m'],
    [/^(\d+)\s*分钟$/, '$1 min'],
    [/^(\d+)\s*秒$/, '$1 s'],
    [/^（兼容模式，安全防护已降级）$/, ' (Compat mode, reduced security)'],

    // 进程管理
    [/^共\s*(\d+)\s*个进程，匹配\s*(\d+)（超出采样上限，列表不完整）$/, '$1 total, $2 matched (truncated at sample limit)'],
    [/^共\s*(\d+)\s*个进程，匹配\s*(\d+)$/, '$1 total, $2 matched'],
    [/^共\s*(\d+)\s*个进程（超出采样上限，列表不完整）$/, '$1 processes (truncated at sample limit)'],
    [/^共\s*(\d+)\s*个进程$/, '$1 processes'],
    [/^第\s*(\d+)\s*\/\s*(\d+)\s*页$/, 'Page $1 / $2'],
    [/^第\s*(\d+)\s*页$/, 'Page $1'],
    [/^已复制 PID\s+(\d+)$/, 'Copied PID $1'],
    [/^进程信息\s+(.+)$/, 'Process Info $1'],
    [/^进程\s+(\d+)$/, 'Process $1'],
    [/^正在向 PID\s+(\d+)\s*发送结束命令…$/, 'Sending terminate signal to PID $1…'],
    [/^结束进程\s+(\d+)\s*失败：(.+)$/, function (_, pid, err, d) { return 'Failed to kill process ' + pid + ': ' + tr(err, d); }],
    [/^已向进程\s+(\d+)\s*发送结束命令$/, 'Terminate signal sent to process $1'],
    [/^PID\s+(\d+)\s*可能是当前协助会话的被控端进程，结束后连接会立即断开。确定要结束它吗？$/, 'PID $1 may be the active remote assist process. Killing it will immediately disconnect your session. Continue?'],
    [/^路径:\s*(.*)$/, 'Path: $1'],
    [/^父进程 PID:\s*(.*)$/, 'Parent PID: $1'],
    [/^启动用户:\s*(.*)$/, 'User: $1'],
    [/^创建时间:\s*(.*)$/, 'Started: $1'],
    [/^线程数:\s*(.*)$/, 'Threads: $1'],
    [/^工作集:\s*(.*)$/, 'Working Set: $1'],
    [/^系统信息:\s*(.*)$/, 'System Info: $1'],

    // 文件 / 目录树 / 搜索 / 上传下载
    [/^本地磁盘(\s*\([A-Za-z]:\))$/, 'Local Disk$1'],
    [/^目录不可访问：(.+)$/, 'Directory inaccessible: $1'],
    [/^([^—]+)—\s*可用\s*([^/]+)\/\s*共\s*([^（]+)（已用\s*([^）]+)）$/, function (_, drv, free, tot, used) {
      var drvName = drv.trim().replace(/^本地磁盘(\s*\([A-Za-z]:\))?$/, 'Local Disk$1');
      return drvName + ' — ' + free.trim() + ' free / ' + tot.trim() + ' total (' + used.trim() + ' used)';
    }],
    [/^图片\s+(.+)$/, 'Image $1'],
    [/^文本试读\s+([^/]+)\/\s*未完$/, function (_, sz) { return 'Text preview ' + sz.trim() + ' / more'; }],
    [/^文本试读\s+(.+)$/, 'Text preview $1'],
    [/^已加载\s+([^，]+)，还有更多$/, 'Loaded $1 (more available)'],
    [/^已加载\s+(.+)$/, 'Loaded $1'],
    [/^已保存:\s*(.+)$/, 'Saved: $1'],
    [/^保存失败:\s*(.+)$/, 'Save failed: $1'],
    [/^上传中:\s*(.+)$/, 'Uploading: $1'],
    [/^上传完成:\s*(.+)$/, 'Uploaded: $1'],
    [/^上传失败:\s*(.+)$/, 'Upload failed: $1'],
    [/^读取本地文件失败:\s*(.+)$/, 'Failed to read local file: $1'],
    [/^已开始下载:\s*(.+)$/, 'Download started: $1'],
    [/^文件下载失败:\s*(.+)$/, function (_, e, d) { return 'File download failed: ' + tr(e, d); }],
    [/^文件下载异常:\s*(.+)$/, function (_, e, d) { return 'File download error: ' + tr(e, d); }],
    [/^下载失败：(.+)$/, function (_, e, d) { return 'Download failed: ' + tr(e, d); }],
    [/^(\d+)\s*条匹配\s*\(已截断\)$/, '$1 matches (truncated)'],
    [/^(\d+)\s*条匹配$/, '$1 matches'],
    [/^(\d+)\s*条（已截断，共\s*(\d+)\s*条，可调 max_entries）$/, '$1 items (truncated from $2; adjust max_entries)'],
    [/^(\d+)\s*条$/, '$1 items'],
    [/^\.\.\.（共\s*(\d+)\s*项）$/, '... ($1 items total)'],

    // 终端 & PTY
    [/^探测远端失败:\s*(.+)$/, 'Failed to probe remote peer: $1'],
    [/^cd:\s*找不到目录\s+([^:]+):\s*没有那个目录$/, 'cd: directory not found: $1'],
    [/^无法执行:\s*(.+)$/, 'Execution failed: $1'],
    [/^\[退出码\s+(-?\d+)\]$/, '[exit code $1]'],
    [/^命令行模式：(.+)$/, function (_, r, d) { return 'Command mode: ' + tr(r, d); }],
    [/^终端组件加载失败，已回退到命令行模式:\s*(.+)$/, 'Failed to load terminal component; switched to command mode: $1'],
    [/^被控端无法启动 shell（([^）]+)）；当前使用命令行模式，不支持 vim\/top 等全屏程序。$/, 'Peer failed to start shell ($1); using command mode.'],
    [/^真终端不可用（([^）]+)）；当前使用命令行模式，不支持 vim\/top 等全屏程序。$/, 'Interactive PTY unavailable ($1); using command mode.'],
    [/^\[连接中断:\s*([^；]+)；恢复连接后自动重新开始，或按回车重试\]$/, function (_, w, d) { return '[Connection lost: ' + tr(w, d) + '; will restart on reconnect or press Enter to retry]'; }],
    [/^\[会话中断:\s*([^；]+)；按回车重新开始\]$/, function (_, w, d) { return '[Session interrupted: ' + tr(w, d) + '; press Enter to restart]'; }],
    [/^发送失败：(.+)$/, function (_, e, d) { return 'Send failed: ' + tr(e, d); }],

    // 日志 / Worker / 升级
    [/^已复制\s*(\d+)\s*条日志$/, 'Copied $1 log entries'],
    [/^Worker 运行异常:\s*(.+)$/, 'Worker runtime error: $1'],
    [/^Worker 错误:\s*(.+)$/, 'Worker error: $1'],
    [/^应急 Web 模式不支持接口:\s*(.+)$/, 'Endpoint not supported in Web WASM mode: $1'],
    [/^连接失败:\s*(.+)$/, function (_, e, d) { return 'Connection failed: ' + tr(e, d); }],
    [/^远程桌面流结束\/失败:\s*(.+)$/, function (_, e, d) { return 'Desktop stream ended/failed: ' + tr(e, d); }],
    [/^加载 remote_help\.wasm 失败 \(HTTP (\d+)\)(?:，.*)?$/, 'Failed to load remote_help.wasm (HTTP $1).'],
    [/^无法创建 WebSocket \(([^)]+)\): (.+)$/, 'Failed to create WebSocket ($1): $2'],
    [/^连接中继 WebSocket 超时 \(([^)]+)\)$/, 'Relay WebSocket connection timed out ($1)'],
    [/^WebSocket 已关闭 \(code=(\d+)(?:,\s*reason=(.*))?\)$/, function (_, code, reason) {
      return 'WebSocket closed (code=' + code + (reason ? ', reason=' + reason : '') + ')';
    }],
    [/^中继连接已断开:\s*(.+)$/, function (_, r, d) { return 'Relay disconnected: ' + tr(r, d); }],
    [/^无法连接中继 WebSocket \(([^)]+)\)，请确认中继开启了 --web \/ --web-listen、证书受浏览器信任，跨域访问时已配 --web-origins$/, 'Cannot connect to relay WebSocket ($1). Verify relay availability and TLS certificate.'],
    [/^中继 WebSocket 握手失败 \(code=(\d+)\)$/, 'Relay WebSocket handshake failed (code=$1)'],
    [/^中继地址格式无效:\s*(.+)$/, 'Invalid relay URL: $1'],
    [/^中继地址仅支持 ws:\/\/ 或 wss:\/\/ 协议$/, 'Relay URL must use ws:// or wss://'],
    [/^中继地址缺少有效主机名或包含非法凭据$/, 'Relay URL is missing a valid host or contains disallowed credentials'],
    [/^HTTPS 页面仅允许连接 wss:\/\/ 加密中继地址$/, 'HTTPS pages only allow encrypted wss:// relay URLs'],
    [/^连接中继服务器超时 \(([^)]+)\)$/, 'Timed out connecting to relay ($1)'],
    [/^连接中继服务器失败 \(([^)]+)\)$/, 'Failed to connect to relay ($1)'],
    [/^中继连接被关闭 \(code=(\d+)(?:,\s*(.*))?\)$/, function (_, code, reason) {
      return 'Relay connection closed (code=' + code + (reason ? ', ' + reason : '') + ')';
    }],
    [/^正在自动测速选优（国内节点优先：([^）]+)）(?:\.\.\.|…)?$/, function (_, list, d) { return 'Auto-selecting fastest relay (' + tr(list, d) + ')…'; }],
    [/^已自动接入最快节点\s+([^(]+)\(([^)]+)\)$/, function (_, lbl, detail) { return 'Connected to fastest relay ' + translateNodeLabel('', lbl.trim()) + ' (' + detail.trim() + ')'; }],
    [/^所有候选节点均连接失败：(.+)$/, function (_, r, d) { return 'All relay candidates failed: ' + tr(r, d); }],
    [/^自动选优连接中继超时（请检查网络或手动指定节点）$/, 'Auto-select relay timed out (check network or choose a node manually)'],
    [/^没有可用的中继节点$/, 'No relay nodes available'],
    [/^连接已被新操作取代$/, 'Connection superseded by a newer request'],
    [/^连接已取消$/, 'Connection canceled'],
    [/^全部节点$/, 'all nodes'],
    [/^网络不可达$/, 'network unreachable'],
    [/^当前站点$/, 'Current site'],
    [/^远端 share\s+([^，]+)，当前 help\s+(.+)$/, 'Remote share $1, current help $2'],
    [/^升级失败: HTTP\s+(.+)$/, 'Upgrade failed: HTTP $1'],
    [/^share 已升级到\s+([^（]+)（SHA256 已校验）$/, 'share upgraded to $1 (SHA256 verified)'],
    [/^share 已升级到\s+(.+)$/, 'share upgraded to $1'],
    [/^正在提交本地升级包\s+(.+)$/, 'Uploading local package $1'],
    [/^一键升级请求失败:\s*(.+)$/, 'Auto-upgrade request failed: $1'],
    [/^升级请求失败:\s*(.+)$/, 'Upgrade request failed: $1'],
    [/^将?自动下载对端系统架构对应的最新官方版本、校验 SHA256 后上传并热升级远端 share。继续吗？([\s\S]*)$/, function (_, note, d) {
      var head = 'Download the latest official release for the peer architecture, verify SHA256, and hot-upgrade the remote share. Continue?';
      return note ? head + tr(note, d) : head;
    }],
    [/^将\s+([^\s]+)\s*传到远端，验证后以先建后断方式升级 share。继续吗？([\s\S]*)$/, function (_, pkg, note, d) {
      var head = 'Upload ' + pkg + ' to the remote peer and perform a make-before-break upgrade of share. Continue?';
      return note ? head + tr(note, d) : head;
    }]
  ];

  // 常见节点中文名 -> 英文名映射
  var NODE_LABEL_EN = {
    'B · 国内主节点': 'B · China Primary',
    'W · 武汉节点': 'W · Wuhan (CN)',
    'A · 国内备用节点': 'A · China Backup',
    'C · 新加坡节点': 'C · Singapore'
  };

  var currentLang = detectInitialLang();
  var listeners = [];
  var autoDomEnabled = false;
  var observer = null;
  var origTextMap = typeof WeakMap === 'function' ? new WeakMap() : null;
  var lastAppliedTextMap = typeof WeakMap === 'function' ? new WeakMap() : null;
  var origAttrMap = typeof WeakMap === 'function' ? new WeakMap() : null;
  var lastAppliedAttrMap = typeof WeakMap === 'function' ? new WeakMap() : null;
  var origI18nTextMap = typeof WeakMap === 'function' ? new WeakMap() : null;
  var origI18nAttrMap = typeof WeakMap === 'function' ? new WeakMap() : null;
  var origTitle = '';
  var confirmWrapped = false;

  // 对以 " · " 分隔的 HUD / 状态段进行 O(n) 安全翻译（零回溯）
  var DOT_TOKEN_MAP = {
    'WebRTC直连': 'WebRTC Direct',
    'WebRTC局域网直连': 'WebRTC LAN Direct',
    'JPEG(轮询)': 'JPEG (Poll)',
    '静止': 'Idle',
    '已降质': 'Degraded',
    '浏览器硬解': 'Browser HW Decode',
    '浏览器软解': 'Browser SW Decode',
    '已连接': 'Connected',
    'UDP中转': 'UDP Relay',
    '中转': 'Relay'
  };

  function trimParts(s) {
    var start = 0;
    var end = s.length;
    while (start < end && s.charCodeAt(start) <= 32) start++;
    while (end > start && s.charCodeAt(end - 1) <= 32) end--;
    return [s.slice(0, start), s.slice(start, end), s.slice(end)];
  }

  function tr(input, depth) {
    if (input === null || input === undefined) return '';
    var s = String(input);
    var d = depth || 0;
    if (currentLang !== 'en' || d > MAX_TR_DEPTH || s.length > MAX_TR_LEN + 64 || !HAS_ZH.test(s)) return s;

    var parts3 = trimParts(s);
    var lead = parts3[0];
    var core = parts3[1];
    var trail = parts3[2];
    if (!core || core.length > MAX_TR_LEN) return s;

    if (Object.prototype.hasOwnProperty.call(EXACT, core)) {
      return lead + EXACT[core] + trail;
    }

    for (var i = 0; i < PATTERNS.length; i++) {
      var re = PATTERNS[i][0];
      var rep = PATTERNS[i][1];
      var m = re.exec(core);
      if (m) {
        if (typeof rep === 'function') {
          var args = m.slice();
          args.push(d + 1);
          return lead + rep.apply(null, args) + trail;
        }
        return lead + core.replace(re, rep) + trail;
      }
    }

    // 含 " · " 的复合状态段（如 30.0 fps · 1.2 MB/s · 1280x720（源 1920x1080） · JPEG(轮询) · 静止 · 已降质）
    if (core.indexOf('·') >= 0) {
      var parts = core.split(/\s*·\s*/);
      if (parts.length > 1 && parts.length <= 12) {
        var dotChanged = false;
        for (var p = 0; p < parts.length; p++) {
          var part = parts[p];
          if (!part || !HAS_ZH.test(part)) continue;
          var mapped = Object.prototype.hasOwnProperty.call(DOT_TOKEN_MAP, part)
            ? DOT_TOKEN_MAP[part]
            : tr(part, d + 1);
          if (mapped !== part) {
            parts[p] = mapped;
            dotChanged = true;
          }
        }
        if (dotChanged) {
          var joined = parts[0] === ''
            ? ('· ' + parts.slice(1).join(' · '))
            : parts.join(' · ');
          return lead + joined + trail;
        }
      }
    }

    // 通用中文冒号拼接兜底（使用 O(n) indexOf + 深度限制，杜绝递归爆栈与 ReDoS）
    var colonIdx = core.indexOf('：');
    if (colonIdx > 0 && colonIdx < core.length - 1 && d < MAX_TR_DEPTH) {
      var left = core.slice(0, colonIdx);
      var right = core.slice(colonIdx + 1);
      var tLeft = tr(left, d + 1);
      var tRight = tr(right, d + 1);
      if (tLeft !== left || tRight !== right) {
        return lead + tLeft + ': ' + tRight + trail;
      }
    }

    // 多行提示兜底（如桌面信号 title、连接信息多行文本；超过行数上限视为正文不翻译）
    if (core.indexOf('\n') >= 0) {
      var lines = core.split('\n');
      if (lines.length <= MAX_TR_LINES) {
        var changed = false;
        for (var j = 0; j < lines.length; j++) {
          var tl = tr(lines[j], d + 1);
          if (tl !== lines[j]) {
            lines[j] = tl;
            changed = true;
          }
        }
        if (changed) return lead + lines.join('\n') + trail;
      }
    }

    return s;
  }

  function translateNodeLabel(code, zhLabel, enMap) {
    var upper = String(code || '').toUpperCase();
    if (currentLang !== 'en') {
      return zhLabel || (upper ? ('节点 ' + upper) : '');
    }
    if (enMap && typeof enMap === 'object') {
      if (code && Object.prototype.hasOwnProperty.call(enMap, code) && enMap[code]) return enMap[code];
      if (upper && Object.prototype.hasOwnProperty.call(enMap, upper) && enMap[upper]) return enMap[upper];
    }
    if (zhLabel && Object.prototype.hasOwnProperty.call(NODE_LABEL_EN, zhLabel)) {
      return NODE_LABEL_EN[zhLabel];
    }
    if (zhLabel && /^节点\s+([A-Za-z0-9_-]+)$/.test(zhLabel)) {
      return zhLabel.replace(/^节点\s+/, 'Node ');
    }
    if (zhLabel && !HAS_ZH.test(zhLabel)) return zhLabel;
    return upper ? ('Node ' + upper) : tr(zhLabel || '');
  }

  function t(zh, en) {
    return currentLang === 'en' ? en : zh;
  }

  function syncHtmlLang() {
    try {
      if (typeof document !== 'undefined' && document.documentElement) {
        document.documentElement.lang = currentLang === 'en' ? 'en' : 'zh-CN';
        document.documentElement.setAttribute('data-lang', currentLang);
      }
    } catch (_) {}
  }

  // ---- 原生 data-i18n-en 属性翻译（/share 等页面）----

  function applyI18nAttrs(container) {
    if (typeof document === 'undefined') return;
    var rootEl = container || document;
    var nodes = rootEl.querySelectorAll('[data-i18n-en]');
    for (var i = 0; i < nodes.length; i++) {
      var el = nodes[i];
      if (origI18nTextMap && !origI18nTextMap.has(el)) {
        origI18nTextMap.set(el, el.textContent);
      }
      var zhText = origI18nTextMap ? origI18nTextMap.get(el) : el.textContent;
      var nextText = currentLang === 'en' ? el.getAttribute('data-i18n-en') : zhText;
      if (nextText !== null && el.textContent !== nextText) {
        el.textContent = nextText;
      }
    }

    var attrPairs = [
      ['title', 'data-i18n-title-en'],
      ['placeholder', 'data-i18n-placeholder-en'],
      ['aria-label', 'data-i18n-aria-en']
    ];
    for (var p = 0; p < attrPairs.length; p++) {
      var attr = attrPairs[p][0];
      var dataAttr = attrPairs[p][1];
      var els = rootEl.querySelectorAll('[' + dataAttr + ']');
      for (var k = 0; k < els.length; k++) {
        var target = els[k];
        var saved = origI18nAttrMap ? origI18nAttrMap.get(target) : null;
        if (origI18nAttrMap && !saved) {
          saved = {};
          origI18nAttrMap.set(target, saved);
        }
        if (saved && !Object.prototype.hasOwnProperty.call(saved, attr)) {
          saved[attr] = target.getAttribute(attr);
        }
        var nextVal = currentLang === 'en'
          ? target.getAttribute(dataAttr)
          : (saved ? saved[attr] : target.getAttribute(attr));
        if (nextVal !== null && nextVal !== undefined) {
          if (target.getAttribute(attr) !== nextVal) {
            target.setAttribute(attr, nextVal);
          }
        } else if (saved && saved[attr] === null && target.hasAttribute(attr)) {
          target.removeAttribute(attr);
        }
      }
    }
  }

  // ---- 自动 DOM 翻译（用于 / 复用桌面端 assets.go 的场景）----

  var SKIP_TAGS = { SCRIPT: 1, STYLE: 1, TEXTAREA: 1, PRE: 1, SVG: 1, NOSCRIPT: 1 };
  var SKIP_IDS = { 'xterm-host': 1, fEditor: 1, deskWho: 1, fpath: 1, assistCode: 1 };
  var WATCH_ATTRS = ['title', 'placeholder', 'aria-label'];
  var FILE_LOADING_TEXTS = { '加载中...': 1, '读取中...': 1, '按文本读取中...': 1 };

  function shouldSkipSubtree(el) {
    if (!el || el.nodeType !== 1) return false;
    if (SKIP_TAGS[el.tagName]) return true;
    if (el.id && SKIP_IDS[el.id]) return true;
    if (el.hasAttribute && el.hasAttribute('data-i18n-skip')) return true;
    return false;
  }

  function isInsideSkippedSubtree(node) {
    var cur = node && node.nodeType === 1 ? node : (node && node.parentElement);
    while (cur && cur.nodeType === 1) {
      if (shouldSkipSubtree(cur)) return true;
      cur = cur.parentElement;
    }
    return false;
  }

  // 精细保护远端用户数据容器（文件内容、终端 stdout、搜索命中内容、目录树文件名、进程数据列），
  // 仅允许翻译其中明确的 UI 提示/按钮/状态标签。
  function shouldSkipTextNode(node) {
    if (!node || node.nodeType !== 3) return true;
    var parent = node.parentElement;
    if (!parent || isInsideSkippedSubtree(parent)) return true;

    // 1. 文件内容区 #file-content：仅翻译按钮、.meta/.err 提示或单节点加载状态
    var fileBox = parent.closest ? parent.closest('#file-content') : null;
    if (fileBox) {
      if (parent.tagName === 'BUTTON' || parent.classList.contains('meta') || parent.classList.contains('err')) {
        return false;
      }
      if (parent === fileBox && fileBox.childNodes.length === 1) {
        var trimmed = (node.nodeValue || '').trim();
        var savedOrig = origTextMap ? origTextMap.get(node) : '';
        if (FILE_LOADING_TEXTS[trimmed] || (savedOrig && FILE_LOADING_TEXTS[savedOrig.trim()])) {
          return false;
        }
      }
      return true;
    }

    // 2. 非 PTY 命令行输出 #term-log：仅翻译系统状态 span（.meta / .err / .ok），绝不改写命令 stdout 或 tail 日志正文
    var termLogEl = parent.closest ? parent.closest('#term-log') : null;
    if (termLogEl) {
      return !(parent.tagName === 'SPAN' && (
        parent.classList.contains('meta') ||
        parent.classList.contains('err') ||
        parent.classList.contains('ok')
      ));
    }

    // 3. 搜索结果 #search-output：仅翻译 .meta / .err 汇总提示，跳过命中路径与代码行
    var searchOut = parent.closest ? parent.closest('#search-output') : null;
    if (searchOut) {
      return !(parent.classList.contains('meta') || parent.classList.contains('err'));
    }

    // 4. 目录树 #tree：绝不翻译 .tfile / .tdir:not(.tdrv) 中的远端文件名与目录名；
    //    .tdir.tdrv 仅允许翻译 .drv-name 中的“本地磁盘”或“本地磁盘 (X:)”（保护用户自定义卷标与 .drv-sp 容量）
    var treeEl = parent.closest ? parent.closest('#tree') : null;
    if (treeEl) {
      if (parent.closest('.tloading')) return false;
      if (parent.closest('.tfile')) return true;
      var tdir = parent.closest('.tdir');
      if (tdir) {
        if (!tdir.classList.contains('tdrv') || !parent.classList.contains('drv-name')) return true;
        var drvTxt = (node.nodeValue || '').trim();
        var drvOrig = origTextMap ? (origTextMap.get(node) || '').trim() : '';
        var localDiskRe = /^本地磁盘(\s*\([A-Za-z]:\))?$/;
        return !(localDiskRe.test(drvTxt) || localDiskRe.test(drvOrig));
      }
    }

    // 5. 进程表主体 #procBody：仅翻译 .p-badge（被控端）和 .p-empty（加载中/无匹配），跳过进程名/用户/命令行
    var procBody = parent.closest ? parent.closest('#procBody') : null;
    if (procBody) {
      return !(parent.closest('.p-badge') || parent.closest('.p-empty'));
    }

    return false;
  }

  function processTextNode(node, fromObserver) {
    if (shouldSkipTextNode(node)) return;
    var val = node.nodeValue || '';
    if (!val.trim()) return;

    var isSelfApplied = !!(lastAppliedTextMap && lastAppliedTextMap.has(node) && lastAppliedTextMap.get(node) === val);
    // 异步 MutationObserver 收到自身写入的回声：直接跳过
    if (fromObserver && isSelfApplied) {
      return;
    }

    if (origTextMap) {
      if (isSelfApplied) {
        // 显式切换语言重绘：沿用 origTextMap 中的原始中文，绝不用半翻译文本覆盖
        if (!origTextMap.has(node)) return;
      } else if (HAS_ZH.test(val)) {
        origTextMap.set(node, val);
      } else if (origTextMap.has(node)) {
        // 业务代码将节点改为了全新的非中文内容：解除旧映射，不再用过期中文回写
        if (val !== origTextMap.get(node)) {
          origTextMap.delete(node);
          if (lastAppliedTextMap) lastAppliedTextMap.delete(node);
          return;
        }
      } else {
        return;
      }
    } else if (!HAS_ZH.test(val)) {
      return;
    }

    var zh = origTextMap ? origTextMap.get(node) : val;
    if (!zh) return;
    var target = currentLang === 'en' ? tr(zh) : zh;
    if (lastAppliedTextMap) lastAppliedTextMap.set(node, target);
    if (node.nodeValue !== target) {
      node.nodeValue = target;
    }
  }

  function processElementAttrs(el, fromObserver) {
    if (!el || el.nodeType !== 1 || isInsideSkippedSubtree(el)) return;
    if (el.hasAttribute('data-i18n-en') || el.hasAttribute('data-i18n-title-en') ||
        el.hasAttribute('data-i18n-placeholder-en') || el.hasAttribute('data-i18n-aria-en')) {
      return;
    }
    // 跳过目录树非驱动器节点与进程数据行的属性（如完整文件路径 / 命令行 title）
    if (el.classList && (el.classList.contains('tfile') || (el.classList.contains('tdir') && !el.classList.contains('tdrv')) ||
        el.classList.contains('p-cmd') || el.classList.contains('p-name'))) {
      return;
    }

    var saved = origAttrMap ? origAttrMap.get(el) : null;
    var lastMap = lastAppliedAttrMap ? lastAppliedAttrMap.get(el) : null;

    for (var i = 0; i < WATCH_ATTRS.length; i++) {
      var attr = WATCH_ATTRS[i];
      if (!el.hasAttribute(attr)) continue;
      var cur = el.getAttribute(attr) || '';

      var isSelfApplied = !!(lastMap && Object.prototype.hasOwnProperty.call(lastMap, attr) && lastMap[attr] === cur);
      if (fromObserver && isSelfApplied) {
        continue;
      }

      if (isSelfApplied) {
        if (!saved || !Object.prototype.hasOwnProperty.call(saved, attr)) continue;
      } else if (HAS_ZH.test(cur)) {
        if (origAttrMap) {
          if (!saved) {
            saved = {};
            origAttrMap.set(el, saved);
          }
          saved[attr] = cur;
        }
      } else if (saved && Object.prototype.hasOwnProperty.call(saved, attr)) {
        // 业务代码将属性覆写为新的非中文值：清理旧映射，绝不回滚覆盖
        if (cur !== saved[attr]) {
          delete saved[attr];
          if (lastMap) delete lastMap[attr];
          continue;
        }
      } else {
        continue;
      }

      var zh = (saved && Object.prototype.hasOwnProperty.call(saved, attr)) ? saved[attr] : cur;
      var next = currentLang === 'en' ? tr(zh) : zh;
      if (lastAppliedAttrMap) {
        if (!lastMap) {
          lastMap = {};
          lastAppliedAttrMap.set(el, lastMap);
        }
        lastMap[attr] = next;
      }
      if (cur !== next) {
        el.setAttribute(attr, next);
      }
    }
  }

  function walkAndTranslate(node, fromObserver) {
    if (!node) return;
    if (node.nodeType === 3) {
      processTextNode(node, fromObserver);
      return;
    }
    if (node.nodeType !== 1) return;
    if (shouldSkipSubtree(node)) return;
    processElementAttrs(node, fromObserver);
    var child = node.firstChild;
    while (child) {
      var next = child.nextSibling;
      walkAndTranslate(child, fromObserver);
      child = next;
    }
  }

  function syncDocumentTitle() {
    if (typeof document === 'undefined') return;
    var cur = document.title || '';
    if (HAS_ZH.test(cur)) {
      origTitle = cur;
    }
    if (!origTitle) return;
    var target = currentLang === 'en' ? tr(origTitle) : origTitle;
    if (document.title !== target) {
      document.title = target;
    }
  }

  function enableAutoDom() {
    if (autoDomEnabled || typeof document === 'undefined' || !document.body) return;
    autoDomEnabled = true;

    if (!confirmWrapped && typeof window !== 'undefined' && typeof window.confirm === 'function') {
      confirmWrapped = true;
      var nativeConfirm = window.confirm.bind(window);
      window.confirm = function (msg) {
        return nativeConfirm(currentLang === 'en' ? tr(msg) : msg);
      };
    }

    syncDocumentTitle();
    walkAndTranslate(document.body, false);

    if (typeof MutationObserver === 'function') {
      observer = new MutationObserver(function (records) {
        for (var i = 0; i < records.length; i++) {
          var rec = records[i];
          if (rec.type === 'characterData') {
            processTextNode(rec.target, true);
          } else if (rec.type === 'attributes') {
            processElementAttrs(rec.target, true);
          } else if (rec.type === 'childList') {
            for (var j = 0; j < rec.addedNodes.length; j++) {
              walkAndTranslate(rec.addedNodes[j], true);
            }
          }
        }
      });
      observer.observe(document.body, {
        subtree: true,
        childList: true,
        characterData: true,
        attributes: true,
        attributeFilter: WATCH_ATTRS
      });
    }
  }

  function updateLangButtons() {
    if (typeof document === 'undefined') return;
    var btns = document.querySelectorAll('[data-rat-lang-toggle]');
    for (var i = 0; i < btns.length; i++) {
      var btn = btns[i];
      btn.textContent = currentLang === 'en' ? '中文' : 'EN';
      var tip = currentLang === 'en' ? 'Switch to Chinese (切换为中文)' : '切换为英文 (Switch to English)';
      btn.title = tip;
      btn.setAttribute('aria-label', tip);
    }
  }

  function bindLangButton(btn) {
    if (!btn || btn.dataset.ratLangBound) return;
    btn.dataset.ratLangBound = '1';
    btn.setAttribute('data-rat-lang-toggle', '1');
    btn.setAttribute('data-i18n-skip', '1');
    btn.addEventListener('click', function () {
      toggleLang();
    });
    updateLangButtons();
  }

  function setLang(lang, opts) {
    var next = normalizeLang(lang);
    if (!next) return currentLang;
    var o = opts || {};
    var changed = next !== currentLang;
    currentLang = next;
    if (o.persist !== false) {
      try {
        if (typeof localStorage !== 'undefined' && localStorage) {
          localStorage.setItem(STORAGE_KEY, next);
        }
      } catch (_) {}
    }
    try {
      if (typeof sessionStorage !== 'undefined' && sessionStorage) {
        sessionStorage.setItem(SESSION_KEY, next);
      }
    } catch (_) {}
    // 无论本页点击还是跨标签页 storage 同步，均更新地址栏中旧的 ?lang=，避免刷新回退
    try {
      if (typeof location !== 'undefined' && typeof history !== 'undefined' && history.replaceState) {
        var sp = new URLSearchParams(location.search);
        if (sp.has('lang')) {
          sp.set('lang', next);
          var qs = sp.toString();
          history.replaceState(null, '', (location.pathname || '/') + (qs ? '?' + qs : '') + (location.hash || ''));
        }
      }
    } catch (_) {}

    syncHtmlLang();
    updateLangButtons();
    applyI18nAttrs();
    if (autoDomEnabled && typeof document !== 'undefined' && document.body) {
      syncDocumentTitle();
      walkAndTranslate(document.body);
    }

    if (changed || o.forceNotify) {
      for (var i = 0; i < listeners.length; i++) {
        try { listeners[i](currentLang); } catch (_) {}
      }
      try {
        if (typeof window !== 'undefined' && typeof CustomEvent === 'function') {
          window.dispatchEvent(new CustomEvent('rat-lang-change', { detail: { lang: currentLang } }));
        }
      } catch (_) {}
    }
    return currentLang;
  }

  function toggleLang() {
    return setLang(currentLang === 'en' ? 'zh' : 'en');
  }

  function onChange(fn) {
    if (typeof fn !== 'function') return function () {};
    listeners.push(fn);
    return function () {
      var idx = listeners.indexOf(fn);
      if (idx >= 0) listeners.splice(idx, 1);
    };
  }

  // 跨标签页同步语言切换（例如同时打开 `/` 与 `/share`）
  try {
    if (typeof window !== 'undefined' && window.addEventListener) {
      window.addEventListener('storage', function (ev) {
        if (ev && ev.key === STORAGE_KEY) {
          var next = normalizeLang(ev.newValue);
          if (next && next !== currentLang) {
            setLang(next, { persist: false });
          }
        }
      });
    }
  } catch (_) {}

  syncHtmlLang();

  var api = {
    getLang: function () { return currentLang; },
    isEn: function () { return currentLang === 'en'; },
    setLang: setLang,
    toggleLang: toggleLang,
    onChange: onChange,
    t: t,
    tr: tr,
    translateNodeLabel: translateNodeLabel,
    applyI18nAttrs: applyI18nAttrs,
    enableAutoDom: enableAutoDom,
    bindLangButton: bindLangButton,
    updateLangButtons: updateLangButtons,
    syncDocumentTitle: syncDocumentTitle,
    _EXACT: EXACT,
    _PATTERNS: PATTERNS
  };

  if (typeof module !== 'undefined' && module.exports) {
    module.exports = api;
  } else if (root) {
    root.RatI18n = api;
  }
})(typeof window !== 'undefined' ? window : (typeof globalThis !== 'undefined' ? globalThis : null));
