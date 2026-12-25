/*
 * Remote Assist Web 移动端与平板（Phone / iPad）交互适配：
 *   1. 抽屉式目录树（<=1024px 默认收起、点遮罩/打开文件自动收起、长按触发右键菜单）；
 *   2. 手机窄屏顶栏高级选项折叠（协助码与连接按钮常驻第一行）；
 *   3. 远程桌面完整触控引擎（触控板模式 / 直触模式切换、单指点/双击/长按右键/双指滚轮/双指缩放/拖动锁定）；
 *   4. 手机/iPad 原生输入法软键盘条（支持中文 IME 通过 input{type:'text'} 直接上屏 + 退格/回车/方向键/组合键）；
 *   5. 终端方向键扩展（↑ ↓ ← →）。
 */
(function () {
  'use strict';
  if (window.__RAT_WEB_MOBILE__) return;
  window.__RAT_WEB_MOBILE__ = true;

  const $ = (s) => document.querySelector(s);
  const tr = (zh, en) => (window.RatI18n ? window.RatI18n.t(zh, en) : zh);
  const isTouchDevice = () =>
    (window.matchMedia && (matchMedia('(hover: none)').matches || matchMedia('(pointer: coarse)').matches)) ||
    ('ontouchstart' in window) ||
    (navigator.maxTouchPoints > 0);
  const isCompactLayout = () => window.innerWidth <= 1024;

  // 1. 补全 viewport-fit=cover 适配刘海屏与底部安全区
  function ensureViewportMeta() {
    const meta = document.querySelector('meta[name="viewport"]');
    if (!meta) return;
    const c = meta.getAttribute('content') || '';
    if (!c.includes('viewport-fit')) {
      meta.setAttribute('content', c + ', viewport-fit=cover');
    }
  }

  // 动态同步顶栏实际高度给抽屉 top 偏移
  function syncHeaderHeightVar() {
    const hdr = $('header');
    if (!hdr) return;
    const h = Math.round(hdr.getBoundingClientRect().height || 48);
    document.documentElement.style.setProperty('--mob-hdr-h', h + 'px');
  }

  // 2. 窄屏顶栏高级选项（自定义中转 / NoAuth）折叠开关
  function initHeaderMobileOpts() {
    const hdr = $('header');
    if (!hdr || $('#mobOptsBtn')) return;
    const btn = document.createElement('button');
    btn.type = 'button';
    btn.id = 'mobOptsBtn';
    btn.className = 'sm';
    btn.setAttribute('data-i18n-skip', '1');
    const syncOptsBtn = () => {
      const open = hdr.classList.contains('mob-opts-open');
      btn.setAttribute('aria-expanded', open ? 'true' : 'false');
      btn.textContent = open ? tr('选项 ▴', 'Options ▴') : tr('选项 ▾', 'Options ▾');
    };
    syncOptsBtn();
    btn.addEventListener('click', () => {
      hdr.classList.toggle('mob-opts-open');
      syncOptsBtn();
      syncHeaderHeightVar();
    });
    if (window.RatI18n) {
      window.RatI18n.onChange(() => {
        syncOptsBtn();
        syncHeaderHeightVar();
      });
    }
    const langBtn = $('#langBtn');
    const themeBtn = $('#themeBtn');
    const anchor = (langBtn && langBtn.parentNode === hdr) ? langBtn : themeBtn;
    if (anchor && anchor.parentNode === hdr) {
      hdr.insertBefore(btn, anchor);
    } else {
      hdr.appendChild(btn);
    }
  }

  // 3. 抽屉式目录树（小屏默认收起 + 遮罩点击关闭 + 长按弹出上下文菜单）
  function initMobileDrawer() {
    const toggle = $('#treeToggle');
    const tree = $('#tree');
    if (!toggle) return;

    let backdrop = $('#mobTreeBackdrop');
    if (!backdrop) {
      backdrop = document.createElement('div');
      backdrop.id = 'mobTreeBackdrop';
      document.body.appendChild(backdrop);
    }

    const syncBackdrop = () => {
      const open = !document.body.classList.contains('tree-collapsed') && isCompactLayout();
      backdrop.classList.toggle('active', open);
    };

    const closeDrawerIfCompact = () => {
      if (isCompactLayout() && !document.body.classList.contains('tree-collapsed')) {
        toggle.click();
      }
    };

    backdrop.addEventListener('click', closeDrawerIfCompact);
    new MutationObserver(syncBackdrop).observe(document.body, {
      attributes: true,
      attributeFilter: ['class'],
    });

    // 小屏首次加载默认收起目录树，把主屏幕留给终端/远程桌面
    if (isCompactLayout() && !document.body.classList.contains('tree-collapsed')) {
      setTimeout(() => {
        if (isCompactLayout() && !document.body.classList.contains('tree-collapsed')) {
          toggle.click();
        }
      }, 0);
    }

    if (tree) {
      // 点击打开文件后在手机/平板上自动收起抽屉
      tree.addEventListener('click', (ev) => {
        const fileEl = ev.target && ev.target.closest ? ev.target.closest('.tfile') : null;
        if (fileEl && isCompactLayout()) {
          setTimeout(closeDrawerIfCompact, 80);
        }
      });

      // 移动端长按目录树节点（450ms）触发右键菜单（下载/上传/搜索/新建/删除）
      let lpTimer = 0, lpX = 0, lpY = 0, lastSynthCtxAt = 0;
      tree.addEventListener('contextmenu', (ev) => {
        if (!ev.__mobSynth && Date.now() - lastSynthCtxAt < 350) {
          if (ev.cancelable) ev.preventDefault();
          ev.stopImmediatePropagation();
        }
      }, true);
      tree.addEventListener('touchstart', (ev) => {
        if (ev.touches.length !== 1) return;
        const t = ev.touches[0];
        const target = ev.target && ev.target.closest ? ev.target.closest('.tdir,.tfile') : null;
        if (!target) return;
        lpX = t.clientX;
        lpY = t.clientY;
        clearTimeout(lpTimer);
        lpTimer = setTimeout(() => {
          lpTimer = 0;
          lastSynthCtxAt = Date.now();
          const ce = new MouseEvent('contextmenu', {
            bubbles: true,
            cancelable: true,
            clientX: lpX,
            clientY: lpY,
          });
          ce.__mobSynth = true;
          target.dispatchEvent(ce);
        }, 460);
      }, { passive: true });
      const cancelLP = () => { clearTimeout(lpTimer); lpTimer = 0; };
      tree.addEventListener('touchmove', (ev) => {
        if (!lpTimer || ev.touches.length !== 1) return;
        const t = ev.touches[0];
        if (Math.hypot(t.clientX - lpX, t.clientY - lpY) > 12) cancelLP();
      }, { passive: true });
      tree.addEventListener('touchend', cancelLP, { passive: true });
      tree.addEventListener('touchcancel', cancelLP, { passive: true });
    }
  }

  // 4. 终端工具栏增加方向键（↑ ↓ ← →），手机/iPad 上操作 vim/htop/历史命令极方便
  function initTerminalArrowKeys() {
    const bar = $('#pty-keys');
    if (!bar || $('#ptyK-up')) return;
    const msg = $('#ptyKeyMsg');
    const arrows = [
      { id: 'ptyK-up', label: '↑', seq: '\x1b[A', key: 'ArrowUp' },
      { id: 'ptyK-down', label: '↓', seq: '\x1b[B', key: 'ArrowDown' },
      { id: 'ptyK-left', label: '←', seq: '\x1b[D', key: 'ArrowLeft' },
      { id: 'ptyK-right', label: '→', seq: '\x1b[C', key: 'ArrowRight' },
    ];
    for (const a of arrows) {
      const b = document.createElement('button');
      b.type = 'button';
      b.id = a.id;
      b.textContent = a.label;
      b.title = '发送方向键 ' + a.label;
      b.addEventListener('mousedown', (ev) => {
        if (ev.cancelable) ev.preventDefault();
      });
      b.addEventListener('click', () => {
        const st = window.PtyTerm && typeof window.PtyTerm._state === 'function' ? window.PtyTerm._state() : null;
        if (st && st.mode === 'pty' && st.state === 'live' && st.id) {
          const b64 = btoa(a.seq);
          fetch('/api/pty/write', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ id: st.id, data: b64 }),
          }).catch(() => {});
        } else {
          const inp = $('#termInput');
          if (inp) {
            inp.focus();
            inp.dispatchEvent(new KeyboardEvent('keydown', { key: a.key, bubbles: true, cancelable: true }));
          }
        }
      });
      if (msg && msg.parentNode === bar) {
        bar.insertBefore(b, msg);
      } else {
        bar.appendChild(b);
      }
    }
  }

  // 5. 远程桌面移动端触控手势 + 虚拟键盘输入法支持
  function initMobileDesktop() {
    const view = $('#desk-view');
    const stage = $('#deskStage');
    const cv = $('#deskCv');
    if (!view || !stage || !cv || $('#mobDeskBar')) return;

    // 手机与平板天然是触屏：统一默认「直触」模式，需要精细操控小按钮时可一键切换「触控板」
    let touchMode = 'direct';
    let dragLock = false;
    let curX = 0.5, curY = 0.5;
    let zoomScale = 1, panX = 0, panY = 0;

    // 移动端拦截「全屏」按钮改用 CSS 沉浸式全屏：
    // 1) 避免安卓浏览器进入原生全屏后上下滑动触发视频播放器音量/亮度调节；
    // 2) 兼容不支持 Element.requestFullscreen 的 iPhone Safari；
    // 3) 保证悬浮触控栏与软键盘抽屉在全屏下仍可正常使用。
    const fsBtn = $('#deskFull');
    let fsExitBtn = $('#mobFsExit');
    if (!fsExitBtn) {
      fsExitBtn = document.createElement('button');
      fsExitBtn.type = 'button';
      fsExitBtn.id = 'mobFsExit';
      fsExitBtn.textContent = '✕ 退出全屏';
      document.body.appendChild(fsExitBtn);
    }
    const setMobFullscreen = (on) => {
      document.body.classList.toggle('mob-desk-fs', !!on);
      if (typeof window.deskLayout === 'function') {
        setTimeout(() => { try { window.deskLayout(); } catch (_) {} }, 30);
      }
      setTimeout(updateCursorDot, 60);
    };
    fsExitBtn.addEventListener('click', () => setMobFullscreen(false));
    if (fsBtn) {
      // iPhone Safari 无 requestFullscreen 会被 assets.go 隐藏，移动端改用 CSS 沉浸式全屏故恢复显示
      if (isTouchDevice() || isCompactLayout()) {
        fsBtn.style.display = '';
      }
      fsBtn.addEventListener('click', (ev) => {
        if (!isTouchDevice() && !isCompactLayout()) return;
        if (ev.cancelable) ev.preventDefault();
        ev.stopImmediatePropagation();
        setMobFullscreen(!document.body.classList.contains('mob-desk-fs'));
      }, true);
    }

    // 在整个桌面视口拦截非按钮区域的触摸滚动，避免边缘滑动触发浏览器手势/下拉刷新
    view.addEventListener('touchmove', (ev) => {
      if (ev.target && ev.target.closest && ev.target.closest('#mobDeskBar')) return;
      if (ev.cancelable) ev.preventDefault();
    }, { passive: false });

    function clamp01(v) { return Math.max(0, Math.min(1, v)); }

    // 串行单飞输入队列：严格保证 down -> move -> up / key 顺序到达后端，仅合并队尾纯 move
    const mobInputQ = [];
    let mobSending = false;
    function isPureMoveBatch(evs) {
      return Array.isArray(evs) && evs.length > 0 && evs.every((e) => e && e.type === 'move');
    }
    function drainMobInputQ() {
      if (mobSending || mobInputQ.length === 0) return;
      const item = mobInputQ.shift();
      mobSending = true;
      fetch('/api/desktop/input', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ display: item.display, events: item.events }),
      }).catch(() => {}).finally(() => {
        mobSending = false;
        if (mobInputQ.length > 0) drainMobInputQ();
      });
    }

    function sendDeskEvents(events, opts) {
      const o = opts || {};
      const ctl = $('#deskCtl');
      if (!o.force && (!ctl || !ctl.checked)) return;
      if (!events || !events.length) return;
      const dispEl = $('#deskDisp');
      const display = dispEl ? (Number(dispEl.value) || 0) : 0;
      if (o.keepalive) {
        fetch('/api/desktop/input', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify({ display, events }),
          keepalive: true,
        }).catch(() => {});
        return;
      }
      if (isPureMoveBatch(events) && mobInputQ.length > 0 && isPureMoveBatch(mobInputQ[mobInputQ.length - 1].events)) {
        mobInputQ[mobInputQ.length - 1] = { display, events };
      } else {
        if (mobInputQ.length >= 64) {
          // 队列满时只丢弃最早的纯 move，绝不丢弃 down/up/key
          const moveIdx = mobInputQ.findIndex((x) => isPureMoveBatch(x.events));
          if (moveIdx >= 0) mobInputQ.splice(moveIdx, 1);
          else if (isPureMoveBatch(events)) return;
        }
        mobInputQ.push({ display, events });
      }
      drainMobInputQ();
    }

    // 轻量节流 move 队列（减少触控拖动时的请求风暴）
    let pendingMove = null, moveTimer = 0;
    function scheduleMove(x, y) {
      curX = clamp01(x);
      curY = clamp01(y);
      updateCursorDot();
      pendingMove = { type: 'move', x: curX, y: curY };
      if (!moveTimer) {
        moveTimer = setTimeout(() => {
          moveTimer = 0;
          if (pendingMove) {
            const ev = pendingMove;
            pendingMove = null;
            sendDeskEvents([ev]);
          }
        }, 28);
      }
    }
    function flushPendingMove() {
      if (moveTimer) { clearTimeout(moveTimer); moveTimer = 0; }
      if (pendingMove) {
        const ev = pendingMove;
        pendingMove = null;
        return [ev];
      }
      return [];
    }

    function applyZoomTransform() {
      if (zoomScale <= 1.01) {
        zoomScale = 1;
        panX = 0;
        panY = 0;
        stage.style.transform = '';
      } else {
        const vr = view.getBoundingClientRect();
        const maxX = (vr.width * (zoomScale - 1)) / 2;
        const maxY = (vr.height * (zoomScale - 1)) / 2;
        panX = Math.max(-maxX, Math.min(maxX, panX));
        panY = Math.max(-maxY, Math.min(maxY, panY));
        stage.style.transform = 'translate(' + panX.toFixed(1) + 'px,' + panY.toFixed(1) + 'px) scale(' + zoomScale.toFixed(3) + ')';
      }
      updateCursorDot();
      const zb = $('#mobDeskZoom');
      if (zb) zb.textContent = zoomScale > 1.05 ? Math.round(zoomScale * 100) + '% ↺' : tr('缩放', 'Zoom');
    }

    function clientToNorm(clientX, clientY) {
      const r = cv.getBoundingClientRect();
      if (!r.width || !r.height) return { x: curX, y: curY };
      return {
        x: clamp01((clientX - r.left) / r.width),
        y: clamp01((clientY - r.top) / r.height),
      };
    }

    // 虚拟光标点（触控板模式可见）
    const cursorDot = document.createElement('div');
    cursorDot.id = 'mobCursorDot';
    view.appendChild(cursorDot);

    function updateCursorDot() {
      const show = (isTouchDevice() || isCompactLayout()) && touchMode === 'trackpad' && view.dataset.s === 'live';
      cursorDot.classList.toggle('show', show);
      if (!show) return;
      const vr = view.getBoundingClientRect();
      const cr = cv.getBoundingClientRect();
      if (!cr.width || !cr.height) return;
      const px = (cr.left - vr.left) + curX * cr.width;
      const py = (cr.top - vr.top) + curY * cr.height;
      cursorDot.style.left = px.toFixed(1) + 'px';
      cursorDot.style.top = py.toFixed(1) + 'px';
    }

    function spawnRipple(clientX, clientY, isRight) {
      const vr = view.getBoundingClientRect();
      const d = document.createElement('div');
      d.className = 'mob-ripple' + (isRight ? ' right' : '');
      d.style.left = (clientX - vr.left) + 'px';
      d.style.top = (clientY - vr.top) + 'px';
      view.appendChild(d);
      setTimeout(() => d.remove(), 460);
    }

    // 底部悬浮触控栏
    const bar = document.createElement('div');
    bar.id = 'mobDeskBar';
    bar.innerHTML =
      '<button type="button" id="mobDeskMode" data-i18n-skip="1"></button>' +
      '<button type="button" id="mobDeskRClick">右键</button>' +
      '<button type="button" id="mobDeskDrag" data-i18n-skip="1">拖动</button>' +
      '<button type="button" id="mobDeskKb">键盘</button>' +
      '<button type="button" id="mobDeskZoom" data-i18n-skip="1">缩放</button>';
    view.appendChild(bar);

    const modeBtn = bar.querySelector('#mobDeskMode');
    const rclickBtn = bar.querySelector('#mobDeskRClick');
    const dragBtn = bar.querySelector('#mobDeskDrag');
    const kbBtn = bar.querySelector('#mobDeskKb');
    const zoomBtn = bar.querySelector('#mobDeskZoom');

    const syncModeBtn = () => {
      modeBtn.textContent = touchMode === 'direct' ? tr('直触', 'Touch') : tr('触控板', 'Trackpad');
      modeBtn.classList.toggle('on', touchMode === 'direct');
      updateCursorDot();
    };
    const syncDeskBarLabels = () => {
      syncModeBtn();
      dragBtn.textContent = dragLock ? tr('拖动中', 'Dragging') : tr('拖动', 'Drag');
      zoomBtn.textContent = zoomScale > 1.05 ? Math.round(zoomScale * 100) + '% ↺' : tr('缩放', 'Zoom');
    };
    syncDeskBarLabels();

    function closeKbDrawer() {
      kbDrawer.classList.remove('open');
      kbBtn.classList.remove('on');
      kbInput.blur();
    }

    function releaseMobileButtons(useKeepalive) {
      clearLongPress();
      const hadLock = dragLock;
      const hadDirect = !!(g && g.directDown);
      dragLock = false;
      dragBtn.classList.remove('on');
      dragBtn.textContent = tr('拖动', 'Drag');
      if (g && g.directDown) g.directDown = false;
      if (hadLock || hadDirect) {
        const pre = flushPendingMove();
        sendDeskEvents(pre.concat([{ type: 'up', x: curX, y: curY, button: 'left' }]), {
          force: true,
          keepalive: !!useKeepalive,
        });
      }
    }

    modeBtn.addEventListener('click', () => {
      releaseMobileButtons(false);
      touchMode = touchMode === 'trackpad' ? 'direct' : 'trackpad';
      syncModeBtn();
    });

    rclickBtn.addEventListener('click', () => {
      const pre = flushPendingMove();
      sendDeskEvents(pre.concat([
        { type: 'move', x: curX, y: curY },
        { type: 'down', x: curX, y: curY, button: 'right' },
        { type: 'up', x: curX, y: curY, button: 'right' },
      ]));
    });

    dragBtn.addEventListener('click', () => {
      const ctl = $('#deskCtl');
      if (!dragLock && (!ctl || !ctl.checked)) return;
      dragLock = !dragLock;
      dragBtn.classList.toggle('on', dragLock);
      dragBtn.textContent = dragLock ? tr('拖动中', 'Dragging') : tr('拖动', 'Drag');
      const pre = flushPendingMove();
      if (dragLock) {
        sendDeskEvents(pre.concat([{ type: 'down', x: curX, y: curY, button: 'left' }]));
      } else {
        sendDeskEvents(pre.concat([{ type: 'up', x: curX, y: curY, button: 'left' }]), { force: true });
      }
    });

    zoomBtn.addEventListener('click', () => {
      if (zoomScale > 1.05) {
        zoomScale = 1;
        panX = 0;
        panY = 0;
      } else {
        zoomScale = 2.0;
      }
      applyZoomTransform();
    });

    // 原生输入法软键盘抽屉（支持中文 IME 与常用功能键）
    const kbDrawer = document.createElement('div');
    kbDrawer.id = 'mobKbDrawer';
    kbDrawer.innerHTML =
      '<div class="mk-keys">' +
        '<button type="button" data-k="Escape">Esc</button>' +
        '<button type="button" data-k="Tab">Tab</button>' +
        '<button type="button" data-k="Backspace">退格</button>' +
        '<button type="button" data-k="Enter">回车</button>' +
        '<button type="button" data-k="ArrowUp">↑</button>' +
        '<button type="button" data-k="ArrowDown">↓</button>' +
        '<button type="button" data-k="ArrowLeft">←</button>' +
        '<button type="button" data-k="ArrowRight">→</button>' +
        '<button type="button" data-combo="ctrl-c">Ctrl+C</button>' +
        '<button type="button" data-combo="ctrl-v">Ctrl+V</button>' +
        '<button type="button" data-combo="ctrl-a">Ctrl+A</button>' +
        '<button type="button" data-k="Meta">Win</button>' +
      '</div>' +
      '<div class="mk-row">' +
        '<input id="mobKbInput" type="text" placeholder="输入中英文后点发送或回车…" autocomplete="off" autocorrect="off" autocapitalize="off" spellcheck="false">' +
        '<button type="button" id="mobKbSend">发送</button>' +
        '<button type="button" class="sm" id="mobKbClose">收起</button>' +
      '</div>';
    document.body.appendChild(kbDrawer);

    const kbInput = kbDrawer.querySelector('#mobKbInput');
    const kbSend = kbDrawer.querySelector('#mobKbSend');
    const kbClose = kbDrawer.querySelector('#mobKbClose');

    const sendKeyTap = (key) => sendDeskEvents([{ type: 'key_down', key }, { type: 'key_up', key }]);
    const sendCombo = (mod, key) => sendDeskEvents([
      { type: 'key_down', key: mod },
      { type: 'key_down', key },
      { type: 'key_up', key },
      { type: 'key_up', key: mod },
    ]);
    const flushKbInput = (alsoEnter) => {
      const txt = kbInput.value;
      const evs = [];
      if (txt) {
        evs.push({ type: 'text', text: txt });
        kbInput.value = '';
      }
      if (alsoEnter) {
        evs.push({ type: 'key_down', key: 'Enter' }, { type: 'key_up', key: 'Enter' });
      }
      if (evs.length) sendDeskEvents(evs);
    };

    kbBtn.addEventListener('click', () => {
      const open = kbDrawer.classList.toggle('open');
      kbBtn.classList.toggle('on', open);
      if (open) setTimeout(() => kbInput.focus(), 30);
      else kbInput.blur();
    });
    kbClose.addEventListener('click', closeKbDrawer);
    kbSend.addEventListener('click', () => {
      flushKbInput(false);
      kbInput.focus();
    });
    kbInput.addEventListener('keydown', (ev) => {
      if (ev.isComposing || ev.keyCode === 229) return;
      if (ev.key === 'Enter') {
        ev.preventDefault();
        flushKbInput(true);
      } else if (ev.key === 'Backspace' && !kbInput.value) {
        ev.preventDefault();
        sendKeyTap('Backspace');
      }
    });
    kbDrawer.querySelector('.mk-keys').addEventListener('click', (ev) => {
      const b = ev.target && ev.target.closest ? ev.target.closest('button') : null;
      if (!b) return;
      if (b.dataset.k) sendKeyTap(b.dataset.k);
      else if (b.dataset.combo === 'ctrl-c') sendCombo('Control', 'c');
      else if (b.dataset.combo === 'ctrl-v') sendCombo('Control', 'v');
      else if (b.dataset.combo === 'ctrl-a') sendCombo('Control', 'a');
      kbInput.focus();
    });

    // 触摸手势核心状态机
    let g = null;
    let lastTapAt = 0, lastTapX = 0, lastTapY = 0, lastTapNormX = 0.5, lastTapNormY = 0.5;

    function clearLongPress() {
      if (g && g.lpTimer) { clearTimeout(g.lpTimer); g.lpTimer = 0; }
    }

    cv.addEventListener('touchstart', (ev) => {
      if (ev.cancelable) ev.preventDefault();
      const touches = ev.touches;
      clearLongPress();

      if (touches.length === 1) {
        const t = touches[0];
        const norm = clientToNorm(t.clientX, t.clientY);
        g = {
          kind: 'one',
          startX: t.clientX,
          startY: t.clientY,
          lastX: t.clientX,
          lastY: t.clientY,
          moved: false,
          longPressed: false,
          directDown: false,
          startAt: Date.now(),
          lpTimer: 0,
        };
        if (touchMode === 'direct') {
          curX = norm.x;
          curY = norm.y;
        }
        g.lpTimer = setTimeout(() => {
          if (!g || g.kind !== 'one' || g.moved) return;
          g.longPressed = true;
          if (touchMode === 'direct') {
            const p = clientToNorm(g.lastX, g.lastY);
            curX = p.x; curY = p.y;
          }
          spawnRipple(g.lastX, g.lastY, true);
          const pre = flushPendingMove();
          sendDeskEvents(pre.concat([
            { type: 'move', x: curX, y: curY },
            { type: 'down', x: curX, y: curY, button: 'right' },
            { type: 'up', x: curX, y: curY, button: 'right' },
          ]));
        }, 460);
      } else if (touches.length === 2) {
        // 单指直触拖动中途切到双指缩放/滚动时，必须先释放左键避免远端卡键
        if (g && g.directDown) {
          g.directDown = false;
          const pre = flushPendingMove();
          sendDeskEvents(pre.concat([{ type: 'up', x: curX, y: curY, button: 'left' }]), { force: true });
        }
        const a = touches[0], b = touches[1];
        const dist = Math.hypot(a.clientX - b.clientX, a.clientY - b.clientY);
        const midX = (a.clientX + b.clientX) / 2;
        const midY = (a.clientY + b.clientY) / 2;
        g = {
          kind: 'two',
          startAt: Date.now(),
          startDist: dist,
          lastDist: dist,
          startScale: zoomScale,
          startMidX: midX,
          startMidY: midY,
          lastMidX: midX,
          lastMidY: midY,
          moved: false,
          wheelAcc: 0,
        };
      }
    }, { passive: false });

    cv.addEventListener('touchmove', (ev) => {
      if (ev.cancelable) ev.preventDefault();
      if (!g) return;
      const touches = ev.touches;

      if (g.kind === 'one' && touches.length === 1) {
        const t = touches[0];
        const dx = t.clientX - g.lastX;
        const dy = t.clientY - g.lastY;
        const total = Math.hypot(t.clientX - g.startX, t.clientY - g.startY);
        g.lastX = t.clientX;
        g.lastY = t.clientY;
        if (total > 8) {
          g.moved = true;
          clearLongPress();
        }
        if (!g.moved || g.longPressed) return;

        if (touchMode === 'trackpad') {
          const cr = cv.getBoundingClientRect();
          const gain = 1.45 / Math.max(1, zoomScale);
          const nx = curX + (dx / Math.max(180, cr.width)) * gain;
          const ny = curY + (dy / Math.max(120, cr.height)) * gain;
          scheduleMove(nx, ny);
        } else {
          const p = clientToNorm(t.clientX, t.clientY);
          if (dragLock) {
            // 拖动锁定已按下左键：直触滑动只需发送 move，不再重复 down/up
            scheduleMove(p.x, p.y);
          } else if (!g.directDown) {
            g.directDown = true;
            curX = p.x; curY = p.y;
            sendDeskEvents([
              { type: 'move', x: curX, y: curY },
              { type: 'down', x: curX, y: curY, button: 'left' },
            ]);
          } else {
            scheduleMove(p.x, p.y);
          }
        }
      } else if (g.kind === 'two' && touches.length === 2) {
        const a = touches[0], b = touches[1];
        const dist = Math.hypot(a.clientX - b.clientX, a.clientY - b.clientY);
        const midX = (a.clientX + b.clientX) / 2;
        const midY = (a.clientY + b.clientY) / 2;
        const distRatio = g.startDist > 10 ? dist / g.startDist : 1;
        const dMidX = midX - g.lastMidX;
        const dMidY = midY - g.lastMidY;
        if (Math.abs(dist - g.startDist) > 12 || Math.hypot(midX - g.startMidX, midY - g.startMidY) > 10) {
          g.moved = true;
        }
        g.lastDist = dist;
        g.lastMidX = midX;
        g.lastMidY = midY;

        // 明显双指缩放 或 已放大状态下双指平移画面
        if (Math.abs(distRatio - 1) > 0.14 || zoomScale > 1.05) {
          zoomScale = Math.max(1, Math.min(3.5, g.startScale * distRatio));
          panX += dMidX;
          panY += dMidY;
          applyZoomTransform();
        } else if (Math.abs(dMidY) > 2) {
          // 未放大时双指上下滑发送远端滚轮
          g.wheelAcc += -dMidY * 3.2;
          if (Math.abs(g.wheelAcc) >= 60) {
            const wdy = Math.max(-600, Math.min(600, Math.round(g.wheelAcc)));
            g.wheelAcc = 0;
            sendDeskEvents([{ type: 'wheel', x: curX, y: curY, dy: wdy }]);
          }
        }
      }
    }, { passive: false });

    const finishTouch = (ev) => {
      if (ev.cancelable) ev.preventDefault();
      if (!g) return;
      clearLongPress();
      const isCancel = ev.type === 'touchcancel';
      const cur = g;
      if (ev.touches.length === 0) g = null;

      if (cur.kind === 'one') {
        if (cur.directDown) {
          cur.directDown = false;
          const pre = flushPendingMove();
          sendDeskEvents(pre.concat([{ type: 'up', x: curX, y: curY, button: 'left' }]), { force: true });
          return;
        }
        if (isCancel) return;
        if (!dragLock && !cur.moved && !cur.longPressed && Date.now() - cur.startAt < 380) {
          if (touchMode === 'direct') {
            const p = clientToNorm(cur.lastX, cur.lastY);
            curX = p.x; curY = p.y;
          }
          const now = Date.now();
          const isDbl = now - lastTapAt < 320 && Math.hypot(cur.lastX - lastTapX, cur.lastY - lastTapY) < 28;
          if (isDbl) {
            // 双击第二次落点吸附到第一次坐标，减少手指微抖导致双击落空
            curX = lastTapNormX;
            curY = lastTapNormY;
            lastTapAt = 0;
          } else {
            lastTapAt = now;
            lastTapX = cur.lastX;
            lastTapY = cur.lastY;
            lastTapNormX = curX;
            lastTapNormY = curY;
          }
          spawnRipple(cur.lastX, cur.lastY, false);
          const pre = flushPendingMove();
          sendDeskEvents(pre.concat([
            { type: 'move', x: curX, y: curY },
            { type: 'down', x: curX, y: curY, button: 'left' },
            { type: 'up', x: curX, y: curY, button: 'left' },
          ]));
        }
      } else if (cur.kind === 'two' && ev.touches.length === 0) {
        if (isCancel) return;
        // 双指轻点 = 右键点击
        if (!cur.moved && Date.now() - cur.startAt < 320) {
          spawnRipple(cur.lastMidX, cur.lastMidY, true);
          const pre = flushPendingMove();
          sendDeskEvents(pre.concat([
            { type: 'move', x: curX, y: curY },
            { type: 'down', x: curX, y: curY, button: 'right' },
            { type: 'up', x: curX, y: curY, button: 'right' },
          ]));
        }
      }
    };

    cv.addEventListener('touchend', finishTouch, { passive: false });
    cv.addEventListener('touchcancel', finishTouch, { passive: false });

    // 防卡键与状态清理：切后台/失焦/关闭键鼠控制/切出桌面/断开时自动释放左键并收起软键盘抽屉
    const ctlEl = $('#deskCtl');
    if (ctlEl) {
      ctlEl.addEventListener('change', () => {
        if (!ctlEl.checked) releaseMobileButtons(false);
      });
    }
    window.addEventListener('blur', () => releaseMobileButtons(false));
    document.addEventListener('visibilitychange', () => {
      if (document.hidden) releaseMobileButtons(false);
    });
    window.addEventListener('pagehide', () => releaseMobileButtons(true));

    const deskBox = $('#desk-box');
    if (deskBox) {
      new MutationObserver(() => {
        if (deskBox.classList.contains('hidden') || getComputedStyle(deskBox).display === 'none') {
          releaseMobileButtons(false);
          closeKbDrawer();
        }
      }).observe(deskBox, { attributes: true, attributeFilter: ['class', 'style'] });
    }

    new MutationObserver(() => {
      updateCursorDot();
      if (view.dataset.s !== 'live') {
        releaseMobileButtons(false);
        closeKbDrawer();
        if (document.body.classList.contains('mob-desk-fs')) {
          setMobFullscreen(false);
        }
      }
    }).observe(view, {
      attributes: true,
      attributeFilter: ['data-s'],
    });
    window.addEventListener('resize', () => {
      syncHeaderHeightVar();
      updateCursorDot();
    });
    if (window.RatI18n) {
      window.RatI18n.onChange(() => {
        syncDeskBarLabels();
      });
    }
  }

  function boot() {
    ensureViewportMeta();
    initHeaderMobileOpts();
    syncHeaderHeightVar();
    initMobileDrawer();
    initTerminalArrowKeys();
    initMobileDesktop();
    setTimeout(syncHeaderHeightVar, 200);
  }

  if (document.readyState === 'loading') {
    window.addEventListener('DOMContentLoaded', boot);
  } else {
    boot();
  }
})();
