/*
 * Remote Assist 应急 Web 协议 Worker：
 * 在独立 Web Worker 线程中加载 Go WASM（internal/proto + internal/mcp.Bridge + internal/webclient）
 * 并托管到目标 Relay 的 WebSocket 连接；解密后的桌面帧/终端输出通过 Transferable ArrayBuffer 零拷贝交回主线程。
 *
 * 支持两种部署形态：
 *   1. Relay 同源托管（默认）：无 /web_config.json，自动连接当前站点的 ws(s)://<host>/ws；
 *   2. 静态托管（如 Cloudflare Pages）：读取 /web_config.json（及白名单内 ?relay= / directoryUrl），
 *      按「手填中继 / code@server → 协助码首字符节点映射 → directory 节点列表 → defaultRelay」自动路由。
 */
'use strict';

importScripts('/assets/web/wasm_exec.js');

let wasmReadyPromise = null;
let activeWS = null;
let connectingWS = null;
let abortPendingWS = null;
let connectGen = 0;
let activeConnectId = '';
let webConfigPromise = null;
let pageQueryRelay = '';
let warnedRejectedQueryRelay = false;
let cachedDirUrl = '';
let cachedDirNodes = null; // Map<PREFIX, {addr, isDefault, status}>
let cachedDirAt = 0;

function emitLog(source, text, level) {
  self.postMessage({ type: 'log', source: source || 'wasm', text: String(text || ''), level: level || '' });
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
      let result;
      if (typeof WebAssembly.instantiateStreaming === 'function') {
        const resp = await fetch(wasmURL, { credentials: 'same-origin' });
        if (!resp.ok) {
          throw new Error('加载 remote_help.wasm 失败 (HTTP ' + resp.status + ')，请先编译 WASM 或通过 --web-dir 指定目录');
        }
        try {
          result = await WebAssembly.instantiateStreaming(resp.clone(), go.importObject);
        } catch (_) {
          const buf = await resp.arrayBuffer();
          result = await WebAssembly.instantiate(buf, go.importObject);
        }
      } else {
        const resp = await fetch(wasmURL, { credentials: 'same-origin' });
        if (!resp.ok) {
          throw new Error('加载 remote_help.wasm 失败 (HTTP ' + resp.status + ')');
        }
        const buf = await resp.arrayBuffer();
        result = await WebAssembly.instantiate(buf, go.importObject);
      }

      // go.run 永不返回（main select{} 常驻），异常退出时重置状态并通知主线程重建 Worker
      go.run(result.instance).catch((err) => {
        wasmReadyPromise = null;
        closeActiveWS();
        self.postMessage({ type: 'worker-error', error: String(err) });
      });
      await readyBarrier;
      emitLog('wasm', 'Go WASM 协议核心已就绪', 'info');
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
      if (resp.status === 404) return null;
      if (!resp.ok) {
        webConfigPromise = null;
        return null;
      }
      return resp.json().catch(() => {
        webConfigPromise = null;
        return null;
      });
    })
    .catch(() => {
      webConfigPromise = null;
      return null;
    });
  return webConfigPromise;
}

function splitCodeServer(rawCode, rawServer) {
  let code = String(rawCode || '').trim();
  let server = String(rawServer || '').trim();
  const at = code.indexOf('@');
  if (at > 0 && at < code.length - 1) {
    if (!server) {
      server = code.slice(at + 1).trim();
    }
    code = code.slice(0, at).trim();
  }
  return { code, server };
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
  } else if (!/^wss?:\/\//i.test(raw)) {
    // 裸 IPv6 地址补方括号（如 ::1 -> [::1]）
    if (!raw.startsWith('[') && (raw.match(/:/g) || []).length >= 2 && !raw.includes('/')) {
      raw = '[' + raw + ']';
    }
    raw = defaultProto + '//' + raw;
  }
  try {
    const u = new URL(raw);
    if (!u.pathname || u.pathname === '/') {
      u.pathname = '/ws';
    }
    return u.toString();
  } catch (_) {
    const clean = raw.replace(/\/+$/, '');
    return clean.endsWith('/ws') ? clean : clean + '/ws';
  }
}

function displayServerFromWS(wsUrl) {
  try {
    const u = new URL(wsUrl);
    return u.host;
  } catch (_) {
    return String(wsUrl || '');
  }
}

// 校验 URL 参数 ?relay= 只能指向同源或 web_config.json 已登记的受信任中继，防止钓鱼链接劫持默认路由。
function isAllowedQueryRelay(rawRelay, cfg) {
  if (!rawRelay) return false;
  let u;
  try {
    u = new URL(normalizeWSUrl(rawRelay));
  } catch (_) {
    return false;
  }
  if (!u.host || u.username || u.password) return false;
  if (self.location.protocol === 'https:' && u.protocol !== 'wss:') {
    return false;
  }
  const targetHost = u.host.toLowerCase();
  if (targetHost === String(self.location.host || '').toLowerCase()) {
    return true;
  }
  const allowedHosts = new Set();
  if (cfg && typeof cfg === 'object') {
    if (cfg.defaultRelay) {
      try { allowedHosts.add(new URL(normalizeWSUrl(cfg.defaultRelay)).host.toLowerCase()); } catch (_) {}
    }
    if (cfg.nodes && typeof cfg.nodes === 'object') {
      for (const v of Object.values(cfg.nodes)) {
        if (v) {
          try { allowedHosts.add(new URL(normalizeWSUrl(v)).host.toLowerCase()); } catch (_) {}
        }
      }
    }
  }
  return allowedHosts.has(targetHost);
}

function isIPLiteralHost(hostport) {
  const s = String(hostport || '').trim();
  if (s.startsWith('[')) return true;
  const parts = s.split(':');
  if (parts.length > 2) return true; // bare IPv6
  return /^\d{1,3}(\.\d{1,3}){3}$/.test(parts[0]);
}

function decodeBase64JSON(b64) {
  let norm = String(b64 || '').replace(/-/g, '+').replace(/_/g, '/');
  while (norm.length % 4 !== 0) norm += '=';
  const bin = atob(norm);
  const bytes = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
  return JSON.parse(new TextDecoder().decode(bytes));
}

// 从 directoryUrl 解析签名节点列表中的前缀 → 地址映射（优先选择域名地址以兼容浏览器 WSS 证书校验）。
async function fetchDirectoryNodes(dirUrl) {
  if (!dirUrl) return null;
  const now = Date.now();
  if (cachedDirNodes && cachedDirUrl === dirUrl && now - cachedDirAt < 60_000) {
    return cachedDirNodes;
  }
  try {
    const resp = await fetch(dirUrl, { cache: 'no-cache' });
    if (!resp.ok) return cachedDirUrl === dirUrl ? cachedDirNodes : null;
    const env = await resp.json();
    const list = env && env.payload ? decodeBase64JSON(env.payload) : env;
    const entries = (list && list.nodes) || [];
    const defaultPrefix = String((list && (list.default_prefix || list.default_node)) || '').toUpperCase();
    const map = new Map();
    for (const item of entries) {
      const status = String(item.status || 'active').toLowerCase();
      if (status === 'disabled') continue;
      let cert = item.cert;
      if (cert && cert.payload) {
        try { cert = decodeBase64JSON(cert.payload); } catch (_) { continue; }
      }
      const prefix = String((cert && cert.prefix) || item.prefix || '').toUpperCase();
      const tcpList = (cert && cert.tcp) || item.tcp || [];
      if (!prefix || !Array.isArray(tcpList) || tcpList.length === 0) continue;
      const domainAddr = tcpList.find((a) => !isIPLiteralHost(a)) || tcpList[0];
      map.set(prefix, {
        addr: domainAddr,
        isDefault: prefix === defaultPrefix,
        status,
      });
    }
    if (map.size > 0) {
      cachedDirUrl = dirUrl;
      cachedDirNodes = map;
      cachedDirAt = now;
    }
  } catch (_) {
    // 忽略目录拉取失败，由调用方回退到 defaultRelay 或同源
  }
  return cachedDirUrl === dirUrl ? cachedDirNodes : null;
}

async function resolveTargetWS(code, explicitServer) {
  if (explicitServer) {
    return normalizeWSUrl(explicitServer);
  }
  const cfg = await loadWebConfig();
  if (pageQueryRelay) {
    if (isAllowedQueryRelay(pageQueryRelay, cfg)) {
      return normalizeWSUrl(pageQueryRelay);
    }
    if (!warnedRejectedQueryRelay) {
      warnedRejectedQueryRelay = true;
      emitLog('help', '已忽略未登记的 ?relay= 参数（如需自定义中继，请在「中继地址」输入框手动填写）', 'warn');
    }
  }
  if (cfg && typeof cfg === 'object') {
    const prefix = String(code || '').replace(/[\s-]+/g, '').slice(0, 1).toUpperCase();
    if (prefix && cfg.nodes && typeof cfg.nodes === 'object') {
      const mapped = cfg.nodes[prefix] || cfg.nodes[prefix.toLowerCase()];
      if (mapped) {
        return normalizeWSUrl(mapped);
      }
    }
    if (cfg.directoryUrl) {
      const dirMap = await fetchDirectoryNodes(cfg.directoryUrl);
      if (dirMap) {
        if (prefix && dirMap.has(prefix)) {
          return normalizeWSUrl(dirMap.get(prefix).addr);
        }
        for (const info of dirMap.values()) {
          if (info.isDefault) {
            return normalizeWSUrl(info.addr);
          }
        }
      }
    }
    if (cfg.defaultRelay) {
      return normalizeWSUrl(cfg.defaultRelay);
    }
  }
  return normalizeWSUrl('');
}

async function resolveDefaultServerLabel() {
  const cfg = await loadWebConfig();
  if (pageQueryRelay && isAllowedQueryRelay(pageQueryRelay, cfg)) {
    return displayServerFromWS(normalizeWSUrl(pageQueryRelay));
  }
  if (cfg && cfg.defaultRelay) {
    return displayServerFromWS(normalizeWSUrl(cfg.defaultRelay));
  }
  return self.location.host;
}

function closeActiveWS() {
  const abortFn = abortPendingWS;
  abortPendingWS = null;
  if (abortFn) {
    try { abortFn(); } catch (_) {}
  }
  const cws = connectingWS;
  connectingWS = null;
  if (cws) {
    cws.onopen = null;
    cws.onmessage = null;
    cws.onerror = null;
    cws.onclose = null;
    try { cws.close(1000, 'connect_canceled'); } catch (_) {}
  }
  const ws = activeWS;
  activeWS = null;
  if (ws) {
    ws.onopen = null;
    ws.onmessage = null;
    ws.onerror = null;
    ws.onclose = null;
    try { ws.close(1000, 'client_closed'); } catch (_) {}
  }
}

function openWS(wsUrl, timeoutMs, myGen) {
  return new Promise((resolve, reject) => {
    closeActiveWS();
    let settled = false;
    let ws;
    try {
      ws = new WebSocket(wsUrl);
    } catch (err) {
      reject(new Error('无法创建 WebSocket (' + wsUrl + '): ' + err.message));
      return;
    }
    connectingWS = ws;
    const cleanupPending = () => {
      clearTimeout(timer);
      if (connectingWS === ws) connectingWS = null;
      if (abortPendingWS === abortSelf) abortPendingWS = null;
    };
    const abortSelf = () => {
      if (settled) return;
      settled = true;
      cleanupPending();
      ws.onopen = null;
      ws.onmessage = null;
      ws.onerror = null;
      ws.onclose = null;
      try { ws.close(1000, 'connect_canceled'); } catch (_) {}
      reject(new Error('已取消连接'));
    };
    abortPendingWS = abortSelf;

    const timer = setTimeout(() => {
      if (!settled) {
        settled = true;
        cleanupPending();
        try { ws.close(); } catch (_) {}
        reject(new Error('连接中继 WebSocket 超时 (' + wsUrl + ')'));
      }
    }, timeoutMs || 15000);

    ws.onopen = () => {
      if (settled) return;
      settled = true;
      cleanupPending();
      if (myGen !== undefined && myGen !== connectGen) {
        try { ws.close(1000, 'connect_canceled'); } catch (_) {}
        reject(new Error('已取消连接'));
        return;
      }
      activeWS = ws;
      ws.onmessage = (ev) => {
        if (activeWS !== ws) return;
        if (typeof ev.data === 'string') {
          self.ratFeed(ev.data);
        } else if (ev.data instanceof ArrayBuffer) {
          self.ratFeed(new TextDecoder().decode(ev.data));
        } else if (typeof Blob !== 'undefined' && ev.data instanceof Blob) {
          ev.data.text().then((txt) => {
            if (activeWS === ws) self.ratFeed(txt);
          }).catch(() => {});
        }
      };
      ws.onclose = (ev) => {
        if (activeWS !== ws) return;
        activeWS = null;
        const reason = ev.reason || ('WebSocket 已关闭 (code=' + ev.code + ')');
        emitLog('help', '中继连接已断开: ' + reason, 'warn');
        self.ratWsClosed(reason);
      };
      ws.onerror = () => {
        // onclose 会紧随触发并通知 WASM
      };
      resolve(ws);
    };

    ws.onerror = () => {
      if (!settled) {
        settled = true;
        cleanupPending();
        reject(new Error('无法连接中继 WebSocket (' + wsUrl + ')，请确认中继开启了 --web / --web-listen、证书受浏览器信任，跨域访问时已配 --web-origins'));
      }
    };
    ws.onclose = (ev) => {
      if (!settled) {
        settled = true;
        cleanupPending();
        reject(new Error('中继 WebSocket 握手失败 (code=' + ev.code + ')'));
      }
    };
  });
}

self.onmessage = async (ev) => {
  const msg = ev.data || {};
  const id = msg.id;

  try {
    if (msg.type === 'preload') {
      if (msg.queryRelay) {
        pageQueryRelay = String(msg.queryRelay).trim();
        warnedRejectedQueryRelay = false;
      }
      void loadWebConfig();
      await ensureWasmReady();
      self.postMessage({ type: 'rpc-res', id, data: { ok: true } });
      return;
    }

    await ensureWasmReady();

    switch (msg.type) {
      case 'connect-cancel': {
        if (msg.targetId && String(msg.targetId) !== activeConnectId) {
          return;
        }
        connectGen++;
        activeConnectId = '';
        closeActiveWS();
        emitLog('help', '已取消连接', 'warn');
        try { self.ratDisconnect(() => {}); } catch (_) {}
        return;
      }

      case 'connect': {
        const myGen = ++connectGen;
        activeConnectId = String(id || '');
        // 先同步清理旧 WASM 会话与旧 WS，避免新连接在 openWS 阶段失败/取消时遗留僵尸会话。
        closeActiveWS();
        try { self.ratDisconnect(() => {}); } catch (_) {}
        const rawReq = msg.body || {};
        const split = splitCodeServer(rawReq.code, rawReq.server);
        const wsUrl = await resolveTargetWS(split.code, split.server);
        if (myGen !== connectGen) {
          self.postMessage({ type: 'rpc-res', id, status: 200, data: { ok: false, code: 'canceled', reason: '已取消' } });
          return;
        }
        const serverLabel = displayServerFromWS(wsUrl);
        emitLog('help', '正在连接中继 ' + wsUrl + ' …', 'info');
        let ws;
        try {
          ws = await openWS(wsUrl, 15000, myGen);
        } catch (err) {
          if (myGen !== connectGen) {
            self.postMessage({ type: 'rpc-res', id, status: 200, data: { ok: false, code: 'canceled', reason: '已取消' } });
            return;
          }
          emitLog('help', String(err.message || err), 'error');
          self.postMessage({
            type: 'rpc-res',
            id,
            status: 400,
            data: {
              ok: false,
              code: 'unreachable',
              reason: '无法连接中继 WebSocket',
              error: String(err.message || err),
              server: serverLabel,
            },
          });
          return;
        }
        emitLog('help', '中继 WebSocket 已连通，正在进行端到端加密握手…', 'info');
        const effectiveReq = Object.assign({}, rawReq, {
          code: split.code,
          server: serverLabel,
        });
        const sendFn = (text) => {
          if (!ws || ws.readyState !== WebSocket.OPEN) {
            return 'websocket not open';
          }
          try {
            ws.send(text);
            return '';
          } catch (e) {
            return String(e);
          }
        };
        const closeFn = () => {
          if (activeWS === ws) {
            closeActiveWS();
          } else {
            try { ws.close(); } catch (_) {}
          }
        };
        const onEvent = (event, data) => {
          if (myGen !== connectGen) return;
          self.postMessage({ type: 'sse', event, data });
        };
        self.ratConnect(JSON.stringify(effectiveReq), sendFn, closeFn, onEvent, (resStr) => {
          if (myGen !== connectGen) {
            closeFn();
            self.postMessage({ type: 'rpc-res', id, status: 200, data: { ok: false, code: 'canceled', reason: '已取消' } });
            return;
          }
          let data;
          try { data = JSON.parse(resStr); } catch (_) { data = { ok: false, error: resStr }; }
          if (!data.ok) {
            emitLog('help', '连接失败: ' + (data.reason || data.error || '未知错误'), 'error');
            closeFn();
          } else {
            const info = data.result || {};
            emitLog(
              'help',
              '会话已建立：对端 ' + (info.peer_host || '未知主机') +
                ' (' + (info.peer_version || '未知版本') + ')，工具协议 v' + (info.proto_version || '?') +
                '，通道 WSS 中继',
              'info'
            );
          }
          self.postMessage({ type: 'rpc-res', id, status: data.ok ? 200 : 400, data });
        });
        return;
      }

      case 'disconnect': {
        connectGen++;
        activeConnectId = '';
        closeActiveWS();
        emitLog('help', '主动断开当前会话', 'info');
        self.ratDisconnect((resStr) => {
          let data;
          try { data = JSON.parse(resStr); } catch (_) { data = { ok: true }; }
          self.postMessage({ type: 'rpc-res', id, status: 200, data });
        });
        return;
      }

      case 'status': {
        const defSrv = await resolveDefaultServerLabel();
        self.ratStatus(!!msg.probe, (resStr) => {
          let data;
          try { data = JSON.parse(resStr); } catch (_) { data = { ok: false, connected: false }; }
          if (!data.default_server) data.default_server = defSrv;
          self.postMessage({ type: 'rpc-res', id, status: 200, data });
        });
        return;
      }

      case 'call':
      case 'call-raw': {
        const body = msg.body || {};
        self.ratCall(String(id), String(body.tool || ''), JSON.stringify(body.args || {}), (resStr) => {
          let data;
          try { data = JSON.parse(resStr); } catch (_) { data = { ok: false, error: resStr }; }
          self.postMessage({ type: 'rpc-res', id, status: data.ok ? 200 : 502, data });
        }, msg.type === 'call-raw');
        return;
      }

      case 'desktop-input': {
        self.ratDesktopInput(JSON.stringify(msg.body || {}), (resStr) => {
          let data;
          try { data = JSON.parse(resStr); } catch (_) { data = { ok: false, error: resStr }; }
          self.postMessage({ type: 'rpc-res', id, status: data.ok ? 200 : 502, data });
        });
        return;
      }

      case 'stream-start': {
        const streamID = String(msg.streamId);
        const kind = String(msg.kind);
        if (kind === 'desktop') {
          emitLog('desktop', '启动远程桌面流（WSS 可靠流）', 'info');
        } else if (kind === 'pty') {
          emitLog('pty', '打开远端交互终端（PTY）', 'info');
        }
        self.ratStartStream(
          streamID,
          kind,
          JSON.stringify(msg.body || {}),
          (u8) => {
            const copy = new Uint8Array(u8.byteLength);
            copy.set(u8);
            self.postMessage(
              { type: 'stream-chunk', streamId: streamID, buf: copy.buffer },
              [copy.buffer]
            );
          },
          (status, errMsg) => {
            if (kind === 'desktop' && errMsg) {
              emitLog('desktop', '远程桌面流结束/失败: ' + errMsg, Number(status) >= 500 ? 'error' : 'warn');
            }
            self.postMessage({
              type: 'stream-end',
              streamId: streamID,
              status: Number(status) || 200,
              error: String(errMsg || ''),
            });
          }
        );
        return;
      }

      case 'stream-cancel': {
        self.ratCancelStream(String(msg.streamId));
        return;
      }

      case 'pty-write': {
        const b = msg.body || {};
        self.ratPtyWrite(String(b.id || ''), String(b.data || ''), (resStr) => {
          let data;
          try { data = JSON.parse(resStr); } catch (_) { data = { ok: false, error: resStr }; }
          self.postMessage({ type: 'rpc-res', id, status: data.ok ? 200 : 502, data });
        });
        return;
      }

      case 'pty-resize': {
        const b = msg.body || {};
        self.ratPtyResize(String(b.id || ''), Number(b.cols) || 80, Number(b.rows) || 24, (resStr) => {
          let data;
          try { data = JSON.parse(resStr); } catch (_) { data = { ok: false, error: resStr }; }
          self.postMessage({ type: 'rpc-res', id, status: data.ok ? 200 : 502, data });
        });
        return;
      }

      case 'pty-close': {
        const b = msg.body || {};
        self.ratPtyClose(String(b.id || ''), (resStr) => {
          let data;
          try { data = JSON.parse(resStr); } catch (_) { data = { ok: true }; }
          self.postMessage({ type: 'rpc-res', id, status: 200, data });
        });
        return;
      }

      default:
        self.postMessage({ type: 'rpc-res', id, status: 404, data: { ok: false, error: 'unknown worker command: ' + msg.type } });
    }
  } catch (err) {
    if (msg.type === 'stream-start') {
      self.postMessage({
        type: 'stream-end',
        streamId: String(msg.streamId),
        status: 500,
        error: String(err && err.message ? err.message : err),
      });
    } else if (id !== undefined) {
      self.postMessage({
        type: 'rpc-res',
        id,
        status: 500,
        data: { ok: false, error: String(err && err.message ? err.message : err) },
      });
    }
  }
};
