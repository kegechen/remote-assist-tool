/*
 * Remote Assist 浏览器共享端（/share）主线程控制器：
 *   - 负责中继节点选择、协助码展示、实时审计日志；
 *   - 负责屏幕/摄像头采集（getDisplayMedia / getUserMedia）+ RATF 帧编码（WebCodecs H.264 Annex-B / Canvas JPEG）；
 *   - 负责授权目录（File System Access API）与多选文件/图片虚拟根目录的 8 项文件工具实现。
 */
(function () {
  'use strict';

  const $ = (s) => document.querySelector(s);
  const i18nT = (zh, en) => (window.RatI18n ? window.RatI18n.t(zh, en) : zh);
  const i18nTr = (s) => (window.RatI18n ? window.RatI18n.tr(s) : String(s || ''));
  const i18nNodeLabel = (code, zhLabel, enMap) => (
    window.RatI18n ? window.RatI18n.translateNodeLabel(code, zhLabel, enMap) : (zhLabel || ('节点 ' + code))
  );

  const DESK_CODEC_JPEG = 1;
  const DESK_CODEC_H264 = 2;
  const DESK_FLAG_KEY = 1 << 1;
  const DESK_FLAG_UNCHANGED = 1 << 2;
  const RATF_HEADER_SIZE = 36;
  const WEBRTC_ICE_SERVERS = [
    { urls: 'stun:stun.cloudflare.com:3478' },
    { urls: 'stun:stun.l.google.com:19302' },
  ];
  const WEBRTC_CHUNK_MAGIC = 0x52; // 'R'
  const WEBRTC_CHUNK_HDR = 13; // [1B magic][4B sid][4B frameId][2B idx][2B total]
  const WEBRTC_SAFE_MAX_MSG = 16384; // RFC 8831 跨浏览器安全下限 16 KiB
  const WEBRTC_MAX_FRAME_BYTES = 16 * 1024 * 1024;
  const WEBRTC_DC_MAX_BUFFERED = 384 * 1024; // P 帧软水位线：超限丢弃保低延迟
  const WEBRTC_DC_KEY_MAX_BUFFERED = 2 * 1024 * 1024; // 关键帧（IDR）硬上限：避免高码率大关键帧被软水位线反复丢弃
  const READ_DEFAULT_CHUNK = 64 * 1024;
  const READ_MAX_CHUNK = 1024 * 1024;
  const TAIL_MAX_BYTES = 64 * 1024;
  const GREP_MAX_FILE_BYTES = 8 * 1024 * 1024;
  const GREP_MAX_LINE_LEN = 500;
  const GREP_MAX_FILES = 5000;
  const GREP_MAX_SCAN_LINE_CHARS = 8192;
  const GREP_DEADLINE_MS = 15000;
  const MD5_CHUNK_BYTES = 2 * 1024 * 1024;

  let worker = null;
  let rpcSeq = 1;
  let chunkAckSeq = 1;
  const pendingRpc = new Map();
  const pendingChunkAcks = new Map();
  const writeQueues = new Map(); // canonical relPath -> Promise（串行化同路径 write_file，避免并发 at 覆盖丢块）

  let shareActive = false;
  let shareStarting = false;
  let activeCode = '';
  let activeRelay = '';
  let activeNodeLabel = '';
  let activeNodeCode = '';
  let activeConnectMs = 0;
  let connStatusKey = 'idle'; // 'idle' | 'connecting' | 'waiting' | 'connected' | 'error'
  let peerState = 'none'; // 'none' | 'active' | 'left'
  let desktopNoticeInfo = null; // { kind: 'relay' | 'rtc', time?: string }
  let startErrorRaw = null; // { zh, en } 或 string（用于切语言时同步重译已显示的错误）
  let lastStreamStat = null; // { encLabel, isDirect, labelSuffix, fps, kbps }
  let cachedRelayCfg = null;
  let mediaStream = null;
  let mediaKind = ''; // 'screen' | 'camera'
  let mediaGen = 0;
  let captureSeq = 0;

  // 文件共享状态：dirHandle（FSA 读写目录模式）或 selectedFiles（只读虚拟目录树：webkitdirectory / 文件多选 / 拖放）
  let dirHandle = null;
  let selectedFiles = new Map(); // relPath (POSIX, 无前导/) -> File
  let virtualRootName = '';
  let allowWrite = false;

  // 进行中的流式调用（desktop_stream）：callID -> { stop(), onTick?() }
  const activeCalls = new Map();

  // WebRTC 局域网/P2P 直连状态（经已认证 E2EE 通道交换 SDP/ICE，跳过中继直推桌面流）
  let rtcPC = null;
  let rtcDC = null;
  let rtcGen = 0;
  let rtcDirectActive = false;
  let rtcPathLabel = '';
  let rtcFrameSeq = 0;
  let rtcActiveSid = 0;
  let rtcPeerGen = 0;
  let rtcPeerHost = '';
  let rtcPeerVersion = '';
  let rtcConnectTimer = 0;
  let rtcDisconnectTimer = 0;
  const RTC_STREAM_CALL_ID = '__webrtc_desk__';

  // ---------------- Worker 通信 ----------------

  function resetWorkerOnCrash(reason) {
    const dead = worker;
    worker = null;
    if (dead) {
      dead.onmessage = dead.onerror = null;
      try { dead.terminate(); } catch (_) {}
    }
    const errPayload = (reason && typeof reason === 'object' && reason.zh)
      ? reason
      : { zh: String(reason || 'WASM Worker 异常退出'), en: i18nTr(String(reason || 'WASM Worker 异常退出')) };
    const errMsg = i18nT(errPayload.zh, errPayload.en);
    for (const [id, p] of pendingRpc) {
      pendingRpc.delete(id);
      try { p.resolve({ ok: false, error: errMsg, errorI18n: errPayload }); } catch (_) {}
    }
    for (const [id, fn] of pendingChunkAcks) {
      pendingChunkAcks.delete(id);
      try { fn(-1); } catch (_) {}
    }
    resetShareState(errMsg);
  }

  function ensureWorker() {
    if (worker) return worker;
    const cur = new Worker('/assets/web/share_worker.js');
    worker = cur;
    cur.onmessage = (ev) => {
      if (worker !== cur) return;
      const m = ev.data || {};
      if (m.type === 'rpc-res') {
        const p = pendingRpc.get(m.id);
        if (p) {
          pendingRpc.delete(m.id);
          p.resolve(m.data);
        }
        return;
      }
      if (m.type === 'chunk-ack') {
        const p = pendingChunkAcks.get(m.ackId);
        if (p) {
          pendingChunkAcks.delete(m.ackId);
          p(m.queued);
        }
        return;
      }
      if (m.type === 'log') {
        appendLog(m.level || 'info', m.text || '');
        return;
      }
      if (m.type === 'event') {
        handleHostEvent(m.event, m.data);
        return;
      }
      if (m.type === 'tool-invoke') {
        handleToolInvoke(m.callID, m.tool, m.argsJSON);
        return;
      }
      if (m.type === 'tool-cancel') {
        cancelActiveCall(m.callID);
        return;
      }
      if (m.type === 'tick') {
        const c = activeCalls.get(m.callID);
        if (c && typeof c.onTick === 'function') c.onTick();
        return;
      }
      if (m.type === 'worker-error') {
        appendLog('error', i18nT('WASM Worker 异常: ', 'WASM Worker error: ') + (m.error || 'unknown'));
        resetWorkerOnCrash({ zh: '协议核心异常退出，请重新开启共享', en: 'Protocol core exited unexpectedly. Please start sharing again.' });
      }
    };
    cur.onerror = (ev) => {
      if (worker !== cur) return;
      appendLog('error', i18nT('Worker 错误: ', 'Worker error: ') + ((ev && ev.message) || 'unknown'));
      resetWorkerOnCrash({ zh: '浏览器 Worker 异常，请重新开启共享', en: 'Browser Worker error. Please start sharing again.' });
    };
    return cur;
  }

  function workerRpc(type, payload, transfer) {
    const w = ensureWorker();
    const id = rpcSeq++;
    return new Promise((resolve) => {
      pendingRpc.set(id, { resolve });
      w.postMessage(Object.assign({ type, id }, payload || {}), transfer || []);
    });
  }

  function syncPolicy() {
    const screenEnabled = !!mediaStream;
    const filesEnabled = !!dirHandle || selectedFiles.size > 0;
    const policy = {
      screen_enabled: screenEnabled,
      files_enabled: filesEnabled,
      allow_write: !!dirHandle && allowWrite,
    };
    if (worker) {
      worker.postMessage({ type: 'set-policy', policy });
    }
    return policy;
  }

  // ---------------- UI 工具函数 ----------------

  function nowHMS() {
    const d = new Date();
    const p = (n) => (n < 10 ? '0' + n : String(n));
    return p(d.getHours()) + ':' + p(d.getMinutes()) + ':' + p(d.getSeconds());
  }

  function appendLog(level, text) {
    const box = $('#auditLog');
    if (!box) return;
    const empty = box.querySelector('.log-empty');
    if (empty) empty.remove();

    const row = document.createElement('div');
    row.className = 'log-line log-lvl-' + (level || 'info');
    const t = document.createElement('span');
    t.className = 'log-time';
    t.textContent = '[' + nowHMS() + ']';
    const msg = document.createElement('span');
    msg.className = 'log-msg';
    msg.textContent = i18nTr(String(text || ''));
    row.appendChild(t);
    row.appendChild(msg);
    box.appendChild(row);

    while (box.children.length > 300) {
      box.removeChild(box.firstChild);
    }
    box.scrollTop = box.scrollHeight;
  }

  let toastTimer = null;
  function showToast(msg) {
    const el = $('#toast');
    if (!el) return;
    el.textContent = i18nTr(String(msg || ''));
    el.hidden = false;
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => { el.hidden = true; }, 2600);
  }

  function setConnStatus(state, text, key) {
    const el = $('#connStatus');
    const txt = $('#connStatusText');
    if (key) connStatusKey = key;
    if (el) el.dataset.state = state;
    if (txt) txt.textContent = text;
  }

  function renderConnStatusByKey() {
    switch (connStatusKey) {
      case 'connecting':
        setConnStatus('waiting', i18nT('正在连接中继…', 'Connecting to relay…'));
        break;
      case 'waiting':
        setConnStatus('waiting', i18nT('等待协助端加入', 'Waiting for helper'));
        break;
      case 'connected':
        setConnStatus('connected', i18nT('协助端已连接', 'Helper connected'));
        break;
      case 'error':
        setConnStatus('error', i18nT('注册失败', 'Registration failed'));
        break;
      default:
        setConnStatus('idle', i18nT('未开启共享', 'Not sharing'));
        break;
    }
  }

  function formatBytes(n) {
    if (!n || n < 0) return '0 B';
    if (n < 1024) return n + ' B';
    if (n < 1024 * 1024) return (n / 1024).toFixed(1) + ' KB';
    return (n / (1024 * 1024)).toFixed(2) + ' MB';
  }

  function detectShareHost() {
    const ua = (navigator && navigator.userAgent) || '';
    let browser = 'Browser';
    if (/Edg\//.test(ua)) browser = 'Edge';
    else if (/Chrome\//.test(ua)) browser = 'Chrome';
    else if (/Firefox\//.test(ua)) browser = 'Firefox';
    else if (/Safari\//.test(ua)) browser = 'Safari';
    // 不携带裸 "Windows" 关键词，使 help 端文件浏览器默认用虚拟 POSIX 根路径 "/" 访问授权目录。
    return 'webshare@' + browser + ' (Browser)';
  }

  function getOrCreateClientID() {
    try {
      let id = sessionStorage.getItem('rat_webshare_cid');
      if (!id) {
        const arr = new Uint8Array(8);
        crypto.getRandomValues(arr);
        id = 'webshare-' + Array.from(arr, (b) => b.toString(16).padStart(2, '0')).join('');
        sessionStorage.setItem('rat_webshare_cid', id);
      }
      return id;
    } catch (_) {
      return '';
    }
  }

  function sendStatsEvent(payload) {
    try {
      fetch('/_stats/event', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(payload),
        keepalive: true,
        credentials: 'omit',
      }).catch(() => {});
    } catch (_) {}
  }

  // ---------------- 中继节点加载 ----------------

  function renderRelayOptions(cfg) {
    const sel = $('#relaySelect');
    if (!sel) return;
    const prevVal = sel.value;

    sel.innerHTML = '';
    const seen = new Set();
    const addOpt = (label, value) => {
      if (value && seen.has(value)) return;
      if (value) seen.add(value);
      const opt = document.createElement('option');
      opt.textContent = label;
      opt.value = value;
      sel.appendChild(opt);
    };

    const nodes = (cfg && cfg.nodes && typeof cfg.nodes === 'object') ? cfg.nodes : {};
    const nodeLabels = (cfg && cfg.nodeLabels && typeof cfg.nodeLabels === 'object') ? cfg.nodeLabels : {};
    const nodeLabelsEn = (cfg && cfg.nodeLabelsEn && typeof cfg.nodeLabelsEn === 'object') ? cfg.nodeLabelsEn : {};
    const nodeKeys = Object.keys(nodes);
    if (nodeKeys.length > 1) {
      addOpt(i18nT('自动选优（国内节点优先）', 'Auto (Fastest Relay)'), '__auto__');
    }
    const orderedKeys = Array.isArray(cfg && cfg.autoOrder) && cfg.autoOrder.length
      ? cfg.autoOrder.concat(nodeKeys.filter((k) => !cfg.autoOrder.includes(k)))
      : nodeKeys;
    for (const prefix of orderedKeys) {
      const upper = String(prefix || '').toUpperCase();
      const addr = nodes[prefix] || nodes[upper];
      if (addr) {
        const zhTag = nodeLabels[prefix] || nodeLabels[upper] || '';
        const tag = i18nNodeLabel(upper, zhTag, nodeLabelsEn);
        addOpt(tag + ' (' + shortHost(addr) + ')', addr);
      }
    }
    if (cfg && cfg.defaultRelay) {
      addOpt(i18nT('默认节点 (', 'Default Relay (') + shortHost(cfg.defaultRelay) + ')', cfg.defaultRelay);
    }
    if (sel.options.length === 0) {
      const sameOriginWS = (location.protocol === 'https:' ? 'wss://' : 'ws://') + location.host + '/ws';
      addOpt(i18nT('当前站点 (', 'Current Site (') + location.host + ')', sameOriginWS);
    }
    addOpt(i18nT('自定义中继…', 'Custom Relay…'), '__custom__');

    if (prevVal && Array.from(sel.options).some((o) => o.value === prevVal)) {
      sel.value = prevVal;
    }
  }

  async function initRelaySelector() {
    const sel = $('#relaySelect');
    const custom = $('#customRelay');
    if (!sel) return;

    let cfg = null;
    try {
      const resp = await fetch('/web_config.json', { credentials: 'same-origin', cache: 'no-cache' });
      if (resp.ok) cfg = await resp.json();
    } catch (_) {}
    cachedRelayCfg = cfg;

    renderRelayOptions(cfg);

    sel.addEventListener('change', () => {
      custom.hidden = sel.value !== '__custom__';
      if (!custom.hidden) custom.focus();
    });
  }

  function shortHost(wsUrl) {
    try {
      return new URL(wsUrl).host;
    } catch (_) {
      return wsUrl;
    }
  }

  function getSelectedRelay() {
    const sel = $('#relaySelect');
    const custom = $('#customRelay');
    if (!sel) return '';
    if (sel.value === '__custom__') {
      return (custom && custom.value.trim()) || '';
    }
    return sel.value;
  }

  // ---------------- 会话启动与停止 ----------------

  function renderShareToggleBtn() {
    const btn = $('#btnToggleShare');
    if (!btn) return;
    if (shareStarting) {
      btn.disabled = true;
      btn.className = 'btn primary';
      btn.textContent = i18nT('正在生成协助码…', 'Generating Code…');
      return;
    }
    btn.disabled = false;
    if (shareActive) {
      btn.className = 'btn danger';
      btn.textContent = i18nT('停止共享', 'Stop Sharing');
    } else {
      btn.className = 'btn primary';
      btn.textContent = i18nT('开启共享', 'Start Sharing');
    }
  }

  function renderMediaBtns() {
    const btnScreen = $('#btnShareScreen');
    const btnCam = $('#btnShareCamera');
    const canDisplay = !!(navigator.mediaDevices && typeof navigator.mediaDevices.getDisplayMedia === 'function');
    if (btnScreen) {
      if (mediaStream && mediaKind === 'screen') {
        btnScreen.disabled = false;
        btnScreen.className = 'btn danger';
        btnScreen.textContent = i18nT('停止屏幕共享', 'Stop Screen Share');
      } else {
        btnScreen.disabled = !canDisplay;
        btnScreen.className = 'btn secondary';
        btnScreen.textContent = i18nT('共享屏幕 / 窗口', 'Share Screen / Window');
      }
    }
    if (btnCam) {
      if (mediaStream && mediaKind === 'camera') {
        btnCam.className = 'btn danger';
        btnCam.textContent = i18nT('停止摄像头', 'Stop Camera');
      } else {
        btnCam.className = 'btn ghost';
        btnCam.textContent = i18nT('共享摄像头', 'Share Camera');
      }
    }
  }

  function renderCodeMeta() {
    const el = $('#codeMeta');
    if (!el || !shareActive) return;
    const enMap = cachedRelayCfg && cachedRelayCfg.nodeLabelsEn;
    const localizedNode = activeNodeLabel
      ? i18nNodeLabel(activeNodeCode, activeNodeLabel, enMap)
      : '';
    const relayDesc = (localizedNode ? (localizedNode + ' · ') : '') + shortHost(activeRelay) + (activeConnectMs > 0 ? (' · ' + activeConnectMs + ' ms') : '');
    el.textContent = i18nT(
      '中继 ' + relayDesc + ' · 若网络断开可重新点击开启共享',
      'Relay ' + relayDesc + ' · Click Start Sharing again if disconnected'
    );
  }

  function renderDesktopNotice() {
    if (!desktopNoticeInfo) return;
    const sub = $('#desktopNoticeSub');
    if (!sub) return;
    if (desktopNoticeInfo.kind === 'rtc') {
      const pathTxt = i18nTr(rtcPathLabel || 'WebRTC直连');
      sub.textContent = i18nT(
        '正在经 ' + (rtcPathLabel || 'WebRTC直连') + ' 推送画面，可随时点击右侧按钮立即停止看屏。',
        'Streaming via ' + pathTxt + '. Click the button on the right anytime to stop viewing immediately.'
      );
    } else {
      const tStr = desktopNoticeInfo.time || nowHMS();
      sub.textContent = i18nT(
        '首次触发于 ' + tStr + '，可随时点击右侧按钮立即停止看屏。',
        'Started at ' + tStr + '. Click the button on the right anytime to stop viewing immediately.'
      );
    }
  }

  function renderStartError() {
    const errEl = $('#startError');
    if (!errEl) return;
    if (!startErrorRaw) {
      errEl.hidden = true;
      return;
    }
    errEl.textContent = typeof startErrorRaw === 'object'
      ? i18nT(startErrorRaw.zh, startErrorRaw.en)
      : i18nTr(startErrorRaw);
    errEl.hidden = false;
  }

  function renderStreamStat() {
    const el = $('#streamStat');
    if (!el) return;
    const hasStream = Array.from(activeCalls.values()).some((c) => c.kind === 'desktop_stream');
    if (!hasStream || !lastStreamStat) {
      el.textContent = i18nT('待机（无远端拉流）', 'Standby (no remote viewer)');
      return;
    }
    const suffix = lastStreamStat.isDirect
      ? i18nT(' · WebRTC直连', ' · WebRTC Direct')
      : (lastStreamStat.labelSuffix || '');
    el.textContent = i18nT('推流中 · ', 'Streaming · ') + lastStreamStat.encLabel + suffix + ' · ' + lastStreamStat.fps + ' fps · ' + lastStreamStat.kbps + ' kbps';
  }

  async function startShare() {
    if (shareActive || shareStarting) return true;
    startErrorRaw = null;
    renderStartError();
    const relay = getSelectedRelay();
    if ($('#relaySelect').value === '__custom__' && !relay) {
      startErrorRaw = {
        zh: '请填写自定义中继 WSS 地址（例如 wss://relay.example.com:8443/ws）',
        en: 'Please enter a custom relay WSS URL (e.g. wss://relay.example.com:8443/ws)',
      };
      renderStartError();
      return false;
    }

    shareStarting = true;
    renderShareToggleBtn();
    setConnStatus('waiting', i18nT('正在连接中继…', 'Connecting to relay…'), 'connecting');

    const res = await workerRpc('start', {
      relay,
      host: detectShareHost(),
      clientId: getOrCreateClientID(),
    });

    shareStarting = false;

    if (!res || !res.ok) {
      startErrorRaw = (res && (res.errorI18n || res.error)) || { zh: '开启共享失败', en: 'Failed to start sharing' };
      renderStartError();
      const msg = $('#startError').textContent;
      renderShareToggleBtn();
      setConnStatus('error', i18nT('注册失败', 'Registration failed'), 'error');
      appendLog('error', i18nT('注册失败: ', 'Registration failed: ') + msg);
      return false;
    }

    shareActive = true;
    activeCode = (res.result && res.result.code) || '';
    activeRelay = (res.result && res.result.server) || relay;
    activeNodeLabel = (res.result && res.result.node_label) || '';
    activeNodeCode = (res.result && res.result.node_code) || '';
    activeConnectMs = (res.result && res.result.connect_ms) || 0;
    syncPolicy();

    $('#assistCode').textContent = activeCode;
    $('#codePanel').hidden = false;
    renderShareToggleBtn();
    $('#relaySelect').disabled = true;
    $('#customRelay').disabled = true;
    renderCodeMeta();
    const enMap = cachedRelayCfg && cachedRelayCfg.nodeLabelsEn;
    const localizedNode = activeNodeLabel ? i18nNodeLabel(activeNodeCode, activeNodeLabel, enMap) : '';
    const relayDesc = (localizedNode ? (localizedNode + ' · ') : '') + shortHost(activeRelay) + (activeConnectMs > 0 ? (' · ' + activeConnectMs + ' ms') : '');
    setConnStatus('waiting', i18nT('等待协助端加入', 'Waiting for helper'), 'waiting');
    appendLog('info', i18nT(
      '已分配协助码 ' + activeCode + '（' + relayDesc + '），等待协助端连接',
      'Assist code assigned: ' + activeCode + ' (' + relayDesc + '), waiting for helper'
    ));
    sendStatsEvent({ event: 'page_view', client_host: detectShareHost() });
    return true;
  }

  async function stopShare() {
    closeWebRTC(true);
    cancelAllActiveCalls();
    stopMediaShare(true);
    const wasActive = shareActive;
    resetShareState(wasActive ? i18nT('已手动停止共享', 'Sharing stopped by user') : '');
    await workerRpc('stop', {});
  }

  function resetShareState(reason) {
    closeWebRTC(true);
    cancelAllActiveCalls();
    for (const [id, fn] of pendingChunkAcks) {
      pendingChunkAcks.delete(id);
      try { fn(-1); } catch (_) {}
    }
    shareActive = false;
    shareStarting = false;
    activeCode = '';
    activeNodeLabel = '';
    activeNodeCode = '';
    activeConnectMs = 0;
    rtcPeerGen = 0;
    rtcPeerHost = '';
    rtcPeerVersion = '';
    peerState = 'none';
    desktopNoticeInfo = null;
    $('#codePanel').hidden = true;
    renderShareToggleBtn();
    $('#relaySelect').disabled = false;
    $('#customRelay').disabled = false;
    $('#desktopNotice').hidden = true;
    $('#peerStatus').className = 'peer-empty';
    $('#peerStatus').textContent = i18nT('暂无协助端连接', 'No helper connected');
    setConnStatus('idle', i18nT('未开启共享', 'Not sharing'), 'idle');
    if (reason) {
      appendLog('warn', reason);
    }
  }

  function refreshPeerStatusDisplay() {
    const el = $('#peerStatus');
    if (!el) return;
    if (peerState === 'active') {
      el.className = 'peer-active';
      const host = rtcPeerHost || rtcPeerVersion || i18nT('远端协助者', 'Remote Helper');
      const base = host + (rtcPeerVersion ? ' · ' + rtcPeerVersion : '');
      const rtcLbl = i18nTr(rtcPathLabel || 'WebRTC直连');
      el.textContent = rtcDirectActive
        ? (base + ' · ' + rtcLbl)
        : base;
    } else if (peerState === 'left') {
      el.className = 'peer-empty';
      el.textContent = i18nT('协助端已离开，协助码仍有效', 'Helper disconnected; assist code is still valid');
    } else {
      el.className = 'peer-empty';
      el.textContent = i18nT('暂无协助端连接', 'No helper connected');
    }
  }

  function handleHostEvent(eventName, raw) {
    let data = {};
    try { data = raw ? JSON.parse(raw) : {}; } catch (_) {}

    switch (eventName) {
      case 'peer_joined': {
        closeWebRTC(true);
        rtcPeerHost = data.peer_host || '';
        rtcPeerVersion = data.peer_version || '';
        const host = rtcPeerHost || rtcPeerVersion || i18nT('远端协助者', 'Remote Helper');
        rtcPeerGen = Number(data.peer_gen) || 0;
        peerState = 'active';
        refreshPeerStatusDisplay();
        setConnStatus('connected', i18nT('协助端已连接', 'Helper connected'), 'connected');
        appendLog('info', i18nT('协助端已接入: ', 'Helper connected: ') + host);
        break;
      }
      case 'peer_left': {
        closeWebRTC(true);
        cancelAllActiveCalls();
        rtcPeerGen = 0;
        rtcPeerHost = '';
        rtcPeerVersion = '';
        peerState = 'left';
        desktopNoticeInfo = null;
        $('#desktopNotice').hidden = true;
        refreshPeerStatusDisplay();
        if (shareActive) {
          setConnStatus('waiting', i18nT('等待协助端加入', 'Waiting for helper'), 'waiting');
        }
        appendLog('warn', data.reason || i18nT('协助端已断开', 'Helper disconnected'));
        break;
      }
      case 'desktop_notice': {
        if (!mediaStream || !shareActive) break;
        desktopNoticeInfo = { kind: 'relay', time: data.time || nowHMS() };
        $('#desktopNotice').hidden = false;
        renderDesktopNotice();
        appendLog('warn', i18nT(
          '远端已开始查看共享画面 (' + (data.tool || 'screen') + ')',
          'Remote helper started viewing shared screen (' + (data.tool || 'screen') + ')'
        ));
        break;
      }
      case 'audit': {
        appendLog('audit', data.detail || '');
        break;
      }
      case 'log': {
        appendLog(data.level || 'info', data.text || '');
        break;
      }
      case 'stopped': {
        if (shareActive) {
          resetShareState(data.reason || i18nT('共享连接已断开', 'Share connection closed'));
        }
        break;
      }
      default:
        break;
    }
  }

  // ---------------- 屏幕 / 摄像头采集 ----------------

  function updatePreviewMeta() {
    const video = $('#previewVideo');
    if (!mediaStream || !video) return;
    const w = video.videoWidth || 0;
    const h = video.videoHeight || 0;
    const label = mediaKind === 'screen' ? i18nT('屏幕共享', 'Screen Share') : i18nT('摄像头', 'Camera');
    $('#previewMeta').textContent = label + (w && h ? ' · ' + w + '×' + h : '');
  }

  function renderScreenPill() {
    const pill = $('#screenPill');
    if (!pill) return;
    if (mediaStream) {
      pill.className = 'pill on';
      pill.textContent = mediaKind === 'screen'
        ? i18nT('屏幕共享中', 'Sharing Screen')
        : i18nT('摄像头共享中', 'Sharing Camera');
    } else {
      pill.className = 'pill off';
      pill.textContent = i18nT('未开启', 'Off');
    }
  }

  async function startMediaShare(kind) {
    const myGen = ++mediaGen;
    stopMediaShare(true, true);
    try {
      let stream;
      if (kind === 'screen') {
        if (!navigator.mediaDevices || typeof navigator.mediaDevices.getDisplayMedia !== 'function') {
          showToast(i18nT(
            '当前浏览器不支持屏幕共享（手机浏览器可改用「共享摄像头」）',
            'Screen sharing is not supported in this browser (use "Share Camera" on mobile)'
          ));
          return;
        }
        stream = await navigator.mediaDevices.getDisplayMedia({
          video: { frameRate: { ideal: 60, max: 60 } },
          audio: false,
        });
      } else {
        if (!navigator.mediaDevices || typeof navigator.mediaDevices.getUserMedia !== 'function') {
          showToast(i18nT('当前浏览器不支持摄像头采集', 'Camera capture is not supported in this browser'));
          return;
        }
        stream = await navigator.mediaDevices.getUserMedia({
          video: { facingMode: { ideal: 'environment' }, width: { ideal: 1280 }, height: { ideal: 720 } },
          audio: false,
        });
      }

      // 若等待授权期间用户已切到新采集或点了停止，立即释放过期流避免摄像头灯常亮泄漏。
      if (myGen !== mediaGen) {
        stream.getTracks().forEach((t) => { try { t.stop(); } catch (_) {} });
        return;
      }

      mediaStream = stream;
      mediaKind = kind;
      const video = $('#previewVideo');
      video.srcObject = stream;
      await video.play().catch(() => {});
      if (myGen !== mediaGen) {
        return;
      }

      const track = stream.getVideoTracks()[0];
      if (track) {
        track.addEventListener('ended', () => {
          if (mediaStream !== stream) return;
          stopMediaShare(false);
          appendLog('warn', i18nT('画面共享已在浏览器中停止', 'Media sharing was stopped in the browser'));
        });
      }

      updatePreviewMeta();

      $('#previewWrap').hidden = false;
      renderMediaBtns();
      renderScreenPill();
      syncPolicy();
      sendRtcControl({ type: 'desk_ready' });
      appendLog('info', kind === 'screen'
        ? i18nT('已开启屏幕/窗口共享', 'Started screen/window sharing')
        : i18nT('已开启摄像头共享', 'Started camera sharing'));
      // 若用户尚未点击开启共享，选完画面后顺手自动注册生成协助码
      if (!shareActive && !shareStarting) {
        await startShare();
      }
    } catch (err) {
      if (myGen !== mediaGen) return;
      if (err && (err.name === 'NotAllowedError' || err.name === 'AbortError')) {
        appendLog('info', i18nT('已取消画面授权', 'Media permission canceled'));
      } else {
        const msg = (err && err.message) || String(err);
        appendLog('error', i18nT('开启画面共享失败: ', 'Failed to start media sharing: ') + msg);
        showToast(i18nT('开启失败：', 'Failed to start: ') + msg);
      }
    }
  }

  function stopMediaShare(silent, keepGen) {
    if (!keepGen) mediaGen++;
    const hadRtcStream = activeCalls.has(RTC_STREAM_CALL_ID);
    const prevSid = rtcActiveSid;
    rtcActiveSid = 0;
    // 停止所有进行中的桌面流编码（含中继与 WebRTC 直连）
    for (const [id, c] of activeCalls) {
      if (c.kind === 'desktop_stream') {
        cancelActiveCall(id);
      }
    }
    if (hadRtcStream && prevSid > 0) {
      sendRtcControl({ type: 'desk_end', sid: prevSid, reason: 'desktop_disabled: 屏幕画面已停止' });
    }
    if (mediaStream) {
      mediaStream.getTracks().forEach((t) => { try { t.stop(); } catch (_) {} });
      mediaStream = null;
    }
    mediaKind = '';
    desktopNoticeInfo = null;
    lastStreamStat = null;
    const video = $('#previewVideo');
    if (video) video.srcObject = null;
    $('#previewWrap').hidden = true;
    renderMediaBtns();
    $('#desktopNotice').hidden = true;
    renderStreamStat();
    renderScreenPill();
    syncPolicy();
    if (!silent) {
      appendLog('info', i18nT('已停止画面共享', 'Stopped media sharing'));
    }
  }

  // ---------------- RATF 编码（screen_capture + desktop_stream） ----------------

  function packRATFFrame(opts, payloadBytes) {
    const plen = payloadBytes ? payloadBytes.byteLength : 0;
    const out = new Uint8Array(RATF_HEADER_SIZE + plen);
    const dv = new DataView(out.buffer);
    out[0] = 0x52; out[1] = 0x41; out[2] = 0x54; out[3] = 0x46; // 'RATF'
    out[4] = 1; // version
    out[5] = opts.codec || DESK_CODEC_JPEG;
    out[6] = opts.flags || 0;
    out[7] = 1; // displays
    const seq = BigInt(opts.seq || 0);
    dv.setBigUint64(8, seq, false);
    dv.setUint16(16, Math.min(0xffff, opts.canvasW || 0), false);
    dv.setUint16(18, Math.min(0xffff, opts.canvasH || 0), false);
    dv.setUint16(20, Math.min(0xffff, opts.x || 0), false);
    dv.setUint16(22, Math.min(0xffff, opts.y || 0), false);
    dv.setUint16(24, Math.min(0xffff, opts.w || 0), false);
    dv.setUint16(26, Math.min(0xffff, opts.h || 0), false);
    dv.setUint16(28, Math.min(0xffff, opts.screenW || 0), false);
    dv.setUint16(30, Math.min(0xffff, opts.screenH || 0), false);
    dv.setUint16(32, Math.min(0xffff, opts.procMS || 0), false);
    dv.setUint16(34, 0, false);
    if (plen > 0) {
      out.set(payloadBytes, RATF_HEADER_SIZE);
    }
    return out;
  }

  function bytesToBase64(bytes) {
    let bin = '';
    const chunk = 0x8000;
    for (let i = 0; i < bytes.length; i += chunk) {
      bin += String.fromCharCode.apply(null, bytes.subarray(i, i + chunk));
    }
    return btoa(bin);
  }

  function base64ToBytes(b64) {
    const bin = atob(String(b64 || ''));
    const out = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i);
    return out;
  }

  function canvasToJpegBytes(canvas, quality) {
    const q = Math.max(0.2, Math.min(0.95, (quality || 75) / 100));
    return new Promise((resolve, reject) => {
      canvas.toBlob((blob) => {
        if (!blob) {
          reject(new Error('JPEG 编码失败'));
          return;
        }
        blob.arrayBuffer().then((ab) => resolve(new Uint8Array(ab)), reject);
      }, 'image/jpeg', q);
    });
  }

  async function runScreenCapture(args) {
    const video = $('#previewVideo');
    if (!mediaStream || !video || !video.videoWidth || !video.videoHeight) {
      throw new Error('desktop_disabled: 屏幕画面尚未就绪');
    }
    const t0 = performance.now();
    const sw = video.videoWidth;
    const sh = video.videoHeight;

    let sx = 0, sy = 0, cropW = sw, cropH = sh;
    let appliedRegion = undefined;
    if (args && args.region && typeof args.region === 'object') {
      const rx = Math.max(0, Math.min(1, Number(args.region.x) || 0));
      const ry = Math.max(0, Math.min(1, Number(args.region.y) || 0));
      const rw = Math.max(0.01, Math.min(1 - rx, Number(args.region.w) || 1));
      const rh = Math.max(0.01, Math.min(1 - ry, Number(args.region.h) || 1));
      sx = Math.round(rx * sw);
      sy = Math.round(ry * sh);
      cropW = Math.max(1, Math.round(rw * sw));
      cropH = Math.max(1, Math.round(rh * sh));
      appliedRegion = { x: rx, y: ry, w: rw, h: rh };
    }

    const maxW = Math.max(320, Math.min(3840, Number(args && args.max_width) || 1280));
    let outW = cropW;
    let outH = cropH;
    if (outW > maxW) {
      const scale = maxW / outW;
      outW = maxW;
      outH = Math.max(1, Math.round(cropH * scale));
    }

    const cv = document.createElement('canvas');
    cv.width = outW;
    cv.height = outH;
    const ctx = cv.getContext('2d');
    ctx.drawImage(video, sx, sy, cropW, cropH, 0, 0, outW, outH);
    const jpegBytes = await canvasToJpegBytes(cv, Number(args && args.quality) || 80);

    captureSeq++;
    const res = {
      format: 'jpeg',
      width: outW,
      height: outH,
      screen_width: sw,
      screen_height: sh,
      displays: 1,
      data: bytesToBase64(jpegBytes),
      seq: captureSeq,
      proc_ms: Math.max(1, Math.round(performance.now() - t0)),
    };
    if (appliedRegion) res.region = appliedRegion;
    return res;
  }

  function h264CodecCandidates(w, h) {
    const pixels = w * h;
    const lv = pixels > 1920 * 1080 ? '33' : (pixels > 1280 * 720 ? '28' : '1F');
    return [
      'avc1.42E0' + lv,
      'avc1.4200' + lv,
      'avc1.4D40' + lv,
      'avc1.6400' + lv,
    ];
  }

  function sendStreamChunk(callID, uint8Array) {
    const w = ensureWorker();
    const ackId = chunkAckSeq++;
    return new Promise((resolve) => {
      pendingChunkAcks.set(ackId, resolve);
      w.postMessage(
        { type: 'stream-chunk', callID, stream: 'desktop', buf: uint8Array.buffer, ackId },
        [uint8Array.buffer]
      );
    });
  }

  function sendRtcControl(obj) {
    if (!rtcDC || rtcDC.readyState !== 'open') return false;
    try {
      rtcDC.send(JSON.stringify(obj));
      return true;
    } catch (_) {
      return false;
    }
  }

  // 同步发送分片 RATF 帧并返回当前缓冲状态（>=0 成功 / -1 通道关闭或超限 / -2 拥塞或超限丢弃），
  // 消除异步 Promise 微任务空窗导致的 H.264 参考链断链风险。
  function sendRtcRATFFrame(dc, sid, ratfBytes, isKey) {
    if (!dc || dc.readyState !== 'open') return -1;
    if (!ratfBytes || ratfBytes.byteLength === 0 || ratfBytes.byteLength > WEBRTC_MAX_FRAME_BYTES) return -2;
    const bufLimit = isKey ? WEBRTC_DC_KEY_MAX_BUFFERED : WEBRTC_DC_MAX_BUFFERED;
    if (dc.bufferedAmount > bufLimit) {
      return -2;
    }
    const sctpMax = (rtcPC && rtcPC.sctp && Number.isFinite(rtcPC.sctp.maxMessageSize) && rtcPC.sctp.maxMessageSize > 0)
      ? rtcPC.sctp.maxMessageSize
      : WEBRTC_SAFE_MAX_MSG;
    const maxPayload = Math.max(1024, Math.min(WEBRTC_SAFE_MAX_MSG, sctpMax) - WEBRTC_CHUNK_HDR);
    const frameId = (++rtcFrameSeq) >>> 0;
    const total = Math.ceil(ratfBytes.byteLength / maxPayload);
    if (total > 2048) return -2;
    try {
      for (let i = 0; i < total; i++) {
        const start = i * maxPayload;
        const end = Math.min(ratfBytes.byteLength, start + maxPayload);
        const slice = ratfBytes.subarray(start, end);
        const chunk = new Uint8Array(WEBRTC_CHUNK_HDR + slice.byteLength);
        const dv = new DataView(chunk.buffer);
        chunk[0] = WEBRTC_CHUNK_MAGIC;
        dv.setUint32(1, sid >>> 0, false);
        dv.setUint32(5, frameId, false);
        dv.setUint16(9, i, false);
        dv.setUint16(11, total, false);
        chunk.set(slice, WEBRTC_CHUNK_HDR);
        dc.send(chunk);
      }
      return dc.bufferedAmount;
    } catch (_) {
      return -1;
    }
  }

  function waitIceGatheringComplete(pc, maxMs) {
    if (pc.iceGatheringState === 'complete' || pc.signalingState === 'closed') return Promise.resolve();
    return new Promise((resolve) => {
      let done = false;
      let graceTimer = 0;
      let sawHost = false;
      let sawSrflx = false;
      const finish = () => {
        if (done) return;
        done = true;
        clearTimeout(hardTimer);
        if (graceTimer) clearTimeout(graceTimer);
        pc.removeEventListener('icegatheringstatechange', onState);
        pc.removeEventListener('signalingstatechange', onSig);
        pc.removeEventListener('icecandidate', onCand);
        resolve();
      };
      const onState = () => {
        if (pc.iceGatheringState === 'complete') finish();
      };
      const onSig = () => {
        if (pc.signalingState === 'closed') finish();
      };
      const onCand = (ev) => {
        if (!ev.candidate) {
          finish();
          return;
        }
        const candStr = String(ev.candidate.candidate || '');
        if (!sawSrflx && /\btyp srflx\b/.test(candStr)) {
          sawSrflx = true;
          if (graceTimer) clearTimeout(graceTimer);
          graceTimer = setTimeout(finish, 200);
        } else if (!sawHost && !sawSrflx && /\btyp host\b/.test(candStr)) {
          sawHost = true;
          if (!graceTimer) {
            graceTimer = setTimeout(finish, 800);
          }
        }
      };
      const hardTimer = setTimeout(finish, maxMs || 1500);
      pc.addEventListener('icegatheringstatechange', onState);
      pc.addEventListener('signalingstatechange', onSig);
      pc.addEventListener('icecandidate', onCand);
    });
  }

  function closeWebRTC(silent) {
    rtcGen++;
    rtcActiveSid = 0;
    if (rtcConnectTimer) {
      clearTimeout(rtcConnectTimer);
      rtcConnectTimer = 0;
    }
    if (rtcDisconnectTimer) {
      clearTimeout(rtcDisconnectTimer);
      rtcDisconnectTimer = 0;
    }
    cancelActiveCall(RTC_STREAM_CALL_ID);
    const wasDirect = rtcDirectActive;
    rtcDirectActive = false;
    rtcPathLabel = '';
    if (rtcDC) {
      const dc = rtcDC;
      rtcDC = null;
      dc.onopen = dc.onmessage = dc.onclose = dc.onerror = null;
      try { dc.close(); } catch (_) {}
    }
    if (rtcPC) {
      const pc = rtcPC;
      rtcPC = null;
      pc.ondatachannel = pc.onconnectionstatechange = null;
      try { pc.close(); } catch (_) {}
    }
    if (wasDirect) {
      if (worker) {
        worker.postMessage({ type: 'set-p2p', alive: false, path: '', peerGen: rtcPeerGen });
      }
      refreshPeerStatusDisplay();
      if (!silent) {
        appendLog('warn', i18nT('WebRTC 直连已断开，回退至中继通道', 'WebRTC direct connection dropped; fell back to relay'));
      }
    }
  }

  async function detectRtcPathLabel(pc) {
    try {
      const stats = await pc.getStats();
      let selectedPairId = '';
      let activePair = null;
      const cands = new Map();
      const pairs = new Map();
      stats.forEach((s) => {
        if (s.type === 'local-candidate' || s.type === 'remote-candidate') {
          cands.set(s.id, s);
        } else if (s.type === 'transport' && s.selectedCandidatePairId) {
          selectedPairId = s.selectedCandidatePairId;
        } else if (s.type === 'candidate-pair') {
          pairs.set(s.id, s);
          if (s.nominated || s.selected || s.state === 'succeeded') {
            if (!activePair || s.nominated || s.selected) activePair = s;
          }
        }
      });
      if (selectedPairId && pairs.has(selectedPairId)) {
        activePair = pairs.get(selectedPairId);
      }
      if (activePair) {
        const lc = cands.get(activePair.localCandidateId);
        const rc = cands.get(activePair.remoteCandidateId);
        if (lc && rc && lc.candidateType === 'host' && (rc.candidateType === 'host' || rc.candidateType === 'prflx')) {
          return 'WebRTC局域网直连';
        }
      }
    } catch (_) {}
    return 'WebRTC直连';
  }

  function attachShareDataChannel(pc, dc, myGen) {
    if (myGen !== rtcGen || rtcPC !== pc || dc.label !== 'rat-direct' || rtcDC) {
      try { dc.close(); } catch (_) {}
      return;
    }
    rtcDC = dc;
    dc.binaryType = 'arraybuffer';
    let openedOnce = false;
    const handleOpen = async () => {
      if (openedOnce || myGen !== rtcGen || rtcDC !== dc) return;
      openedOnce = true;
      if (rtcConnectTimer) {
        clearTimeout(rtcConnectTimer);
        rtcConnectTimer = 0;
      }
      rtcDirectActive = true;
      rtcPathLabel = await detectRtcPathLabel(pc);
      if (myGen !== rtcGen || rtcDC !== dc) return;
      if (worker) {
        worker.postMessage({ type: 'set-p2p', alive: true, path: 'direct', peerGen: rtcPeerGen });
      }
      refreshPeerStatusDisplay();
      appendLog('info', i18nT(
        '已建立 ' + rtcPathLabel + '（跳过中继服务器，低延迟直连推流已就绪）',
        'Established ' + i18nTr(rtcPathLabel) + ' (bypassing relay, low-latency direct streaming ready)'
      ));
    };
    dc.onopen = handleOpen;
    dc.onmessage = (ev) => {
      if (myGen !== rtcGen || rtcDC !== dc || typeof ev.data !== 'string') return;
      let m;
      try { m = JSON.parse(ev.data); } catch (_) { return; }
      if (!m || !m.type) return;
      if (m.type === 'ping') {
        sendRtcControl({ type: 'pong', t: m.t });
        return;
      }
      if (m.type === 'desk_stop') {
        const stopSid = Number(m.sid) || 0;
        if (!stopSid || stopSid === rtcActiveSid) {
          rtcActiveSid = 0;
          cancelActiveCall(RTC_STREAM_CALL_ID);
        }
        return;
      }
      if (m.type === 'desk_start') {
        const sid = Number(m.sid) || 0;
        if (sid <= 0) {
          sendRtcControl({ type: 'desk_err', sid, error: 'invalid sid' });
          return;
        }
        // 先停止所有在途旧桌面流（含中继 desktop_stream 与旧 WebRTC 流），避免双编码器并发抢帧
        for (const [id, c] of activeCalls) {
          if (c.kind === 'desktop_stream') {
            cancelActiveCall(id);
          }
        }
        if (!mediaStream || !shareActive) {
          rtcActiveSid = 0;
          sendRtcControl({ type: 'desk_err', sid, error: 'desktop_disabled: 浏览器共享端尚未开启屏幕或摄像头共享' });
          return;
        }
        rtcActiveSid = sid;
        desktopNoticeInfo = { kind: 'rtc' };
        $('#desktopNotice').hidden = false;
        renderDesktopNotice();
        appendLog('warn', i18nT(
          '远端已开始经 ' + (rtcPathLabel || 'WebRTC直连') + ' 查看共享画面',
          'Remote helper started viewing shared screen via ' + i18nTr(rtcPathLabel || 'WebRTC直连')
        ));
        runDesktopStreamEngine(RTC_STREAM_CALL_ID, m, {
          isDirect: true,
          labelSuffix: i18nT(' · WebRTC直连', ' · WebRTC Direct'),
          isCongested: (needKey) => dc.readyState !== 'open' || dc.bufferedAmount > (needKey ? WEBRTC_DC_KEY_MAX_BUFFERED : WEBRTC_DC_MAX_BUFFERED),
          sendFrame: (pkt, isKey) => sendRtcRATFFrame(dc, sid, pkt, isKey),
          onEnded: (reason) => {
            if (rtcActiveSid === sid) rtcActiveSid = 0;
            if (reason && rtcDC === dc && dc.readyState === 'open') {
              sendRtcControl({ type: 'desk_end', sid, reason });
            }
            if (reason === 'webrtc_closed' && myGen === rtcGen) {
              closeWebRTC(false);
            }
          },
        }).catch((err) => {
          if (rtcActiveSid === sid) rtcActiveSid = 0;
          sendRtcControl({ type: 'desk_err', sid, error: (err && err.message) || String(err) });
        });
      }
    };
    dc.onclose = () => {
      if (myGen !== rtcGen) return;
      closeWebRTC(false);
    };
    dc.onerror = () => {
      if (myGen !== rtcGen) return;
      closeWebRTC(false);
    };
    if (dc.readyState === 'open') {
      handleOpen();
    }
  }

  async function runWebRTCSignal(callID, args) {
    if (!shareActive) {
      throw new Error('webrtc_unavailable: 当前未开启共享');
    }
    if (typeof RTCPeerConnection !== 'function') {
      throw new Error('webrtc_unsupported: 当前浏览器不支持 WebRTC');
    }
    if (!args || args.action !== 'offer' || typeof args.sdp !== 'string' || !args.sdp.trim()) {
      throw new Error('invalid args: expected action=offer with sdp');
    }
    closeWebRTC(true);
    const myGen = rtcGen;
    const pc = new RTCPeerConnection({ iceServers: WEBRTC_ICE_SERVERS });
    rtcPC = pc;
    const sigEntry = {
      kind: 'webrtc_signal',
      stop: () => {
        if (myGen === rtcGen) closeWebRTC(true);
      },
    };
    if (callID) activeCalls.set(callID, sigEntry);
    pc.ondatachannel = (ev) => {
      if (ev && ev.channel) attachShareDataChannel(pc, ev.channel, myGen);
    };
    pc.onconnectionstatechange = () => {
      if (myGen !== rtcGen || rtcPC !== pc) return;
      const st = pc.connectionState;
      if (st === 'connected') {
        if (rtcDisconnectTimer) {
          clearTimeout(rtcDisconnectTimer);
          rtcDisconnectTimer = 0;
        }
      } else if (st === 'failed' || st === 'closed') {
        closeWebRTC(false);
      } else if (st === 'disconnected') {
        if (!rtcDisconnectTimer) {
          rtcDisconnectTimer = setTimeout(() => {
            rtcDisconnectTimer = 0;
            if (myGen === rtcGen && rtcPC === pc && pc.connectionState === 'disconnected') {
              closeWebRTC(false);
            }
          }, 2500);
        }
      }
    };

    try {
      await pc.setRemoteDescription({ type: 'offer', sdp: args.sdp });
      if (myGen !== rtcGen) throw new Error('webrtc canceled');
      const answer = await pc.createAnswer();
      await pc.setLocalDescription(answer);
      await waitIceGatheringComplete(pc, 1500);
      if (myGen !== rtcGen || !pc.localDescription) throw new Error('webrtc canceled');
      // 建连超时看门狗：若 10s 内 DataChannel 未打开（如对称 NAT 阻断），主动回收 ICE/UDP 资源
      const ansSdp = pc.localDescription.sdp;
      const hostCnt = (ansSdp.match(/\btyp host\b/g) || []).length;
      const srflxCnt = (ansSdp.match(/\btyp srflx\b/g) || []).length;
      appendLog('info', i18nT(
        '已回应 WebRTC 直连信令（候选 host=' + hostCnt + ' / srflx=' + srflxCnt + '），等待直连握手…',
        'Answered WebRTC signaling (candidates host=' + hostCnt + ' / srflx=' + srflxCnt + '), awaiting handshake…'
      ));
      rtcConnectTimer = setTimeout(() => {
        rtcConnectTimer = 0;
        if (myGen === rtcGen && !rtcDirectActive) {
          appendLog('warn', i18nT(
            'WebRTC 直连握手超时（ice=' + pc.iceConnectionState + ' / conn=' + pc.connectionState + '），继续使用中继通道',
            'WebRTC handshake timed out (ice=' + pc.iceConnectionState + ' / conn=' + pc.connectionState + '); continuing over relay'
          ));
          closeWebRTC(true);
        }
      }, 10000);
      return { ok: true, sdp: ansSdp };
    } catch (err) {
      if (myGen === rtcGen) closeWebRTC(true);
      throw err;
    } finally {
      if (callID && activeCalls.get(callID) === sigEntry) {
        activeCalls.delete(callID);
      }
    }
  }

  async function startDesktopStream(callID, args) {
    return runDesktopStreamEngine(callID, args, {
      isDirect: false,
      labelSuffix: '',
      sendFrame: (pkt) => sendStreamChunk(callID, pkt),
    });
  }

  async function runDesktopStreamEngine(callID, args, transport) {
    const video = $('#previewVideo');
    const track = mediaStream ? mediaStream.getVideoTracks()[0] : null;
    if (!mediaStream || !track || track.readyState !== 'live') {
      throw new Error('desktop_disabled: 屏幕画面尚未就绪');
    }

    const isDirect = !!(transport && transport.isDirect);
    const fpsLimit = isDirect ? 60 : 30;
    const reqCodecs = Array.isArray(args && args.codecs) ? args.codecs.map((s) => String(s).toLowerCase()) : [];
    const maxW = Math.max(320, Math.min(isDirect ? 3840 : 2560, Number(args && args.max_width) || (isDirect ? 1920 : 1280)));
    const quality = Math.max(30, Math.min(92, Number(args && args.quality) || (isDirect ? 78 : 68)));
    const maxFPS = Math.max(2, Math.min(fpsLimit, Number(args && args.max_fps) || (isDirect ? 30 : 24)));
    const minIntervalMs = Math.max(16, Math.floor(1000 / maxFPS));

    let stopped = false;
    let seq = 0;
    let inFlight = 0;
    let encoder = null;
    let encW = 0;
    let encH = 0;
    let encInitPromise = null;
    let encLabel = 'JPEG';
    let useH264 = reqCodecs.includes('h264') && typeof VideoEncoder === 'function' && typeof VideoFrame === 'function';
    let h264FrameCount = 0;
    let forceKey = true;
    let awaitingKey = false;
    let dropGen = 0;
    let frameSent = 0;
    let bytesSent = 0;
    let lastCapAt = 0;
    let busyJpeg = false;
    let statTimer = null;
    let trackReader = null;

    const canvas = typeof OffscreenCanvas === 'function'
      ? new OffscreenCanvas(2, 2)
      : document.createElement('canvas');
    const ctx = canvas.getContext('2d', { alpha: false });

    const closeEncoder = () => {
      if (encoder) {
        const e = encoder;
        encoder = null;
        try { if (e.state !== 'closed') e.close(); } catch (_) {}
      }
    };

    const fallbackToJpeg = () => {
      useH264 = false;
      awaitingKey = false;
      dropGen++;
      encLabel = 'JPEG';
      closeEncoder();
    };

    let resolveRun = null;
    const runDone = new Promise((r) => { resolveRun = r; });

    const cleanup = (endReason) => {
      if (stopped) return;
      stopped = true;
      clearInterval(statTimer);
      if (worker) {
        try { worker.postMessage({ type: 'stop-tick', callID }); } catch (_) {}
      }
      if (trackReader) {
        const r = trackReader;
        trackReader = null;
        try { r.cancel(); } catch (_) {}
      }
      closeEncoder();
      if (activeCalls.get(callID) === callEntry) {
        activeCalls.delete(callID);
      }
      if (transport && typeof transport.onEnded === 'function' && endReason) {
        try { transport.onEnded(endReason); } catch (_) {}
      }
      let hasOtherDesk = false;
      for (const c of activeCalls.values()) {
        if (c.kind === 'desktop_stream') {
          hasOtherDesk = true;
          break;
        }
      }
      if (!hasOtherDesk) {
        lastStreamStat = null;
        renderStreamStat();
      }
      if (resolveRun) resolveRun();
    };

    const callEntry = { kind: 'desktop_stream', stop: () => cleanup(''), onTick: null };
    activeCalls.set(callID, callEntry);

    statTimer = setInterval(() => {
      if (stopped) return;
      const kbps = Math.round((bytesSent * 8) / 1000);
      lastStreamStat = {
        encLabel,
        isDirect: !!(transport && transport.isDirect),
        labelSuffix: (transport && transport.labelSuffix) || '',
        fps: frameSent,
        kbps,
      };
      renderStreamStat();
      frameSent = 0;
      bytesSent = 0;
    }, 1000);

    function ensureH264Encoder(w, h, sw, sh) {
      if (stopped) return Promise.resolve(false);
      if (encoder && encoder.state === 'configured' && encW === w && encH === h) {
        return Promise.resolve(true);
      }
      if (encInitPromise) {
        return encInitPromise;
      }
      encInitPromise = (async () => {
        try {
          closeEncoder();
          // 中继上限 2.5 Mbps 防排队雪崩；WebRTC 局域网直连放开至 6 Mbps 保持高清 60fps。
          const maxBitrate = isDirect ? 6_000_000 : 2_500_000;
          const bitrate = Math.max(350_000, Math.min(maxBitrate, Math.round(w * h * maxFPS * (0.025 + (quality / 100) * 0.045))));
          const candidates = h264CodecCandidates(w, h);
          let chosenCfg = null;
          let hwTag = '';

          for (const hwMode of ['prefer-hardware', 'no-preference']) {
            for (const codec of candidates) {
              if (stopped) return false;
              const cfg = {
                codec,
                width: w,
                height: h,
                bitrate,
                framerate: maxFPS,
                latencyMode: 'realtime',
                bitrateMode: 'variable',
                hardwareAcceleration: hwMode,
                avc: { format: 'annexb' },
              };
              try {
                const sup = await VideoEncoder.isConfigSupported(cfg);
                if (stopped) return false;
                if (sup && sup.supported) {
                  chosenCfg = cfg;
                  hwTag = hwMode === 'prefer-hardware' ? 'H.264' : 'H.264(SW)';
                  break;
                }
              } catch (_) {}
            }
            if (chosenCfg) break;
          }

          if (stopped) return false;
          if (!chosenCfg) {
            fallbackToJpeg();
            return false;
          }

          const enc = new VideoEncoder({
            output: (chunk) => {
              if (stopped || encoder !== enc) return;
              const isKey = chunk.type === 'key';
              if (awaitingKey && !isKey) {
                return;
              }
              const payload = new Uint8Array(chunk.byteLength);
              chunk.copyTo(payload);
              seq++;
              const pkt = packRATFFrame({
                codec: DESK_CODEC_H264,
                flags: isKey ? DESK_FLAG_KEY : 0,
                seq,
                canvasW: w,
                canvasH: h,
                w,
                h,
                screenW: sw,
                screenH: sh,
                procMS: 1,
              }, payload);
              const res = transport.sendFrame(pkt, isKey);
              if (res && typeof res.then === 'function') {
                const myDropGen = dropGen;
                frameSent++;
                bytesSent += pkt.byteLength;
                inFlight++;
                res.then((q) => {
                  inFlight = Math.max(0, inFlight - 1);
                  if (q === -2) {
                    dropGen++;
                    awaitingKey = true;
                    forceKey = true;
                  } else if (q === -1 && isDirect) {
                    cleanup('webrtc_closed');
                  } else if (isKey && q >= 0 && myDropGen === dropGen) {
                    awaitingKey = false;
                  }
                });
              } else if (res === -2) {
                // 同步背压丢弃：立即置 awaitingKey=true 保护参考链，零微任务空窗
                dropGen++;
                awaitingKey = true;
                forceKey = true;
              } else if (res === -1 && isDirect) {
                cleanup('webrtc_closed');
              } else {
                if (isKey) awaitingKey = false;
                frameSent++;
                bytesSent += pkt.byteLength;
              }
            },
            error: () => {
              if (encoder !== enc) return;
              fallbackToJpeg();
            },
          });
          if (stopped) {
            try { enc.close(); } catch (_) {}
            return false;
          }
          enc.configure(chosenCfg);
          encoder = enc;
          encW = w;
          encH = h;
          encLabel = hwTag;
          h264FrameCount = 0;
          forceKey = true;
          awaitingKey = false;
          return true;
        } finally {
          encInitPromise = null;
        }
      })();
      return encInitPromise;
    }

    async function encodeJpegFromSource(src, sw, sh, tw, th, t0) {
      if (canvas.width !== tw || canvas.height !== th) {
        canvas.width = tw;
        canvas.height = th;
      }
      ctx.drawImage(src, 0, 0, tw, th);
      let blob;
      const q = Math.max(0.25, Math.min(0.88, quality / 100));
      if (typeof canvas.convertToBlob === 'function') {
        blob = await canvas.convertToBlob({ type: 'image/jpeg', quality: q });
      } else {
        blob = await new Promise((res, rej) => canvas.toBlob((b) => (b ? res(b) : rej(new Error('jpeg fail'))), 'image/jpeg', q));
      }
      if (stopped) return;
      const jpg = new Uint8Array(await blob.arrayBuffer());
      seq++;
      const pkt = packRATFFrame({
        codec: DESK_CODEC_JPEG,
        flags: DESK_FLAG_KEY,
        seq,
        canvasW: tw,
        canvasH: th,
        w: tw,
        h: th,
        screenW: sw,
        screenH: sh,
        procMS: Math.max(1, Math.round(performance.now() - t0)),
      }, jpg);
      encLabel = 'JPEG';
      forceKey = false;
      awaitingKey = false;
      inFlight++;
      try {
        // JPEG 每帧独立无参考链依赖，按普通帧水位线控制缓冲，避免弱网堆积 2 MiB 延迟。
        const res = transport.sendFrame(pkt, false);
        const q = (res && typeof res.then === 'function') ? await res : res;
        if (q === -1 && isDirect) {
          cleanup('webrtc_closed');
        } else if (q >= 0) {
          frameSent++;
          bytesSent += pkt.byteLength;
        }
      } finally {
        inFlight = Math.max(0, inFlight - 1);
      }
    }

    async function processVideoFrame(srcFrame) {
      const now = performance.now();
      // 严格按目标帧率、2 帧在途背压及 DataChannel 水位线门控，杜绝排队积压。
      if (now - lastCapAt < minIntervalMs - 2 || inFlight >= 2) {
        return;
      }
      if (useH264 && awaitingKey && !forceKey) {
        return;
      }
      if (transport && typeof transport.isCongested === 'function' && transport.isCongested(forceKey)) {
        return;
      }
      const sw = srcFrame.displayWidth || srcFrame.codedWidth || 0;
      const sh = srcFrame.displayHeight || srcFrame.codedHeight || 0;
      if (!sw || !sh) return;

      let tw = sw;
      let th = sh;
      if (tw > maxW) {
        const sc = maxW / tw;
        tw = maxW;
        th = Math.max(2, Math.round(sh * sc));
      }
      tw = Math.max(2, tw & ~1);
      th = Math.max(2, th & ~1);

      if (useH264 && (await ensureH264Encoder(tw, th, sw, sh))) {
        if (!encoder || encoder.encodeQueueSize >= 3) {
          return;
        }
        lastCapAt = now;
        const keyFrame = forceKey || (h264FrameCount % (maxFPS * 4) === 0);
        forceKey = false;
        h264FrameCount++;
        // 尺寸一致且均为偶数时零拷贝直送 VideoEncoder；需要缩放时才走 OffscreenCanvas。
        if (tw === sw && th === sh) {
          encoder.encode(srcFrame, { keyFrame });
        } else {
          if (canvas.width !== tw || canvas.height !== th) {
            canvas.width = tw;
            canvas.height = th;
          }
          ctx.drawImage(srcFrame, 0, 0, tw, th);
          const scaled = new VideoFrame(canvas, { timestamp: srcFrame.timestamp || Math.round(now * 1000) });
          try {
            encoder.encode(scaled, { keyFrame });
          } finally {
            scaled.close();
          }
        }
      } else if (!busyJpeg) {
        lastCapAt = now;
        busyJpeg = true;
        try {
          await encodeJpegFromSource(srcFrame, sw, sh, tw, th, now);
        } finally {
          busyJpeg = false;
        }
      }
    }

    // 优先使用 MediaStreamTrackProcessor：即使 /share 切到后台标签页也能以原生帧率零节流采集，
    // 彻底消除浏览器后台 setTimeout 1000ms 限频导致的卡顿与秒级延迟。
    if (typeof MediaStreamTrackProcessor === 'function') {
      try {
        const processor = new MediaStreamTrackProcessor({ track });
        trackReader = processor.readable.getReader();
        (async () => {
          while (!stopped && trackReader) {
            const { value: vf, done } = await trackReader.read();
            if (done || !vf) break;
            try {
              if (!stopped) {
                await processVideoFrame(vf);
              }
            } catch (_) {
              if (useH264) {
                fallbackToJpeg();
              }
            } finally {
              vf.close();
            }
          }
          cleanup('desktop_disabled: 屏幕画面已停止');
        })().catch(() => cleanup('desktop_disabled: 屏幕画面已停止'));
      } catch (_) {
        trackReader = null;
      }
    }

    // 兜底路径（Firefox / Safari 无 MediaStreamTrackProcessor 时）：由 Web Worker 定时器驱动，避免窗口后台节流。
    if (!trackReader) {
      callEntry.onTick = async () => {
        if (stopped || busyJpeg || inFlight >= 2) return;
        if (useH264 && awaitingKey && !forceKey) return;
        if (transport && typeof transport.isCongested === 'function' && transport.isCongested(forceKey)) return;
        if (!mediaStream || !video || !video.videoWidth || !video.videoHeight) {
          cleanup('desktop_disabled: 屏幕画面已停止');
          return;
        }
        const now = performance.now();
        if (now - lastCapAt < minIntervalMs - 2) return;
        const sw = video.videoWidth;
        const sh = video.videoHeight;
        let tw = sw, th = sh;
        if (tw > maxW) {
          const sc = maxW / tw;
          tw = maxW;
          th = Math.max(2, Math.round(sh * sc));
        }
        tw = Math.max(2, tw & ~1);
        th = Math.max(2, th & ~1);
        try {
          if (useH264 && (await ensureH264Encoder(tw, th, sw, sh))) {
            if (!encoder || encoder.encodeQueueSize >= 3) return;
            lastCapAt = now;
            if (canvas.width !== tw || canvas.height !== th) {
              canvas.width = tw;
              canvas.height = th;
            }
            ctx.drawImage(video, 0, 0, tw, th);
            const vf = new VideoFrame(canvas, { timestamp: Math.round(now * 1000) });
            const keyFrame = forceKey || (h264FrameCount % (maxFPS * 4) === 0);
            forceKey = false;
            h264FrameCount++;
            try {
              encoder.encode(vf, { keyFrame });
            } finally {
              vf.close();
            }
          } else {
            lastCapAt = now;
            busyJpeg = true;
            try {
              await encodeJpegFromSource(video, sw, sh, tw, th, now);
            } finally {
              busyJpeg = false;
            }
          }
        } catch (_) {
          if (useH264) {
            fallbackToJpeg();
          }
        }
      };
      ensureWorker().postMessage({ type: 'start-tick', callID, intervalMs: minIntervalMs });
    }

    // desktop_stream 持续运行直到被对端取消、断线、通道关闭或本端关闭屏幕共享
    await runDone;
    return { stopped: true };
  }

  // ---------------- 授权目录 & 文件工具引擎 ----------------

  // 拖放目录或点击选择文件/图片授权（避免调用 Windows 原生目录选择框触发 Chrome UtilWin 遍历大目录卡死）。
  function applyDirectoryHandle(handle, writable) {
    dirHandle = handle;
    selectedFiles.clear();
    virtualRootName = handle.name || '';
    allowWrite = !!writable;
    $('#chkAllowWrite').checked = allowWrite;
    $('#writeToggleWrap').hidden = false;
    updateFilesUI();
    syncPolicy();
    appendLog('info', i18nT(
      '已授权共享目录: ' + handle.name + (allowWrite ? '（读写）' : '（只读，按需懒加载）'),
      'Shared folder granted: ' + handle.name + (allowWrite ? ' (read/write)' : ' (read-only, lazy-loaded)')
    ));
  }

  function handlePickedFiles(fileList) {
    if (!fileList || fileList.length === 0) return;
    dirHandle = null;
    selectedFiles.clear();
    allowWrite = false;
    virtualRootName = '';
    $('#chkAllowWrite').checked = false;
    $('#writeToggleWrap').hidden = true;
    for (const f of fileList) {
      const name = String(f.name || '').replace(/\\/g, '/').replace(/^\/+/, '');
      if (name) selectedFiles.set(name, f);
    }
    updateFilesUI();
    syncPolicy();
    appendLog('info', i18nT(
      '已授权共享 ' + selectedFiles.size + ' 个文件/图片（只读）',
      'Shared ' + selectedFiles.size + ' file(s)/image(s) (read-only)'
    ));
    if (!shareActive && !shareStarting) {
      startShare();
    }
  }

  async function collectDroppedEntry(entry, prefix, outMap, limitState) {
    if (!entry || limitState.count >= 500) {
      limitState.truncated = true;
      return;
    }
    if (entry.isFile) {
      const file = await new Promise((resolve) => entry.file(resolve, () => resolve(null)));
      if (file) {
        const rel = prefix ? prefix + '/' + entry.name : entry.name;
        outMap.set(rel, file);
        limitState.count++;
      }
      return;
    }
    if (entry.isDirectory) {
      if (entry.name === '.git' || entry.name === 'node_modules' || entry.name === 'dist' || entry.name === 'build' || entry.name === 'target') {
        return;
      }
      const reader = entry.createReader();
      const nextPrefix = prefix ? prefix + '/' + entry.name : entry.name;
      while (limitState.count < 500) {
        const batch = await new Promise((resolve) => reader.readEntries(resolve, () => resolve([])));
        if (!batch || batch.length === 0) break;
        for (const child of batch) {
          await collectDroppedEntry(child, nextPrefix, outMap, limitState);
          if (limitState.count >= 500) {
            limitState.truncated = true;
            break;
          }
        }
      }
    }
  }

  async function handleDroppedItems(dataTransfer) {
    if (!dataTransfer) return;
    const items = dataTransfer.items ? Array.from(dataTransfer.items) : [];

    // 优先使用 getAsFileSystemHandle()（Chrome/Edge）：拖入超大文件夹也零遍历、毫秒级拿到懒加载 DirectoryHandle！
    if (items.length === 1 && typeof items[0].getAsFileSystemHandle === 'function') {
      try {
        const handle = await items[0].getAsFileSystemHandle();
        if (handle && handle.kind === 'directory') {
          applyDirectoryHandle(handle, false);
          if (!shareActive && !shareStarting) {
            await startShare();
          }
          return;
        }
      } catch (err) {
        if (err && err.name === 'SecurityError') {
          showToast(i18nT('浏览器禁止直接授权该系统目录，请改选子目录', 'The browser blocked access to this system folder. Please pick a subfolder instead.'));
          return;
        }
      }
    }

    const entries = items
      .map((it) => (typeof it.webkitGetAsEntry === 'function' ? it.webkitGetAsEntry() : null))
      .filter(Boolean);

    if (entries.length === 0) {
      if (dataTransfer.files && dataTransfer.files.length > 0) {
        handlePickedFiles(dataTransfer.files);
      }
      return;
    }

    const nextMap = new Map();
    const limitState = { count: 0, truncated: false };
    let rootName = '';
    if (entries.length === 1 && entries[0].isDirectory) {
      rootName = entries[0].name;
      const reader = entries[0].createReader();
      while (limitState.count < 500) {
        const batch = await new Promise((resolve) => reader.readEntries(resolve, () => resolve([])));
        if (!batch || batch.length === 0) break;
        for (const child of batch) {
          await collectDroppedEntry(child, '', nextMap, limitState);
          if (limitState.count >= 500) {
            limitState.truncated = true;
            break;
          }
        }
      }
    } else {
      for (const entry of entries) {
        await collectDroppedEntry(entry, '', nextMap, limitState);
      }
    }

    if (nextMap.size === 0) {
      showToast(i18nT('拖入的内容中没有可共享文件', 'No shareable files found in dropped items'));
      return;
    }
    dirHandle = null;
    selectedFiles = nextMap;
    virtualRootName = rootName;
    allowWrite = false;
    $('#chkAllowWrite').checked = false;
    $('#writeToggleWrap').hidden = true;
    updateFilesUI();
    syncPolicy();
    appendLog('info', i18nT(
      '已通过拖放授权 ' + (rootName ? '文件夹 ' + rootName + '（' + selectedFiles.size + ' 个文件' + (limitState.truncated ? '，已截断上限 500' : '') + '）' : selectedFiles.size + ' 个文件') + '（只读）',
      'Shared via drag & drop: ' + (rootName ? 'folder ' + rootName + ' (' + selectedFiles.size + ' files' + (limitState.truncated ? ', capped at 500' : '') + ')' : selectedFiles.size + ' file(s)') + ' (read-only)'
    ));
    if (!shareActive && !shareStarting) {
      startShare();
    }
  }

  function revokeFiles() {
    dirHandle = null;
    selectedFiles.clear();
    virtualRootName = '';
    allowWrite = false;
    $('#chkAllowWrite').checked = false;
    updateFilesUI();
    syncPolicy();
    appendLog('info', i18nT('已撤销文件与目录授权', 'Revoked file and folder access'));
  }

  function updateFilesUI() {
    const hasDir = !!dirHandle;
    const hasFiles = selectedFiles.size > 0;
    const enabled = hasDir || hasFiles;
    $('#filesSummary').hidden = !enabled;
    $('#btnRevokeFiles').hidden = !enabled;
    $('#filesPill').className = enabled ? 'pill on' : 'pill off';
    $('#filesPill').textContent = enabled
      ? (allowWrite ? i18nT('已授权·可写', 'Granted · RW') : i18nT('已授权·只读', 'Granted · RO'))
      : i18nT('未授权', 'Not granted');
    if (hasDir) {
      $('#filesRootName').textContent = '📁 ' + dirHandle.name;
      $('#filesRootDetail').textContent = allowWrite ? i18nT('目录读写权限', 'Folder read/write access') : i18nT('目录只读权限', 'Folder read-only access');
    } else if (hasFiles) {
      let total = 0;
      for (const f of selectedFiles.values()) total += f.size || 0;
      $('#filesRootName').textContent = virtualRootName
        ? i18nT('📁 ' + virtualRootName + '（' + selectedFiles.size + ' 个文件）', '📁 ' + virtualRootName + ' (' + selectedFiles.size + ' files)')
        : i18nT('📄 已选 ' + selectedFiles.size + ' 个文件/图片', '📄 ' + selectedFiles.size + ' file(s)/image(s) selected');
      $('#filesRootDetail').textContent = i18nT('总大小 ' + formatBytes(total) + ' · 只读', 'Total ' + formatBytes(total) + ' · Read-only');
    }
  }

  function normalizeRelParts(rawPath) {
    const raw = String(rawPath || '');
    if (raw.includes('\u0000')) {
      throw new Error('path_outside_root: 路径包含非法空字符');
    }
    let s = raw.replace(/\\/g, '/').trim();
    if (!s || s === '.' || s === '/') return [];
    s = s.replace(/^\/+/, '').replace(/\/+$/, '');
    if (!s) return [];
    const out = [];
    for (const seg of s.split('/')) {
      if (!seg || seg === '.') continue;
      if (seg === '..') {
        throw new Error('path_outside_root: 路径不允许越出浏览器授权根目录');
      }
      out.push(seg);
    }
    return out;
  }

  function globToRegExp(glob) {
    const re = '^' + String(glob || '').replace(/\*\*\/|\*\*|\*|\?|[.+^${}()|[\]\\]/g, (tok) => {
      if (tok === '**/') return '(?:.*/)?';
      if (tok === '**') return '.*';
      if (tok === '*') return '[^/]*';
      if (tok === '?') return '[^/]';
      return '\\' + tok;
    }) + '$';
    return new RegExp(re);
  }

  async function resolveHandle(parts, createFile) {
    if (!dirHandle) throw new Error('permission denied: 尚未授权目录');
    if (parts.length === 0) return { handle: dirHandle, kind: 'directory' };
    let cur = dirHandle;
    for (let i = 0; i < parts.length - 1; i++) {
      try {
        cur = await cur.getDirectoryHandle(parts[i], { create: !!createFile });
      } catch (err) {
        throw new Error('file_not_found: ' + parts.join('/'));
      }
    }
    const last = parts[parts.length - 1];
    if (createFile) {
      const fh = await cur.getFileHandle(last, { create: true });
      return { handle: fh, kind: 'file' };
    }
    try {
      const fh = await cur.getFileHandle(last);
      return { handle: fh, kind: 'file' };
    } catch (_) {
      try {
        const dh = await cur.getDirectoryHandle(last);
        return { handle: dh, kind: 'directory' };
      } catch (_) {
        throw new Error('file_not_found: ' + parts.join('/'));
      }
    }
  }

  async function resolveFileObject(rawPath) {
    const parts = normalizeRelParts(rawPath);
    const rel = parts.join('/');
    if (dirHandle) {
      const r = await resolveHandle(parts, false);
      if (r.kind !== 'file') throw new Error('not a file: ' + rel);
      return await r.handle.getFile();
    }
    const f = selectedFiles.get(rel);
    if (!f) throw new Error('file_not_found: ' + rel);
    return f;
  }

  async function runListDir(args) {
    const parts = normalizeRelParts(args && args.path);
    const recursive = !!(args && args.recursive);
    const maxEntries = Math.max(1, Math.min(2000, Number(args && args.max_entries) || 200));
    const globRe = args && args.glob ? globToRegExp(args.glob) : null;
    const entries = [];
    let total = 0;
    let truncated = false;

    if (!dirHandle) {
      // 虚拟只读目录树（支持 webkitdirectory / 拖放的多级子目录与单选文件）
      const prefix = parts.length > 0 ? parts.join('/') + '/' : '';
      const childDirs = new Set();
      let matchedPrefixAny = parts.length === 0;
      for (const [relPath, f] of selectedFiles.entries()) {
        if (prefix && !relPath.startsWith(prefix)) continue;
        matchedPrefixAny = true;
        const rest = prefix ? relPath.slice(prefix.length) : relPath;
        if (!rest) continue;
        const slash = rest.indexOf('/');
        if (!recursive && slash >= 0) {
          const dirName = rest.slice(0, slash);
          if (childDirs.has(dirName)) continue;
          childDirs.add(dirName);
          if (globRe && !globRe.test(dirName)) continue;
          if (entries.length >= maxEntries) {
            truncated = true;
            continue;
          }
          total++;
          entries.push({ name: dirName, kind: 'dir', size: 0, mtime: 0 });
        } else {
          const base = rest.split('/').pop() || rest;
          if (globRe && !globRe.test(base)) continue;
          if (entries.length >= maxEntries) {
            truncated = true;
            continue;
          }
          total++;
          entries.push({
            name: rest,
            kind: 'file',
            size: f.size || 0,
            mtime: Math.floor((f.lastModified || Date.now()) / 1000),
          });
        }
      }
      if (!matchedPrefixAny) {
        throw new Error('file_not_found: ' + parts.join('/'));
      }
      entries.sort((a, b) => (a.kind === b.kind ? a.name.localeCompare(b.name) : (a.kind === 'dir' ? -1 : 1)));
      return { entries, total, truncated };
    }

    const target = await resolveHandle(parts, false);
    if (target.kind !== 'directory') {
      throw new Error('not a directory: ' + parts.join('/'));
    }

    async function walk(dh, prefix) {
      for await (const [name, handle] of dh.entries()) {
        const rel = prefix ? prefix + '/' + name : name;
        const isDir = handle.kind === 'directory';
        const matched = !globRe || globRe.test(name);
        if (matched) {
          if (entries.length >= maxEntries) {
            truncated = true;
            return;
          }
          total++;
          let size = 0;
          let mtime = 0;
          if (!isDir) {
            try {
              const f = await handle.getFile();
              size = f.size || 0;
              mtime = Math.floor((f.lastModified || 0) / 1000);
            } catch (_) {}
          }
          entries.push({ name: rel, kind: isDir ? 'dir' : 'file', size, mtime });
        }
        if (isDir && recursive && !truncated) {
          await walk(handle, rel);
        }
      }
    }

    await walk(target.handle, '');
    const res = { entries, truncated };
    if (!(recursive && truncated)) res.total = total;
    return res;
  }

  async function runStat(args) {
    const parts = normalizeRelParts(args && args.path);
    if (!dirHandle) {
      if (parts.length === 0) {
        return { kind: 'dir', size: 0, mtime: Math.floor(Date.now() / 1000), mode: 0o755 };
      }
      const rel = parts.join('/');
      const f = selectedFiles.get(rel);
      if (f) {
        return { kind: 'file', size: f.size || 0, mtime: Math.floor((f.lastModified || 0) / 1000), mode: 0o644 };
      }
      const dirPrefix = rel + '/';
      for (const k of selectedFiles.keys()) {
        if (k.startsWith(dirPrefix)) {
          return { kind: 'dir', size: 0, mtime: Math.floor(Date.now() / 1000), mode: 0o755 };
        }
      }
      throw new Error('file_not_found: ' + rel);
    }
    const r = await resolveHandle(parts, false);
    if (r.kind === 'directory') {
      return { kind: 'dir', size: 0, mtime: Math.floor(Date.now() / 1000), mode: 0o755 };
    }
    const f = await r.handle.getFile();
    return { kind: 'file', size: f.size || 0, mtime: Math.floor((f.lastModified || 0) / 1000), mode: 0o644 };
  }

  async function runGlob(args) {
    const rootParts = normalizeRelParts(args && args.root);
    const pat = String((args && args.pattern) || '*');
    const re = globToRegExp(pat);
    const paths = [];
    const list = await runListDir({ path: rootParts.join('/'), recursive: pat.includes('/'), max_entries: 1000 });
    for (const e of list.entries) {
      const targetName = pat.includes('/') ? e.name : (e.name.split('/').pop() || e.name);
      if (re.test(targetName)) paths.push(e.name);
    }
    return { paths };
  }

  async function runReadFile(args) {
    const f = await resolveFileObject(args && args.path);
    const offset = Math.max(0, Number(args && args.offset) || 0);
    let length = Number(args && args.length) || READ_DEFAULT_CHUNK;
    if (length > READ_MAX_CHUNK) length = READ_MAX_CHUNK;
    if (length <= 0) length = READ_DEFAULT_CHUNK;

    const end = Math.min(f.size, offset + length);
    const slice = f.slice(offset, end);
    const bytes = new Uint8Array(await slice.arrayBuffer());
    const eof = end >= f.size;
    return {
      bytes: bytesToBase64(bytes),
      eof,
      as_text: !!(args && args.as_text),
    };
  }

  function withPathWriteLock(relKey, fn) {
    const prev = writeQueues.get(relKey) || Promise.resolve();
    const next = prev.catch(() => {}).then(fn);
    const tail = next.then(() => {}, () => {});
    writeQueues.set(relKey, tail);
    tail.finally(() => {
      if (writeQueues.get(relKey) === tail) {
        writeQueues.delete(relKey);
      }
    });
    return next;
  }

  async function runWriteFile(args) {
    if (!dirHandle || !allowWrite) {
      throw new Error('permission denied: 浏览器共享端当前未允许写入');
    }
    const parts = normalizeRelParts(args && args.path);
    if (parts.length === 0) throw new Error('invalid path');
    const relKey = parts.join('/');
    const data = base64ToBytes(args && args.content);

    const hasAt = args && args.at !== undefined && args.at !== null;
    let atPos = 0;
    if (hasAt) {
      atPos = Number(args.at);
      if (!Number.isFinite(atPos) || atPos < 0) {
        throw new Error('invalid args: at offset must be >= 0');
      }
    }

    return withPathWriteLock(relKey, async () => {
      if (!dirHandle || !allowWrite) {
        throw new Error('permission denied: 浏览器共享端当前未允许写入');
      }
      const create = hasAt || !!(args && args.create);
      const target = await resolveHandle(parts, create);
      if (target.kind !== 'file') throw new Error('cannot write to directory');

      const keepExisting = hasAt || !!(args && args.append);
      const writable = await target.handle.createWritable({ keepExistingData: keepExisting });
      try {
        if (hasAt) {
          await writable.write({ type: 'write', position: atPos, data });
        } else if (args && args.append) {
          const cur = await target.handle.getFile();
          await writable.write({ type: 'write', position: cur.size || 0, data });
        } else {
          await writable.write(data);
        }
        await writable.close();
      } catch (err) {
        try { await writable.abort(); } catch (_) {}
        throw err;
      }
      return { bytes_written: data.byteLength };
    });
  }

  async function runTailLog(args) {
    const f = await resolveFileObject(args && args.path);
    const nLines = Math.max(1, Math.min(5000, Number(args && args.lines) || 100));
    const readWindow = Math.min(f.size, 256 * 1024);
    const startOff = Math.max(0, f.size - readWindow);
    const rawBytes = new Uint8Array(await f.slice(startOff, f.size).arrayBuffer());
    // 非文件头切片时跳过开头可能被截断的 UTF-8 续字节（10xxxxxx）
    let skip = 0;
    if (startOff > 0) {
      while (skip < rawBytes.length && skip < 4 && (rawBytes[skip] & 0xc0) === 0x80) {
        skip++;
      }
    }
    const text = new TextDecoder('utf-8', { fatal: false }).decode(skip ? rawBytes.subarray(skip) : rawBytes);
    const allLines = text.replace(/\r\n/g, '\n').split('\n');
    if (allLines.length > 0 && allLines[allLines.length - 1] === '') allLines.pop();
    let out = allLines.slice(-nLines).join('\n') + (allLines.length ? '\n' : '');
    let truncated = false;
    const enc = new TextEncoder();
    const outBytes = enc.encode(out);
    if (outBytes.byteLength > TAIL_MAX_BYTES) {
      let cut = outBytes.byteLength - TAIL_MAX_BYTES;
      while (cut < outBytes.byteLength && (outBytes[cut] & 0xc0) === 0x80) {
        cut++;
      }
      out = new TextDecoder('utf-8', { fatal: false }).decode(outBytes.subarray(cut));
      truncated = true;
    }
    return { followed: false, lines: out, lines_truncated: truncated };
  }

  async function runGrep(callID, args) {
    const pat = String((args && args.pattern) || '');
    if (!pat) throw new Error('pattern required');
    let re;
    try {
      re = new RegExp(pat, args && args.ignore_case ? 'i' : '');
    } catch (err) {
      throw new Error('invalid grep pattern: ' + err.message);
    }
    const maxMatches = Math.max(1, Math.min(2000, Number(args && args.max_matches) || 500));
    const globRe = args && args.glob ? globToRegExp(args.glob) : null;
    const rootParts = normalizeRelParts(args && args.root);

    let canceled = false;
    const deadlineAt = performance.now() + GREP_DEADLINE_MS;
    activeCalls.set(callID, { kind: 'grep', stop: () => { canceled = true; } });

    const matches = [];
    let truncated = false;
    let scanned = 0;

    async function scanFile(relPath, f) {
      if (canceled || performance.now() > deadlineAt) {
        truncated = true;
        return;
      }
      if (f.size > GREP_MAX_FILE_BYTES) return;
      scanned++;
      const text = await f.text();
      if (canceled || text.includes('\u0000')) return; // 跳过二进制文件
      const lines = text.replace(/\r\n/g, '\n').split('\n');
      for (let i = 0; i < lines.length; i++) {
        if ((i & 255) === 0 && (canceled || performance.now() > deadlineAt)) {
          truncated = true;
          return;
        }
        const probeLine = lines[i].length > GREP_MAX_SCAN_LINE_CHARS
          ? lines[i].slice(0, GREP_MAX_SCAN_LINE_CHARS)
          : lines[i];
        if (re.test(probeLine)) {
          if (matches.length >= maxMatches) {
            truncated = true;
            return;
          }
          let lineText = lines[i];
          let textTrunc = false;
          if (lineText.length > GREP_MAX_LINE_LEN) {
            lineText = lineText.slice(0, GREP_MAX_LINE_LEN);
            textTrunc = true;
          }
          matches.push({
            file: relPath,
            line: i + 1,
            text: lineText,
            text_truncated: textTrunc || undefined,
          });
        }
      }
    }

    if (!dirHandle) {
      const rootStr = rootParts.join('/');
      const rootPrefix = rootStr ? rootStr + '/' : '';
      for (const [name, f] of selectedFiles.entries()) {
        if (canceled || truncated || scanned >= GREP_MAX_FILES || performance.now() > deadlineAt) {
          truncated = true;
          break;
        }
        if (rootStr && name !== rootStr && !name.startsWith(rootPrefix)) continue;
        const base = name.split('/').pop() || name;
        if (globRe && !globRe.test(base)) continue;
        const rel = rootPrefix && name.startsWith(rootPrefix) ? name.slice(rootPrefix.length) : name;
        await scanFile(rel, f);
      }
      return { matches, truncated };
    }

    const root = await resolveHandle(rootParts, false);
    if (root.kind === 'file') {
      await scanFile(rootParts.join('/'), await root.handle.getFile());
      return { matches, truncated };
    }

    async function walk(dh, prefix) {
      for await (const [name, handle] of dh.entries()) {
        if (canceled || truncated || scanned >= GREP_MAX_FILES || performance.now() > deadlineAt) {
          truncated = true;
          return;
        }
        const rel = prefix ? prefix + '/' + name : name;
        if (handle.kind === 'directory') {
          if (name === '.git' || name === 'node_modules') continue;
          await walk(handle, rel);
        } else {
          if (globRe && !globRe.test(name)) continue;
          try {
            await scanFile(rel, await handle.getFile());
          } catch (_) {}
        }
      }
    }
    await walk(root.handle, '');
    return { matches, truncated };
  }

  async function runFileMD5(callID, args) {
    const f = await resolveFileObject(args && args.path);
    const opened = await workerRpc('md5-open', {});
    if (!opened || !opened.ok || !opened.hid) {
      throw new Error((opened && opened.error) || '初始化 MD5 失败');
    }
    const hid = opened.hid;
    let canceled = false;
    activeCalls.set(callID, { kind: 'file_md5', stop: () => { canceled = true; } });
    let summed = false;
    try {
      for (let off = 0; off < f.size; off += MD5_CHUNK_BYTES) {
        if (canceled) throw new Error('cancelled');
        const buf = await f.slice(off, Math.min(f.size, off + MD5_CHUNK_BYTES)).arrayBuffer();
        const upd = await workerRpc('md5-update', { hid, buf }, [buf]);
        if (!upd || !upd.ok) {
          throw new Error((upd && upd.error) || 'MD5 分块计算失败');
        }
      }
      const res = await workerRpc('md5-sum', { hid });
      summed = true;
      if (!res || !res.ok || !res.md5) {
        throw new Error((res && res.error) || '计算 MD5 失败');
      }
      return { md5: res.md5, size: f.size || 0 };
    } finally {
      if (!summed && worker) {
        try { worker.postMessage({ type: 'md5-close', hid }); } catch (_) {}
      }
    }
  }

  // ---------------- 工具分发 ----------------

  function cancelActiveCall(callID) {
    const c = activeCalls.get(callID);
    if (c) {
      activeCalls.delete(callID);
      try { c.stop(); } catch (_) {}
    }
  }

  function cancelAllActiveCalls() {
    for (const id of Array.from(activeCalls.keys())) {
      cancelActiveCall(id);
    }
  }

  async function handleToolInvoke(callID, tool, argsJSON) {
    let args = {};
    try { args = argsJSON ? JSON.parse(argsJSON) : {}; } catch (_) {}

    const sendDone = (ok, payload) => {
      activeCalls.delete(callID);
      if (worker) {
        worker.postMessage({
          type: 'tool-done',
          callID,
          ok,
          payload: ok ? JSON.stringify(payload || {}) : String(payload || 'tool error'),
        });
      }
    };

    try {
      let result;
      switch (tool) {
        case 'screen_capture':
          result = await runScreenCapture(args);
          break;
        case 'desktop_stream':
          result = await startDesktopStream(callID, args);
          break;
        case 'webrtc_signal':
          result = await runWebRTCSignal(callID, args);
          break;
        case 'list_dir':
          result = await runListDir(args);
          break;
        case 'stat':
          result = await runStat(args);
          break;
        case 'glob':
          result = await runGlob(args);
          break;
        case 'read_file':
          result = await runReadFile(args);
          break;
        case 'write_file':
          result = await runWriteFile(args);
          break;
        case 'tail_log':
          result = await runTailLog(args);
          break;
        case 'grep':
          result = await runGrep(callID, args);
          break;
        case 'file_md5':
          result = await runFileMD5(callID, args);
          break;
        default:
          throw new Error('unsupported webshare tool: ' + tool);
      }
      sendDone(true, result);
    } catch (err) {
      sendDone(false, (err && err.message) || String(err));
    }
  }

  // ---------------- 事件绑定 ----------------

  function applyShareLanguage(isInit) {
    document.title = i18nT('Remote Assist Web · 发起共享 (Share)', 'Remote Assist Web · Browser Share');
    if (isInit && window.RatI18n) {
      window.RatI18n.applyI18nAttrs();
      window.RatI18n.updateLangButtons();
    }
    if (cachedRelayCfg !== null || ($('#relaySelect') && $('#relaySelect').options.length > 0)) {
      renderRelayOptions(cachedRelayCfg);
    }
    renderShareToggleBtn();
    renderMediaBtns();
    renderConnStatusByKey();
    renderCodeMeta();
    refreshPeerStatusDisplay();
    renderScreenPill();
    updatePreviewMeta();
    updateFilesUI();
    renderDesktopNotice();
    renderStartError();
    renderStreamStat();
    const note = $('#screenSupportNote');
    if (note && !note.hidden) {
      note.textContent = i18nT(
        '提示：当前浏览器（如移动端浏览器）不支持系统录屏，可使用「共享摄像头」或「选择文件 / 图片」。',
        'Note: This browser (e.g. mobile) does not support screen capture. Use "Share Camera" or pick files/images instead.'
      );
    }
    const emptyLog = $('#auditLog .log-empty');
    if (emptyLog) {
      emptyLog.textContent = emptyLog.dataset.cleared === '1'
        ? i18nT('日志已清空。', 'Log cleared.')
        : i18nT('尚未开启共享，所有访问记录将在此实时展示。', 'Sharing has not started yet. All remote activity will appear here in real time.');
    }
  }

  function init() {
    if (window.RatI18n) {
      window.RatI18n.bindLangButton($('#btnLang'));
      window.RatI18n.onChange(() => applyShareLanguage(false));
    }
    applyShareLanguage(true);
    initRelaySelector();

    if (!navigator.mediaDevices || typeof navigator.mediaDevices.getDisplayMedia !== 'function') {
      const note = $('#screenSupportNote');
      if (note) {
        note.hidden = false;
        note.textContent = i18nT(
          '提示：当前浏览器（如移动端浏览器）不支持系统录屏，可使用「共享摄像头」或「选择文件 / 图片」。',
          'Note: This browser (e.g. mobile) does not support screen capture. Use "Share Camera" or pick files/images instead.'
        );
      }
      const btn = $('#btnShareScreen');
      if (btn) btn.disabled = true;
    }

    $('#btnToggleShare').addEventListener('click', () => {
      if (shareActive) stopShare();
      else startShare();
    });

    $('#btnCopyCode').addEventListener('click', async () => {
      if (!activeCode) return;
      try {
        await navigator.clipboard.writeText(activeCode);
        showToast(i18nT('已复制协助码：', 'Copied assist code: ') + activeCode);
      } catch (_) {
        showToast(i18nT('请手动复制协助码：', 'Please copy assist code manually: ') + activeCode);
      }
    });

    $('#btnShareScreen').addEventListener('click', () => {
      if (mediaStream && mediaKind === 'screen') stopMediaShare(false);
      else startMediaShare('screen');
    });
    $('#btnShareCamera').addEventListener('click', () => {
      if (mediaStream && mediaKind === 'camera') stopMediaShare(false);
      else startMediaShare('camera');
    });
    $('#btnQuickStopScreen').addEventListener('click', () => stopMediaShare(false));
    renderShareToggleBtn();
    renderMediaBtns();

    $('#fileInput').addEventListener('change', (ev) => {
      handlePickedFiles(ev.target.files);
      ev.target.value = '';
    });
    $('#btnRevokeFiles').addEventListener('click', revokeFiles);

    // 拖放文件夹/文件直接授权（零系统模态弹窗），点击拖放区可选取单个/多个文件与图片
    const dropCard = $('#filesCard');
    const dropZone = $('#dropZone');
    if (dropZone) {
      dropZone.addEventListener('click', () => $('#fileInput').click());
      dropZone.addEventListener('keydown', (ev) => {
        if (ev.key === 'Enter' || ev.key === ' ') {
          ev.preventDefault();
          $('#fileInput').click();
        }
      });
    }
    if (dropCard) {
      dropCard.addEventListener('dragover', (ev) => {
        ev.preventDefault();
        if (dropZone) dropZone.classList.add('dragover');
      });
      dropCard.addEventListener('dragleave', (ev) => {
        if (!dropCard.contains(ev.relatedTarget) && dropZone) {
          dropZone.classList.remove('dragover');
        }
      });
      dropCard.addEventListener('drop', (ev) => {
        ev.preventDefault();
        if (dropZone) dropZone.classList.remove('dragover');
        handleDroppedItems(ev.dataTransfer);
      });
    }

    const video = $('#previewVideo');
    if (video) {
      video.addEventListener('loadedmetadata', updatePreviewMeta);
      video.addEventListener('resize', updatePreviewMeta);
    }

    $('#chkAllowWrite').addEventListener('change', async (ev) => {
      const want = !!ev.target.checked;
      const targetHandle = dirHandle;
      if (want && targetHandle && typeof targetHandle.requestPermission === 'function') {
        try {
          const perm = await targetHandle.requestPermission({ mode: 'readwrite' });
          if (dirHandle !== targetHandle) {
            ev.target.checked = allowWrite;
            return;
          }
          if (perm !== 'granted') {
            ev.target.checked = false;
            showToast(i18nT('未获得目录写入权限，保持只读模式', 'Write permission denied; staying read-only'));
            return;
          }
        } catch (err) {
          if (dirHandle !== targetHandle) return;
          ev.target.checked = false;
          showToast(i18nT('申请写入权限失败：', 'Failed to request write permission: ') + err.message);
          return;
        }
      }
      if (dirHandle !== targetHandle) return;
      allowWrite = want;
      updateFilesUI();
      syncPolicy();
      appendLog(want ? 'warn' : 'info', want
        ? i18nT('已允许远端向授权目录写入文件', 'Write access enabled for shared folder')
        : i18nT('已切回只读模式', 'Switched back to read-only mode'));
    });

    $('#btnClearLog').addEventListener('click', () => {
      const empty = document.createElement('div');
      empty.className = 'log-empty';
      empty.dataset.cleared = '1';
      empty.textContent = i18nT('日志已清空。', 'Log cleared.');
      $('#auditLog').replaceChildren(empty);
    });

    window.addEventListener('beforeunload', () => {
      closeWebRTC(true);
      stopMediaShare(true);
      if (worker) {
        try { worker.postMessage({ type: 'stop' }); } catch (_) {}
      }
    });
  }

  init();
})();
