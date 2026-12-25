/*
 * Remote Assist 浏览器共享端（share）WASM 协议 Worker：
 * 复用同一个 /assets/web/remote_help.wasm（内含 internal/webshare + internal/agent.Daemon），
 * 托管到目标 Relay 的 WebSocket 连接，把远端工具请求转发回主线程执行，
 * 并通过 Transferable ArrayBuffer 零拷贝接收主线程编码的桌面帧与文件块。
 */
'use strict';

importScripts('/assets/web/wasm_exec.js');

let wasmReadyPromise = null;
let activeWS = null;
let connectingWS = null;
let abortPendingWS = null;
let webConfigPromise = null;
let currentPolicy = { screen_enabled: false, files_enabled: false, allow_write: false };
let shareGen = 0;
const MAX_WS_BUFFERED_BYTES = 384 * 1024;
const tickTimers = new Map();

function clearAllTickTimers() {
  for (const t of tickTimers.values()) {
    clearInterval(t);
  }
  tickTimers.clear();
}

function emitLog(level, text) {
  self.postMessage({ type: 'log', level: level || 'info', text: String(text || '') });
}

function ensureWasmReady() {
  if (wasmReadyPromise) return wasmReadyPromise;
  wasmReadyPromise = new Promise(async (resolve, reject) => {
    try {
      const go = new Go();
      let readyResolve = null;
      const readyBarrier = new Promise((r) => { readyResolve = r; });
      self.onRatWasmReady = () => {
        if (readyResolve) readyResolve();
      };

      const wasmURL = '/assets/web/remote_help.wasm';
      const resp = await fetch(wasmURL, { credentials: 'same-origin' });
      if (!resp.ok) {
        throw new Error('加载 remote_help.wasm 失败 (HTTP ' + resp.status + ')');
      }
      let result;
      if (typeof WebAssembly.instantiateStreaming === 'function') {
        try {
          result = await WebAssembly.instantiateStreaming(resp.clone(), go.importObject);
        } catch (_) {
          const buf = await resp.arrayBuffer();
          result = await WebAssembly.instantiate(buf, go.importObject);
        }
      } else {
        const buf = await resp.arrayBuffer();
        result = await WebAssembly.instantiate(buf, go.importObject);
      }

      go.run(result.instance).catch((err) => {
        wasmReadyPromise = null;
        clearAllTickTimers();
        closeActiveWS();
        self.postMessage({ type: 'worker-error', error: String(err) });
      });
      await readyBarrier;
      emitLog('info', 'Go WASM 共享协议核心已就绪');
      resolve();
    } catch (err) {
      wasmReadyPromise = null;
      reject(err);
    }
  });
  return wasmReadyPromise;
}

function loadWebConfig() {
  if (webConfigPromise) return webConfigPromise;
  webConfigPromise = fetch('/web_config.json', { credentials: 'same-origin', cache: 'no-cache' })
    .then((resp) => {
      if (!resp.ok) return null;
      return resp.json().catch(() => null);
    })
    .catch(() => null);
  return webConfigPromise;
}

function isLocalHostname(h) {
  const low = String(h || '').toLowerCase();
  return low === 'localhost' || low === '127.0.0.1' || low === '[::1]' || low === '::1';
}

function normalizeWSUrl(target) {
  const defaultProto = self.location.protocol === 'https:' ? 'wss:' : 'ws:';
  let raw = String(target || '').trim();
  if (!raw) {
    return defaultProto + '//' + self.location.host + '/ws';
  }
  if (raw.startsWith('//')) {
    raw = defaultProto + raw;
  } else if (/^https?:\/\//i.test(raw)) {
    raw = raw.replace(/^http/i, 'ws');
  } else if (!/^[a-z][a-z0-9+.-]*:\/\//i.test(raw)) {
    if (!raw.startsWith('[') && (raw.match(/:/g) || []).length >= 2 && !raw.includes('/')) {
      raw = '[' + raw + ']';
    }
    raw = defaultProto + '//' + raw;
  }
  let u;
  try {
    u = new URL(raw);
  } catch (_) {
    throw new Error('中继地址格式无效: ' + target);
  }
  if (u.protocol !== 'ws:' && u.protocol !== 'wss:') {
    throw new Error('中继地址仅支持 ws:// 或 wss:// 协议');
  }
  if (!u.host || u.username || u.password) {
    throw new Error('中继地址缺少有效主机名或包含非法凭据');
  }
  if (self.location.protocol === 'https:' && u.protocol !== 'wss:' && !isLocalHostname(u.hostname)) {
    throw new Error('HTTPS 页面仅允许连接 wss:// 加密中继地址');
  }
  if (!u.pathname || u.pathname === '/') {
    u.pathname = '/ws';
  }
  return u.toString();
}

function closeActiveWS() {
  if (abortPendingWS) {
    const fn = abortPendingWS;
    abortPendingWS = null;
    try { fn(); } catch (_) {}
  }
  if (connectingWS) {
    const ws = connectingWS;
    connectingWS = null;
    ws.onopen = ws.onmessage = ws.onerror = ws.onclose = null;
    try { ws.close(); } catch (_) {}
  }
  if (activeWS) {
    const ws = activeWS;
    activeWS = null;
    ws.onopen = ws.onmessage = ws.onerror = ws.onclose = null;
    try { ws.close(); } catch (_) {}
  }
}

function openWebSocket(wsUrl) {
  return new Promise((resolve, reject) => {
    let settled = false;
    let ws;
    try {
      ws = new WebSocket(wsUrl);
    } catch (err) {
      reject(new Error('无法创建 WebSocket (' + wsUrl + '): ' + err.message));
      return;
    }
    connectingWS = ws;
    const timer = setTimeout(() => {
      if (settled) return;
      settled = true;
      abortPendingWS = null;
      if (connectingWS === ws) connectingWS = null;
      ws.onopen = ws.onerror = ws.onclose = null;
      try { ws.close(); } catch (_) {}
      reject(new Error('连接中继服务器超时 (' + wsUrl + ')'));
    }, 15000);

    abortPendingWS = () => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      if (connectingWS === ws) connectingWS = null;
      ws.onopen = ws.onerror = ws.onclose = null;
      try { ws.close(); } catch (_) {}
      reject(new Error('连接已取消'));
    };

    ws.onopen = () => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      abortPendingWS = null;
      if (connectingWS === ws) connectingWS = null;
      resolve(ws);
    };
    ws.onerror = () => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      abortPendingWS = null;
      if (connectingWS === ws) connectingWS = null;
      reject(new Error('连接中继服务器失败 (' + wsUrl + ')'));
    };
    ws.onclose = (ev) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      abortPendingWS = null;
      if (connectingWS === ws) connectingWS = null;
      reject(new Error('中继连接被关闭 (code=' + ev.code + ')'));
    };
  });
}

function buildAutoCandidates(cfg) {
  const seen = new Set();
  const list = [];
  const domesticSet = new Set(
    Array.isArray(cfg && cfg.domesticNodes) && cfg.domesticNodes.length
      ? cfg.domesticNodes.map((s) => String(s).toUpperCase())
      : ['B', 'W', 'A']
  );
  const labels = (cfg && cfg.nodeLabels && typeof cfg.nodeLabels === 'object') ? cfg.nodeLabels : {};
  const nodes = (cfg && cfg.nodes && typeof cfg.nodes === 'object') ? cfg.nodes : {};
  const add = (prefix, rawUrl) => {
    if (!rawUrl) return;
    let url;
    try { url = normalizeWSUrl(rawUrl); } catch (_) { return; }
    if (seen.has(url)) return;
    seen.add(url);
    const key = String(prefix || '').toUpperCase();
    list.push({
      prefix: key,
      label: (key && (labels[key] || labels[prefix])) || (key ? ('节点 ' + key) : url),
      url,
      domestic: key ? domesticSet.has(key) : false,
    });
  };
  const order = Array.isArray(cfg && cfg.autoOrder) && cfg.autoOrder.length
    ? cfg.autoOrder
    : Object.keys(nodes);
  for (const p of order) {
    const key = String(p || '').toUpperCase();
    if (nodes[key] || nodes[p]) {
      add(key, nodes[key] || nodes[p]);
    }
  }
  for (const [p, addr] of Object.entries(nodes)) {
    add(p, addr);
  }
  if (cfg && cfg.defaultRelay) {
    add('', cfg.defaultRelay);
  }
  if (list.length === 0) {
    list.push({
      prefix: '',
      label: '当前站点',
      url: normalizeWSUrl(''),
      domestic: true,
    });
  }
  return list;
}

// 国内优先并发竞速连接 WebSocket：
// - 国内候选节点（B / W / A）立即并发拨号，最先连上者胜出，其余立即关闭；
// - 海外/非国内兜底节点（如 C）延迟 500ms 起跑（若所有国内节点提前全部失败则立即起跑），
//   保证国内网络永远优先走国内低延迟节点，海外或国内节点全挂时仍可无感兜底。
function raceBestWebSocket(candidates, myGen) {
  return new Promise((resolve, reject) => {
    if (myGen !== shareGen) {
      reject(new Error('连接已取消'));
      return;
    }
    if (!candidates || !candidates.length) {
      reject(new Error('没有可用的中继节点'));
      return;
    }
    const domestic = candidates.filter((c) => c.domestic);
    const fallback = candidates.filter((c) => !c.domestic);
    const firstWave = domestic.length ? domestic : candidates;
    const secondWave = domestic.length ? fallback : [];

    let settled = false;
    let pending = candidates.length;
    let firstWavePending = firstWave.length;
    let secondStarted = false;
    let secondTimer = null;
    const sockets = new Set();
    const errors = [];

    const cleanupAll = (winnerWS) => {
      if (secondTimer) {
        clearTimeout(secondTimer);
        secondTimer = null;
      }
      clearTimeout(totalTimer);
      if (abortPendingWS === abortRace) abortPendingWS = null;
      for (const s of sockets) {
        if (s === winnerWS) continue;
        s.onopen = s.onmessage = s.onerror = s.onclose = null;
        try { s.close(1000, 'race_lost'); } catch (_) {}
      }
      sockets.clear();
    };

    const failIfDone = () => {
      if (settled) return;
      if (!secondStarted && firstWavePending <= 0 && secondWave.length > 0) {
        startSecondWave();
        return;
      }
      if (pending <= 0) {
        settled = true;
        cleanupAll(null);
        reject(new Error('所有候选节点均连接失败：' + (errors[0] || '网络不可达')));
      }
    };

    const launchCandidate = (cand, isFirstWave) => {
      if (settled) return;
      if (myGen !== shareGen) {
        abortRace();
        return;
      }
      const t0 = Date.now();
      let ws;
      try {
        ws = new WebSocket(cand.url);
      } catch (err) {
        errors.push(cand.label + ': ' + err.message);
        pending--;
        if (isFirstWave) firstWavePending--;
        failIfDone();
        return;
      }
      sockets.add(ws);
      let done = false;
      const onFail = (reason) => {
        if (done) return;
        done = true;
        sockets.delete(ws);
        ws.onopen = ws.onerror = ws.onclose = null;
        try { ws.close(); } catch (_) {}
        errors.push(cand.label + ': ' + reason);
        pending--;
        if (isFirstWave) firstWavePending--;
        failIfDone();
      };
      ws.onopen = () => {
        if (done) return;
        done = true;
        ws.onopen = null;
        if (settled || myGen !== shareGen) {
          ws.onerror = ws.onclose = null;
          try { ws.close(1000, 'race_lost'); } catch (_) {}
          if (!settled && myGen !== shareGen) abortRace();
          return;
        }
        settled = true;
        const connectMs = Math.max(1, Date.now() - t0);
        cleanupAll(ws);
        resolve({ ws, url: cand.url, label: cand.label, prefix: cand.prefix, connectMs });
      };
      ws.onerror = () => onFail('连接失败');
      ws.onclose = (ev) => onFail('关闭 code=' + ev.code);
    };

    const startSecondWave = () => {
      if (secondStarted || settled) return;
      if (myGen !== shareGen) {
        abortRace();
        return;
      }
      secondStarted = true;
      if (secondTimer) {
        clearTimeout(secondTimer);
        secondTimer = null;
      }
      for (const cand of secondWave) {
        launchCandidate(cand, false);
      }
    };

    const totalTimer = setTimeout(() => {
      if (settled) return;
      settled = true;
      cleanupAll(null);
      reject(new Error('自动选优连接中继超时（请检查网络或手动指定节点）'));
    }, 15000);

    const abortRace = () => {
      if (settled) return;
      settled = true;
      cleanupAll(null);
      reject(new Error('连接已取消'));
    };
    abortPendingWS = abortRace;

    for (const cand of firstWave) {
      launchCandidate(cand, true);
    }
    if (secondWave.length > 0 && !settled && !secondStarted) {
      secondTimer = setTimeout(startSecondWave, 500);
    }
  });
}

async function handleStart(msg) {
  const myGen = ++shareGen;
  try {
    await ensureWasmReady();
    if (myGen !== shareGen) {
      self.postMessage({ type: 'rpc-res', id: msg.id, data: { ok: false, error: '连接已被新操作取代' } });
      return;
    }
    clearAllTickTimers();
    closeActiveWS();
    if (typeof self.ratShareStop === 'function') {
      await new Promise((resolve) => self.ratShareStop(() => resolve()));
    }
    if (myGen !== shareGen) {
      self.postMessage({ type: 'rpc-res', id: msg.id, data: { ok: false, error: '连接已被新操作取代' } });
      return;
    }

    const rawRelay = String(msg.relay || '').trim();
    const isAuto = !rawRelay || rawRelay === '__auto__';
    let ws;
    let wsUrl = '';
    let nodeLabel = '';
    let nodeCode = '';
    let connectMs = 0;

    if (isAuto) {
      const cfg = await loadWebConfig();
      if (myGen !== shareGen) {
        self.postMessage({ type: 'rpc-res', id: msg.id, data: { ok: false, error: '连接已取消' } });
        return;
      }
      const candidates = buildAutoCandidates(cfg);
      if (candidates.length > 1) {
        const names = candidates.filter((c) => c.domestic).map((c) => c.prefix || c.label).join('/');
        emitLog('info', '正在自动测速选优（国内节点优先：' + (names || '全部节点') + '）...');
        const picked = await raceBestWebSocket(candidates, myGen);
        ws = picked.ws;
        wsUrl = picked.url;
        nodeLabel = picked.label;
        nodeCode = picked.prefix || '';
        connectMs = picked.connectMs;
        emitLog('info', '已自动接入最快节点 ' + nodeLabel + ' (' + wsUrl + ' · ' + connectMs + ' ms)');
      } else {
        const fallbackCand = candidates[0] || { url: normalizeWSUrl(''), label: '当前站点', prefix: '' };
        wsUrl = fallbackCand.url;
        nodeLabel = fallbackCand.label;
        nodeCode = fallbackCand.prefix || '';
        emitLog('info', '正在连接中继 ' + wsUrl + ' ...');
        const t0 = Date.now();
        ws = await openWebSocket(wsUrl);
        connectMs = Math.max(1, Date.now() - t0);
      }
    } else {
      wsUrl = normalizeWSUrl(rawRelay);
      const cfg = await loadWebConfig();
      if (myGen !== shareGen) {
        self.postMessage({ type: 'rpc-res', id: msg.id, data: { ok: false, error: '连接已取消' } });
        return;
      }
      if (cfg && cfg.nodes && typeof cfg.nodes === 'object') {
        const labels = (cfg.nodeLabels && typeof cfg.nodeLabels === 'object') ? cfg.nodeLabels : {};
        for (const prefix of Object.keys(cfg.nodes)) {
          try {
            if (normalizeWSUrl(cfg.nodes[prefix]) === wsUrl) {
              nodeCode = String(prefix).toUpperCase();
              nodeLabel = labels[prefix] || labels[nodeCode] || ('节点 ' + nodeCode);
              break;
            }
          } catch (_) {}
        }
      }
      emitLog('info', '正在连接中继 ' + wsUrl + ' ...');
      const t0 = Date.now();
      ws = await openWebSocket(wsUrl);
      connectMs = Math.max(1, Date.now() - t0);
    }

    if (myGen !== shareGen) {
      try { ws.close(); } catch (_) {}
      self.postMessage({ type: 'rpc-res', id: msg.id, data: { ok: false, error: '连接已取消' } });
      return;
    }
    activeWS = ws;

    ws.onmessage = (ev) => {
      if (activeWS !== ws || myGen !== shareGen) return;
      if (typeof ev.data === 'string' && typeof self.ratShareFeed === 'function') {
        self.ratShareFeed(ev.data);
      }
    };
    ws.onclose = (ev) => {
      if (activeWS !== ws) return;
      activeWS = null;
      if (myGen !== shareGen) return;
      const reason = ev.reason || ('WebSocket 已关闭 (code=' + ev.code + ')');
      if (typeof self.ratShareWsClosed === 'function') {
        self.ratShareWsClosed(reason);
      }
    };
    ws.onerror = () => {
      // onclose 会随后接管清理
    };

    const req = {
      server: wsUrl,
      host: msg.host || 'webshare@Browser',
      client_id: msg.clientId || '',
      request_code: msg.requestCode || '',
      reuse_token: msg.reuseToken || '',
    };

    const resultJSON = await new Promise((resolve) => {
      self.ratShareStart(
        JSON.stringify(req),
        (text) => {
          if (activeWS !== ws || ws.readyState !== WebSocket.OPEN) {
            return 'websocket not open';
          }
          try {
            ws.send(text);
            return '';
          } catch (err) {
            return String(err);
          }
        },
        () => {
          if (activeWS === ws) {
            closeActiveWS();
          }
        },
        (eventName, data) => {
          if (myGen !== shareGen) return;
          self.postMessage({ type: 'event', event: eventName, data: data || '' });
        },
        (callID, tool, argsJSON) => {
          if (myGen !== shareGen) return;
          self.postMessage({ type: 'tool-invoke', callID, tool, argsJSON });
        },
        (callID) => {
          if (myGen !== shareGen) return;
          self.postMessage({ type: 'tool-cancel', callID });
        },
        (resStr) => resolve(resStr)
      );
    });

    const parsed = JSON.parse(resultJSON);
    if (parsed.ok && myGen === shareGen) {
      if (parsed.result) {
        if (nodeCode) parsed.result.node_code = nodeCode;
        if (nodeLabel) parsed.result.node_label = nodeLabel;
        if (connectMs > 0) parsed.result.connect_ms = connectMs;
      }
      if (typeof self.ratShareSetPolicy === 'function') {
        self.ratShareSetPolicy(JSON.stringify(currentPolicy));
      }
    }
    self.postMessage({ type: 'rpc-res', id: msg.id, data: parsed });
  } catch (err) {
    self.postMessage({
      type: 'rpc-res',
      id: msg.id,
      data: { ok: false, error: (err && err.message) || String(err) },
    });
  }
}

async function handleStop(msg) {
  shareGen++;
  clearAllTickTimers();
  closeActiveWS();
  if (typeof self.ratShareStop === 'function') {
    await new Promise((resolve) => self.ratShareStop(() => resolve()));
  }
  self.postMessage({ type: 'rpc-res', id: msg.id, data: { ok: true } });
}

self.onmessage = async (ev) => {
  const m = ev.data || {};
  switch (m.type) {
    case 'start':
      await handleStart(m);
      break;
    case 'stop':
      await handleStop(m);
      break;
    case 'set-policy':
      currentPolicy = Object.assign({}, currentPolicy, m.policy || {});
      if (typeof self.ratShareSetPolicy === 'function') {
        self.ratShareSetPolicy(JSON.stringify(currentPolicy));
      }
      break;
    case 'set-p2p':
      if (typeof self.ratShareSetP2P === 'function') {
        const gen = Number(m.peerGen);
        self.ratShareSetP2P(!!m.alive, String(m.path || ''), Number.isFinite(gen) && gen > 0 ? Math.floor(gen) : 0);
      }
      break;
    case 'tool-done':
      if (typeof self.ratShareToolDone === 'function') {
        self.ratShareToolDone(m.callID, !!m.ok, String(m.payload || ''));
      }
      break;
    case 'stream-chunk': {
      let queued = -1;
      if (activeWS && activeWS.bufferedAmount > MAX_WS_BUFFERED_BYTES) {
        // WebSocket 发送缓冲已积压：立即通知主线程背压丢帧，避免形成秒级延迟雪崩。
        queued = -2;
      } else if (typeof self.ratShareStreamChunk === 'function' && m.buf) {
        queued = self.ratShareStreamChunk(m.callID, m.stream || 'desktop', new Uint8Array(m.buf));
      }
      if (m.ackId) {
        self.postMessage({ type: 'chunk-ack', ackId: m.ackId, callID: m.callID, queued });
      }
      break;
    }
    case 'start-tick': {
      const prev = tickTimers.get(m.callID);
      if (prev) clearInterval(prev);
      const ms = Math.max(16, Math.min(500, Number(m.intervalMs) || 50));
      const t = setInterval(() => {
        self.postMessage({ type: 'tick', callID: m.callID });
      }, ms);
      tickTimers.set(m.callID, t);
      break;
    }
    case 'stop-tick': {
      const prev = tickTimers.get(m.callID);
      if (prev) {
        clearInterval(prev);
        tickTimers.delete(m.callID);
      }
      break;
    }
    case 'md5-open': {
      try {
        await ensureWasmReady();
        const hid = typeof self.ratMD5Open === 'function' ? self.ratMD5Open() : '';
        self.postMessage({ type: 'rpc-res', id: m.id, data: { ok: !!hid, hid } });
      } catch (err) {
        self.postMessage({ type: 'rpc-res', id: m.id, data: { ok: false, error: String(err) } });
      }
      break;
    }
    case 'md5-update': {
      try {
        const ok = typeof self.ratMD5Update === 'function' && m.buf
          ? !!self.ratMD5Update(m.hid, new Uint8Array(m.buf))
          : false;
        self.postMessage({ type: 'rpc-res', id: m.id, data: { ok } });
      } catch (err) {
        self.postMessage({ type: 'rpc-res', id: m.id, data: { ok: false, error: String(err) } });
      }
      break;
    }
    case 'md5-sum': {
      try {
        const md5 = typeof self.ratMD5Sum === 'function' ? self.ratMD5Sum(m.hid) : '';
        self.postMessage({ type: 'rpc-res', id: m.id, data: { ok: !!md5, md5 } });
      } catch (err) {
        self.postMessage({ type: 'rpc-res', id: m.id, data: { ok: false, error: String(err) } });
      }
      break;
    }
    case 'md5-close': {
      if (typeof self.ratMD5Close === 'function' && m.hid) {
        self.ratMD5Close(m.hid);
      }
      break;
    }
    default:
      break;
  }
};
