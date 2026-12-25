/*
 * Remote Assist 应急 Web 前端适配器（web_shim.js）：
 * 仅在 Relay 托管的纯浏览器应急入口注入到现有 WebUI <head> 顶部。
 * 通过拦截同源 /api/* 的 fetch 与 /api/events 的 EventSource，透明把所有请求路由到
 * Web Worker 内运行的 Go WASM（internal/proto + internal/mcp.Bridge），从而零侵入复用
 * 全部现有界面（WebCodecs 远程桌面、RATC 独立光标、文件浏览器、进程管理、xterm.js 真终端）。
 */
(function () {
  'use strict';
  if (window.__RAT_WEB_WASM_SHIM__) return;
  window.__RAT_WEB_WASM_SHIM__ = true;

  const nativeFetch = window.fetch.bind(window);
  const NativeEventSource = window.EventSource;
  const i18nT = (zh, en) => (window.RatI18n ? window.RatI18n.t(zh, en) : zh);
  const i18nTr = (s) => (window.RatI18n ? window.RatI18n.tr(s) : String(s || ''));

  let worker = null;
  let seq = 1;
  let logSeq = 0;
  let browserHostPromise = null;
  let cachedBrowserHost = '';
  let activeSessionRelay = '';
  let activeSessionStartMs = 0;
  const MAX_LOGS = 500;
  const MAX_DOWNLOAD_BYTES = 64 * 1024 * 1024;
  const logEntries = [];
  const pendingRpc = new Map();
  const activeStreams = new Map();
  const sseTargets = new Set();

  function getVisitorId() {
    try {
      let id = localStorage.getItem('rat_web_vid');
      if (!id) {
        const arr = new Uint8Array(12);
        crypto.getRandomValues(arr);
        id = 'v_' + Array.from(arr, (b) => b.toString(16).padStart(2, '0')).join('');
        localStorage.setItem('rat_web_vid', id);
      }
      return id;
    } catch (_) {
      return '';
    }
  }

  function guessPeerOS(peerHost) {
    const s = String(peerHost || '').toLowerCase();
    if (!s) return '';
    if (/\bwindows\b/.test(s)) return 'windows';
    if (/\bdarwin\b|\bmacos\b/.test(s)) return 'macos';
    if (/\blinux\b|\buos\b|\bkylin\b|\bubuntu\b|\bdebian\b|\bcentos\b|\balpine\b/.test(s)) return 'linux';
    return 'other';
  }

  function sendStatsEvent(payload, preferBeacon) {
    try {
      const body = Object.assign({ visitor_id: getVisitorId() }, payload || {});
      delete body.code; // 绝不上报协助码
      const json = JSON.stringify(body);
      if (preferBeacon && navigator && typeof navigator.sendBeacon === 'function') {
        const blob = new Blob([json], { type: 'application/json' });
        if (navigator.sendBeacon('/_stats/event', blob)) {
          return;
        }
      }
      nativeFetch('/_stats/event', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: json,
        keepalive: true,
        credentials: 'omit',
      }).catch(() => {});
    } catch (_) {}
  }

  function reportSessionEnded(preferBeacon) {
    if (!activeSessionStartMs) return;
    const dur = Math.max(0, Math.round((Date.now() - activeSessionStartMs) / 1000));
    const relay = activeSessionRelay;
    activeSessionStartMs = 0;
    activeSessionRelay = '';
    const host = cachedBrowserHost || detectBrowserHostSync();
    sendStatsEvent({ event: 'disconnect', relay, client_host: host, duration_s: dur }, !!preferBeacon);
  }

  function parseBrowserTag(ua, brands) {
    const s = String(ua || '');
    const mEdg = s.match(/Edg(?:A|iOS)?\/(\d+)/);
    if (mEdg) return 'Edge' + mEdg[1];
    const mOpr = s.match(/OPR\/(\d+)/);
    if (mOpr) return 'Opera' + mOpr[1];
    const mFfx = s.match(/Firefox\/(\d+)/);
    if (mFfx) return 'Firefox' + mFfx[1];
    const mChr = s.match(/(?:Chrome|CriOS)\/(\d+)/);
    if (mChr) return 'Chrome' + mChr[1];
    const mSaf = s.match(/Version\/(\d+).*Safari\//);
    if (mSaf) return 'Safari' + mSaf[1];
    if (Array.isArray(brands)) {
      for (const b of brands) {
        const name = String((b && b.brand) || '');
        if (/Edge/i.test(name)) return 'Edge' + (b.version || '');
        if (/Chrome/i.test(name) && !/Not/i.test(name)) return 'Chrome' + (b.version || '');
      }
    }
    return 'Browser';
  }

  function detectOSAndArchFromUA(ua) {
    const s = String(ua || '');
    let osName = '';
    if (/Windows NT 10\.0/i.test(s)) osName = 'Windows 10';
    else if (/Windows NT 6\.3/i.test(s)) osName = 'Windows 8.1';
    else if (/Windows NT 6\.1/i.test(s)) osName = 'Windows 7';
    else if (/Windows/i.test(s)) osName = 'Windows';
    else if (/iPhone|iPad|iPod/i.test(s)) osName = 'iOS';
    else if (/Android/i.test(s)) osName = 'Android';
    else if (/Mac OS X|Macintosh/i.test(s)) osName = 'macOS';
    else if (/CrOS/i.test(s)) osName = 'ChromeOS';
    else if (/Linux/i.test(s)) osName = 'Linux';

    let arch = '';
    if (/aarch64|arm64/i.test(s)) arch = 'arm64';
    else if (/Win64|WOW64|x86_64|x64|amd64/i.test(s)) arch = 'amd64';
    else if (/i[36]86|x86/i.test(s)) arch = '386';
    return { osName, arch };
  }

  function detectBrowserHostSync() {
    try {
      const ua = (navigator && navigator.userAgent) || '';
      const uad = navigator && navigator.userAgentData;
      const browser = parseBrowserTag(ua, uad && uad.brands);
      const { osName, arch } = detectOSAndArchFromUA(ua);
      const parts = ['web@' + browser];
      if (osName) parts.push(osName);
      if (arch) parts.push(arch);
      return parts.join(' ');
    } catch (_) {
      return 'web-browser';
    }
  }

  function collectBrowserHostInfo() {
    if (browserHostPromise) return browserHostPromise;
    cachedBrowserHost = detectBrowserHostSync();
    browserHostPromise = (async () => {
      try {
        const ua = (navigator && navigator.userAgent) || '';
        const uad = navigator && navigator.userAgentData;
        const browser = parseBrowserTag(ua, uad && uad.brands);
        let { osName, arch } = detectOSAndArchFromUA(ua);

        if (uad && typeof uad.getHighEntropyValues === 'function') {
          try {
            const hi = await uad.getHighEntropyValues(['platform', 'platformVersion', 'architecture', 'bitness']);
            const plat = String((hi && hi.platform) || (uad && uad.platform) || '').trim();
            const pv = String((hi && hi.platformVersion) || '').trim();
            const pvMajor = parseInt(pv.split('.')[0], 10);
            if (/^Windows$/i.test(plat)) {
              if (!isNaN(pvMajor) && pvMajor >= 13) osName = 'Windows 11';
              else if (!isNaN(pvMajor) && pvMajor >= 1) osName = 'Windows 10';
              else osName = 'Windows';
            } else if (plat) {
              osName = plat;
            }
            const a = String((hi && hi.architecture) || '').toLowerCase();
            const bits = String((hi && hi.bitness) || '');
            if (a === 'x86') arch = bits === '64' ? 'amd64' : (bits === '32' ? '386' : arch);
            else if (a === 'arm') arch = bits === '64' ? 'arm64' : (bits === '32' ? 'arm' : arch);
          } catch (_) {}
        }

        const parts = ['web@' + browser];
        if (osName) parts.push(osName);
        if (arch) parts.push(arch);
        cachedBrowserHost = parts.join(' ');
        return cachedBrowserHost;
      } catch (_) {
        cachedBrowserHost = 'web-browser';
        return cachedBrowserHost;
      }
    })();
    return browserHostPromise;
  }

  function formatLogTime() {
    const d = new Date();
    const pad = (n) => (n < 10 ? '0' + n : String(n));
    return pad(d.getHours()) + ':' + pad(d.getMinutes()) + ':' + pad(d.getSeconds());
  }

  function classifyLogLevel(text, explicitLevel) {
    if (explicitLevel) return explicitLevel;
    const s = String(text || '');
    const low = s.toLowerCase();
    if (low.includes('error') || low.includes('failed') || low.includes('fatal') || s.includes('失败') || s.includes('错误')) {
      return 'error';
    }
    if (low.includes('warn') || s.includes('警告') || s.includes('超时') || s.includes('降级') || s.includes('断开')) {
      return 'warn';
    }
    return 'info';
  }

  function dispatchSSE(eventName, data) {
    const evt = new MessageEvent(eventName, { data: data || '' });
    for (const t of sseTargets) {
      try {
        t.dispatchEvent(evt);
        if (eventName === 'message' && typeof t.onmessage === 'function') {
          t.onmessage(evt);
        }
      } catch (_) {}
    }
  }

  function pushLog(source, text, level) {
    const clean = String(text || '').replace(/\r/g, '').trim();
    if (!clean) return;
    const entry = {
      seq: ++logSeq,
      time: formatLogTime(),
      source: source || 'webui',
      level: classifyLogLevel(clean, level),
      text: clean,
    };
    logEntries.push(entry);
    if (logEntries.length > MAX_LOGS) {
      logEntries.splice(0, logEntries.length - MAX_LOGS);
    }
    dispatchSSE('log', JSON.stringify(entry));
  }

  function showWebToast(msg) {
    try {
      let el = document.getElementById('rat-web-toast');
      if (!el) {
        el = document.createElement('div');
        el.id = 'rat-web-toast';
        el.style.cssText = 'position:fixed;bottom:20px;left:50%;transform:translateX(-50%);z-index:9999;max-width:90vw;padding:8px 14px;border-radius:8px;background:rgba(24,28,36,0.95);color:#f5f7fa;border:1px solid rgba(255,95,86,0.5);font-size:13px;box-shadow:0 6px 20px rgba(0,0,0,0.4);pointer-events:none;transition:opacity 0.2s';
        document.body.appendChild(el);
      }
      el.textContent = i18nTr(String(msg || ''));
      el.style.opacity = '1';
      clearTimeout(el.__hideTimer);
      el.__hideTimer = setTimeout(() => { el.style.opacity = '0'; }, 4000);
    } catch (_) {}
  }

  function resetWorkerOnCrash(reason) {
    const dead = worker;
    worker = null;
    if (dead) {
      try { dead.terminate(); } catch (_) {}
    }
    const errText = String(reason || 'WASM Worker 异常退出');
    for (const [id, p] of pendingRpc) {
      pendingRpc.delete(id);
      try { p.fail(errText); } catch (_) {}
    }
    for (const [id, st] of activeStreams) {
      activeStreams.delete(id);
      try { st.finish(500, errText); } catch (_) {}
    }
    reportSessionEnded();
    dispatchSSE('lost', JSON.stringify({
      reason: 'worker_crash',
      text: '浏览器协议核心异常重启',
      hint: '请重新点击连接以恢复会话',
    }));
    dispatchSSE('disconnected', '1');
  }

  function getWorker() {
    if (worker) return worker;
    worker = new Worker('/assets/web/web_worker.js');
    const curWorker = worker;
    curWorker.onmessage = (ev) => {
      if (worker !== curWorker) return;
      const m = ev.data || {};
      if (m.type === 'rpc-res') {
        const p = pendingRpc.get(m.id);
        if (p) {
          pendingRpc.delete(m.id);
          p.resolve(m);
        }
        return;
      }
      if (m.type === 'sse') {
        if (m.event === 'lost' || m.event === 'disconnected') {
          reportSessionEnded();
        }
        dispatchSSE(m.event, m.data || '');
        return;
      }
      if (m.type === 'stream-chunk') {
        const st = activeStreams.get(m.streamId);
        if (st) {
          st.pushChunk(new Uint8Array(m.buf));
        }
        return;
      }
      if (m.type === 'stream-end') {
        const st = activeStreams.get(m.streamId);
        if (st) {
          activeStreams.delete(m.streamId);
          st.finish(m.status, m.error);
        }
        return;
      }
      if (m.type === 'log') {
        pushLog(m.source || 'wasm', m.text, m.level);
        return;
      }
      if (m.type === 'worker-error') {
        pushLog('wasm', 'Worker 运行异常: ' + m.error, 'error');
        console.error('[remote-assist web wasm]', m.error);
        resetWorkerOnCrash(m.error);
      }
    };
    curWorker.onerror = (err) => {
      if (worker !== curWorker) return;
      const msg = err && err.message ? err.message : String(err);
      pushLog('wasm', 'Worker 错误: ' + msg, 'error');
      console.error('[remote-assist web worker error]', err);
      resetWorkerOnCrash(msg);
    };
    pushLog('webui', '纯浏览器 WASM 应急模式已启动，正在加载协议核心…', 'info');
    let queryRelay = '';
    try { queryRelay = new URLSearchParams(window.location.search).get('relay') || ''; } catch (_) {}
    curWorker.postMessage({ type: 'preload', id: 'preload-' + (seq++), queryRelay });
    return curWorker;
  }

  function workerRpc(type, payload, signal) {
    return new Promise((resolve, reject) => {
      if (signal && signal.aborted) {
        reject(new DOMException('Aborted', 'AbortError'));
        return;
      }
      const id = 'rpc-' + (seq++);
      const w = getWorker();
      const onAbort = () => {
        pendingRpc.delete(id);
        if (worker === w) {
          if (type === 'call' || type === 'call-raw') {
            w.postMessage({ type: 'stream-cancel', streamId: id });
          } else if (type === 'connect') {
            w.postMessage({ type: 'connect-cancel', targetId: id });
          }
        }
        reject(new DOMException('Aborted', 'AbortError'));
      };
      if (signal) signal.addEventListener('abort', onAbort, { once: true });
      pendingRpc.set(id, {
        resolve: (res) => {
          if (signal) signal.removeEventListener('abort', onAbort);
          resolve(res);
        },
        fail: (errMsg) => {
          if (signal) signal.removeEventListener('abort', onAbort);
          resolve({ status: 500, data: { ok: false, error: errMsg } });
        },
      });
      w.postMessage(Object.assign({ type, id }, payload || {}));
    });
  }

  function jsonResponse(data, status) {
    return new Response(JSON.stringify(data), {
      status: status || 200,
      headers: { 'Content-Type': 'application/json; charset=utf-8' },
    });
  }

  function startWorkerStream(kind, body, contentType, signal) {
    return new Promise((resolve, reject) => {
      if (signal && signal.aborted) {
        reject(new DOMException('Aborted', 'AbortError'));
        return;
      }
      const streamId = 'st-' + (seq++);
      const w = getWorker();
      let controller = null;
      let resolved = false;
      let closed = false;
      const queued = [];

      const onAbort = () => {
        if (!closed) {
          closed = true;
          activeStreams.delete(streamId);
          if (worker === w) {
            w.postMessage({ type: 'stream-cancel', streamId });
          }
          if (resolved) {
            try { if (controller) controller.error(new DOMException('Aborted', 'AbortError')); } catch (_) {}
          } else {
            try { if (controller) controller.close(); } catch (_) {}
          }
        }
        if (!resolved) {
          resolved = true;
          reject(new DOMException('Aborted', 'AbortError'));
        }
      };

      const readable = new ReadableStream({
        start(ctrl) {
          controller = ctrl;
          while (queued.length > 0) {
            controller.enqueue(queued.shift());
          }
        },
        cancel() {
          if (signal) signal.removeEventListener('abort', onAbort);
          if (!closed) {
            closed = true;
            activeStreams.delete(streamId);
            if (worker === w) {
              w.postMessage({ type: 'stream-cancel', streamId });
            }
          }
        },
      });

      const resolveStream = () => {
        if (resolved) return;
        resolved = true;
        resolve(new Response(readable, {
          status: 200,
          headers: {
            'Content-Type': contentType,
            'Cache-Control': 'no-store',
          },
        }));
      };

      // exec / pty 流立即返回 200 Response；desktop 流等首帧或结束，以便 501 能触发前端回落 screen_capture
      if (kind !== 'desktop') {
        resolveStream();
      }

      if (signal) signal.addEventListener('abort', onAbort, { once: true });

      activeStreams.set(streamId, {
        pushChunk(u8) {
          if (closed) return;
          if (!resolved) resolveStream();
          if (controller) {
            try { controller.enqueue(u8); } catch (_) {}
          } else {
            queued.push(u8);
          }
        },
        finish(status, errMsg) {
          if (signal) signal.removeEventListener('abort', onAbort);
          if (!resolved) {
            if (status && status !== 200) {
              resolved = true;
              resolve(jsonResponse({
                ok: false,
                fallback: status === 501,
                error: errMsg || ('stream failed: ' + status),
              }, status));
              return;
            }
            resolveStream();
          }
          if (!closed) {
            closed = true;
            if (status && status !== 200) {
              try { if (controller) controller.error(new Error(errMsg || ('stream failed: ' + status))); } catch (_) {}
            } else {
              try { if (controller) controller.close(); } catch (_) {}
            }
          }
        },
      });

      w.postMessage({ type: 'stream-start', streamId, kind, body });
    });
  }

  // 通过 read_file 分块拉取远端文件并拼装为 Blob Response（用于图片预览与文件下载）
  async function fetchRemoteFileBlob(remotePath, signal, asDownload) {
    const CHUNK = 512 * 1024;
    const parts = [];
    let offset = 0;
    for (;;) {
      // 走 call-raw 跳过 humanizeReadFile，确保新旧版本 share 都能拿到二进制原始字节
      const r = await workerRpc('call-raw', {
        body: { tool: 'read_file', args: { path: remotePath, offset, length: CHUNK } },
      }, signal);
      const d = r && r.data;
      if (!d || !d.ok) {
        return new Response(i18nTr((d && d.error) || '读取远端文件失败'), { status: 502 });
      }
      const res = d.result || {};
      const b64 = res.bytes || res.bytes_b64 || res.content || res.data || '';
      if (b64) {
        let bin;
        try {
          bin = atob(b64);
        } catch (_) {
          return new Response(i18nTr('远端文件数据解码失败'), { status: 502 });
        }
        const bytes = new Uint8Array(bin.length);
        for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
        offset += bytes.length;
        if (offset > MAX_DOWNLOAD_BYTES) {
          return new Response(i18nTr('文件超过纯浏览器下载上限（64 MiB），请使用本地客户端下载'), { status: 413 });
        }
        parts.push(bytes);
        if (bytes.length === 0) {
          if (res.eof || (typeof res.total_size === 'number' && offset >= res.total_size)) break;
          return new Response(i18nTr('远端文件读取意外中断（返回空分块）'), { status: 502 });
        }
      } else {
        if (res.eof || (typeof res.total_size === 'number' ? offset >= res.total_size : offset === 0)) {
          break;
        }
        return new Response(i18nTr('远端文件读取不完整'), { status: 502 });
      }
      if (res.eof || (typeof res.total_size === 'number' && offset >= res.total_size)) break;
    }
    const blob = new Blob(parts, { type: guessContentType(remotePath, asDownload) });
    const name = (remotePath.split(/[\\/]/).pop() || 'file');
    const headers = {
      'Content-Type': blob.type,
      'X-Content-Type-Options': 'nosniff',
    };
    if (asDownload) {
      headers['Content-Disposition'] = "attachment; filename*=UTF-8''" + encodeURIComponent(name);
    }
    return new Response(blob, { status: 200, headers });
  }

  function guessContentType(p, asDownload) {
    if (asDownload) return 'application/octet-stream';
    const low = String(p || '').toLowerCase();
    if (low.endsWith('.png')) return 'image/png';
    if (low.endsWith('.jpg') || low.endsWith('.jpeg')) return 'image/jpeg';
    if (low.endsWith('.gif')) return 'image/gif';
    if (low.endsWith('.webp')) return 'image/webp';
    if (low.endsWith('.bmp')) return 'image/bmp';
    return 'application/octet-stream';
  }

  // 1. 拦截 EventSource('/api/events...')，由 Worker 事件驱动
  function ShimEventSource(url, init) {
    const u = String(url || '');
    let isShimEvents = false;
    try {
      const parsed = new URL(u, window.location.origin);
      isShimEvents = parsed.origin === window.location.origin && parsed.pathname === '/api/events';
    } catch (_) {}
    if (isShimEvents) {
      const target = new EventTarget();
      target.readyState = 1;
      target.url = u;
      target.onopen = null;
      target.onmessage = null;
      target.onerror = null;
      target.close = () => {
        target.readyState = 2;
        sseTargets.delete(target);
      };
      sseTargets.add(target);
      getWorker();
      queueMicrotask(() => {
        if (target.readyState !== 1) return;
        const openEvt = new Event('open');
        try { target.dispatchEvent(openEvt); } catch (_) {}
        if (typeof target.onopen === 'function') {
          try { target.onopen(openEvt); } catch (_) {}
        }
      });
      return target;
    }
    return new NativeEventSource(url, init);
  }
  ShimEventSource.CONNECTING = 0;
  ShimEventSource.OPEN = 1;
  ShimEventSource.CLOSED = 2;
  window.EventSource = ShimEventSource;

  // 2. 拦截同源 /api/* 的 fetch 请求，映射到 WASM Worker
  window.fetch = async function (input, init) {
    const isReq = typeof Request !== 'undefined' && input instanceof Request;
    const rawUrl = typeof input === 'string'
      ? input
      : (input instanceof URL ? input.href : (input && input.url) || '');
    let parsed;
    try {
      parsed = new URL(rawUrl, window.location.origin);
    } catch (_) {
      return nativeFetch(input, init);
    }
    if (parsed.origin !== window.location.origin || !parsed.pathname.startsWith('/api/')) {
      return nativeFetch(input, init);
    }

    const pathname = parsed.pathname;
    const signal = (init && init.signal) || (isReq ? input.signal : undefined);
    const method = ((init && init.method) || (isReq ? input.method : 'GET') || 'GET').toUpperCase();
    let body = {};
    if (init && typeof init.body === 'string' && init.body.trim()) {
      try { body = JSON.parse(init.body); } catch (_) { body = {}; }
    } else if ((!init || init.body === undefined) && isReq && method !== 'GET' && method !== 'HEAD') {
      try {
        const txt = await input.clone().text();
        if (txt && txt.trim()) body = JSON.parse(txt);
      } catch (_) { body = {}; }
    }

    switch (pathname) {
      case '/api/connect': {
        reportSessionEnded();
        const hostInfo = body.host || (await collectBrowserHostInfo());
        if (!body.host) {
          body = Object.assign({}, body, { host: hostInfo });
        }
        const res = await workerRpc('connect', { body }, signal);
        const d = res && res.data;
        if (d && d.ok) {
          const info = d.result || {};
          activeSessionRelay = info.server || '';
          activeSessionStartMs = Date.now();
          sendStatsEvent({
            event: 'connect_ok',
            relay: activeSessionRelay,
            client_host: hostInfo,
            peer_os: guessPeerOS(info.peer_host),
          });
        } else if (d && d.code !== 'canceled') {
          sendStatsEvent({
            event: 'connect_fail',
            relay: d.server || '',
            client_host: hostInfo,
            err_code: d.code || 'other',
          });
        }
        return jsonResponse(res.data, res.status);
      }
      case '/api/disconnect': {
        reportSessionEnded();
        const res = await workerRpc('disconnect', {}, signal);
        return jsonResponse(res.data, res.status);
      }
      case '/api/status': {
        const probe = parsed.searchParams.get('probe') !== '0';
        const res = await workerRpc('status', { probe }, signal);
        return jsonResponse(res.data, res.status);
      }
      case '/api/call': {
        const res = await workerRpc('call', { body }, signal);
        return jsonResponse(res.data, res.status);
      }
      case '/api/desktop/stream': {
        return startWorkerStream('desktop', body, 'application/octet-stream', signal);
      }
      case '/api/desktop/input': {
        const res = await workerRpc('desktop-input', { body }, signal);
        return jsonResponse(res.data, res.status);
      }
      case '/api/exec/stream': {
        return startWorkerStream('exec', body, 'application/x-ndjson; charset=utf-8', signal);
      }
      case '/api/pty/open': {
        return startWorkerStream('pty', body, 'application/x-ndjson; charset=utf-8', signal);
      }
      case '/api/pty/write': {
        const res = await workerRpc('pty-write', { body }, signal);
        return jsonResponse(res.data, res.status);
      }
      case '/api/pty/resize': {
        const res = await workerRpc('pty-resize', { body }, signal);
        return jsonResponse(res.data, res.status);
      }
      case '/api/pty/close': {
        const res = await workerRpc('pty-close', { body }, signal);
        return jsonResponse(res.data, res.status);
      }
      case '/api/preview': {
        const p = parsed.searchParams.get('path') || '';
        const dl = parsed.searchParams.get('download') === '1';
        return fetchRemoteFileBlob(p, signal, dl);
      }
      case '/api/download': {
        const p = parsed.searchParams.get('path') || '';
        return fetchRemoteFileBlob(p, signal, true);
      }
      case '/api/upgrade':
      case '/api/upgrade/auto': {
        return jsonResponse({
          ok: false,
          error: i18nTr('纯浏览器应急模式暂不支持远端热升级，请使用本地客户端（remote-assist-webui）'),
        }, 501);
      }
      case '/api/logs': {
        if (method === 'DELETE') {
          logEntries.length = 0;
          return jsonResponse({ ok: true }, 200);
        }
        return jsonResponse({ ok: true, logs: logEntries.slice() }, 200);
      }
      default:
        return jsonResponse({ ok: false, error: i18nTr('应急 Web 模式不支持接口: ' + pathname) }, 404);
    }
  };

  // 3. 拦截 <a href="/api/download?path=..."> 点击下载，转为 Blob 下载（无需后端 HTTP 代理）
  document.addEventListener('click', (ev) => {
    const a = ev.target && ev.target.closest ? ev.target.closest('a[href]') : null;
    if (!a) return;
    const href = a.getAttribute('href') || '';
    let parsed;
    try { parsed = new URL(href, window.location.origin); } catch (_) { return; }
    if (parsed.origin !== window.location.origin) return;
    const isDownload = parsed.pathname === '/api/download' ||
      (parsed.pathname === '/api/preview' && parsed.searchParams.get('download') === '1');
    if (!isDownload) return;
    ev.preventDefault();
    const p = parsed.searchParams.get('path') || '';
    if (!p) return;
    fetchRemoteFileBlob(p, undefined, true).then(async (resp) => {
      if (!resp.ok) {
        const errMsg = (await resp.text().catch(() => '')) || ('HTTP ' + resp.status);
        pushLog('webui', '文件下载失败: ' + errMsg, 'error');
        showWebToast('下载失败：' + errMsg);
        return;
      }
      const blob = await resp.blob();
      const url = URL.createObjectURL(blob);
      const dl = document.createElement('a');
      dl.href = url;
      dl.download = p.split(/[\\/]/).pop() || 'download';
      document.body.appendChild(dl);
      dl.click();
      dl.remove();
      setTimeout(() => URL.revokeObjectURL(url), 10000);
    }).catch((err) => {
      const errMsg = (err && err.message) || String(err);
      pushLog('webui', '文件下载异常: ' + errMsg, 'error');
      showWebToast('下载失败：' + errMsg);
    });
  }, true);

  // 4. DOM 就绪后做轻量 UI 标识（明确告知当前是纯浏览器 WASM 应急模式）并加载移动端/平板适配
  window.addEventListener('DOMContentLoaded', () => {
    try {
      if (!document.querySelector('link[href="/assets/web/web_mobile.css"]')) {
        const css = document.createElement('link');
        css.rel = 'stylesheet';
        css.href = '/assets/web/web_mobile.css';
        document.head.appendChild(css);
      }
      if (!document.querySelector('script[src="/assets/web/web_mobile.js"]')) {
        const js = document.createElement('script');
        js.src = '/assets/web/web_mobile.js';
        document.body.appendChild(js);
      }
      document.title = i18nT('Remote Assist Web (WASM 应急入口)', 'Remote Assist Web (WASM Client)');
      const hdr = document.querySelector('header');
      const brand = document.querySelector('#brand');
      if (brand && !brand.dataset.wasmTagged) {
        brand.dataset.wasmTagged = '1';
        const tag = document.createElement('span');
        tag.textContent = 'Web·WASM';
        tag.style.cssText = 'margin-left:6px;padding:1px 6px;border-radius:4px;font-size:10.5px;font-weight:600;background:var(--accent-soft);color:var(--accent-hi);border:1px solid var(--accent-line)';
        brand.appendChild(tag);
      }
      if (hdr && !document.querySelector('#webShareLink')) {
        const shareLink = document.createElement('a');
        shareLink.id = 'webShareLink';
        shareLink.setAttribute('data-i18n-skip', '1');
        shareLink.href = '/share';
        shareLink.textContent = i18nT('发起共享', 'Share Screen');
        shareLink.title = i18nT('在浏览器中发起屏幕/文件共享并生成协助码', 'Share your screen or files from the browser and generate an assist code');
        if (brand && brand.parentNode === hdr) {
          brand.insertAdjacentElement('afterend', shareLink);
        } else {
          hdr.appendChild(shareLink);
        }
      }
      // 顶部栏注入中英文切换按钮（紧邻主题按钮；样式由 web_mobile.css 统一控制以兼容移动端），并启用 `/` 自动国际化
      const themeBtn = document.querySelector('#themeBtn');
      if (hdr && !document.querySelector('#langBtn')) {
        const langBtn = document.createElement('button');
        langBtn.type = 'button';
        langBtn.id = 'langBtn';
        langBtn.className = 'sm';
        if (themeBtn && themeBtn.parentNode === hdr) {
          hdr.insertBefore(langBtn, themeBtn);
        } else {
          hdr.appendChild(langBtn);
        }
        if (window.RatI18n) {
          window.RatI18n.bindLangButton(langBtn);
        }
      }
      if (window.RatI18n) {
        window.RatI18n.onChange(() => {
          document.title = i18nT('Remote Assist Web (WASM 应急入口)', 'Remote Assist Web (WASM Client)');
          const sl = document.querySelector('#webShareLink');
          if (sl) {
            sl.textContent = i18nT('发起共享', 'Share Screen');
            sl.title = i18nT('在浏览器中发起屏幕/文件共享并生成协助码', 'Share your screen or files from the browser and generate an assist code');
          }
        });
        window.RatI18n.enableAutoDom();
      }
      // 纯浏览器模式拦截「选择本地文件升级」（其底层走 XHR POST /api/upgrade，无法由 fetch shim 接管）
      const upSel = document.querySelector('#upgrade-select');
      if (upSel) {
        upSel.addEventListener('click', (ev) => {
          ev.preventDefault();
          ev.stopImmediatePropagation();
          const msg = document.querySelector('#upgrade-msg');
          if (msg) msg.textContent = i18nTr('纯浏览器应急模式暂不支持远端热升级，请使用本地客户端（remote-assist-webui）');
          pushLog('webui', '纯浏览器应急模式不支持远端热升级，请使用本地 WebUI', 'warn');
        }, true);
      }
      // 无感上报一次页面访问（不含任何敏感信息，非 CF 环境 404 自动静默忽略）
      collectBrowserHostInfo().then((host) => {
        sendStatsEvent({ event: 'page_view', client_host: host });
      }).catch(() => {});
    } catch (_) {}
  });
  window.addEventListener('pagehide', () => {
    reportSessionEnded(true);
  });
})();
