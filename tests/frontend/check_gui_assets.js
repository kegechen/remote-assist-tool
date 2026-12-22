// GUI 前端（internal/gui/assets/assets.go 里内嵌的 HTML/JS）的自动检查。
//
// 为什么需要它：那段 JS 是 Go 源码里的一个字符串常量，go build / go vet / go test
// 一律看不见它。语法错、拿路径当 CSS 选择器、base64 编码写错——这些只有在浏览器里
// 点到才会暴露。这个脚本把最容易静默回归的几条钉住。
//
// 无 node 时 scripts/test.* 会跳过本检查，因此不给这个纯 Go 项目引入硬依赖。
//
// 跑法：node tests/frontend/check_gui_assets.js

const fs = require('fs');
const path = require('path');
const vm = require('vm');

const ASSETS = path.join(__dirname, '..', '..', 'internal', 'gui', 'assets', 'assets.go');
const src = fs.readFileSync(ASSETS, 'utf8');
const htmlMatch = src.match(/var IndexHTML = \[\]byte\(`([\s\S]*)`\)/);
if (!htmlMatch) {
  console.error('FAIL: 没能从 assets.go 里取出 IndexHTML');
  process.exit(1);
}
const html = htmlMatch[1];
const jsBlocks = [...html.matchAll(/<script>([\s\S]*?)<\/script>/g)]; const jsMatch = jsBlocks.length ? jsBlocks : null; // 主题脚本块 + 业务脚本块，按页面顺序合并执行
if (!jsMatch) {
  console.error('FAIL: IndexHTML 里没有 <script> 块');
  process.exit(1);
}
const js = jsMatch.map((m) => m[1]).join('\n');
// 页面脚本在浏览器里共享全局词法作用域；这里多拼一段把测试需要的顶层声明挂到 globalThis。
const jsExp = js + '\n;globalThis.deskKeyList=deskKeyList;globalThis.deskKeysValid=deskKeysValid;globalThis.deskKeysRender=deskKeysRender;globalThis.deskKeyBtns=document.querySelector("#deskKeyBtns");globalThis.DESK_SOFT_KB=DESK_SOFT_KB;\n';

let failed = 0;
const check = (name, ok, detail) => {
  console.log(`${ok ? 'PASS' : 'FAIL'}  ${name}${ok || !detail ? '' : ' -> ' + detail}`);
  if (!ok) failed++;
};

// ---------- 1. 语法 ----------
try {
  new vm.Script(js, { filename: 'assets-inline.js' });
  check('JS 语法', true);
} catch (e) {
  check('JS 语法', false, e.message);
  process.exit(1); // 语法都不过，后面没必要跑
}

// ---------- 2. DOM stub ----------
// querySelector 必须复刻真实浏览器的两个行为，否则测不出原始 bug：
//   - 非法选择器（含 : \ / 的路径）抛 SyntaxError
//   - 元素不存在返回 null（调用方随后 .style 会 TypeError）
const realIds = new Set([...html.matchAll(/id="([a-zA-Z][\w-]*)"/g)].map((m) => m[1]));
const VALID_IDENT = /^-?[_a-zA-Z][_a-zA-Z0-9-]*$/;

function mkEl(id) {
  const cls = new Set();
  return {
    id, style: {}, dataset: {}, children: [], _text: '', _html: '', _h: {},
    classList: { add: (c) => cls.add(c), remove: (c) => cls.delete(c), contains: (c) => cls.has(c), toggle: (c, on) => { if (on === undefined ? !cls.has(c) : on) cls.add(c); else cls.delete(c); } },
    set textContent(v) { this._text = String(v); },
    get textContent() { return this._text; },
    // 真实 DOM 里 innerHTML='' 会连子节点一起清掉，stub 也照做，否则 renderTabs 重绘后
    // children 会一直累积，数 tab 的断言就没意义了
    set innerHTML(v) { this._html = String(v); if (v === '') this.children = []; },
    get innerHTML() { return this._html; },
    appendChild(c) { this.children.push(c); return c; },
    remove() {}, focus() {}, click() {},
    // 记下 listener 以便测试里手动触发（拖拽这类交互只能这么测）
    addEventListener(type, fn) { (this._h[type] || (this._h[type] = [])).push(fn); },
    _fire(type, ev) { (this._h[type] || []).forEach((f) => f(ev)); },
    setPointerCapture() {}, releasePointerCapture() {}, setAttribute() {},
    insertAdjacentHTML(pos, h) { this._html += String(h); },
    querySelector() { return mkEl('anon'); }, removeAttribute() {}, getAttribute() { return null; }, querySelectorAll() { return []; },
    getBoundingClientRect: () => ({ left: 0, top: 0, width: 260, height: 600 }),
    scrollTop: 0, scrollHeight: 0, value: '', disabled: false,
  };
}
const els = new Map([...realIds].map((id) => [id, mkEl(id)]));
const document = {
  querySelector(sel) {
    if (!sel.startsWith('#')) return mkEl('anon');
    const ident = sel.slice(1);
    if (!VALID_IDENT.test(ident)) {
      const e = new Error(`'${sel}' is not a valid selector`);
      e.name = 'SyntaxError';
      throw e;
    }
    return els.get(ident) || null;
  },
  querySelectorAll: () => [], createElement: () => mkEl('created'),
  createTextNode: (value) => { const el = mkEl('text'); el.textContent = value; return el; },
  addEventListener() {},
  documentElement: mkEl('html'), body: mkEl('body'),
};
const ctx = {
  document, console,
  EventSource: function () { return { addEventListener() {}, onmessage: null, onerror: null }; },
  fetch: async () => ({ json: async () => ({ ok: true, result: {} }) }),
  setTimeout, clearTimeout, performance, AbortController, TextEncoder, TextDecoder, btoa, atob, URLSearchParams,
  location: { search: '?token=test-token-123', href: 'http://127.0.0.1:8731/?token=test-token-123' },
  URL: { createObjectURL: () => 'blob:x', revokeObjectURL() {} },
  Blob: function () {},
  window: { innerWidth: 1280, innerHeight: 800, addEventListener() {} },
  localStorage: (() => { const m = new Map(); return { getItem: (k) => (m.has(k) ? m.get(k) : null), setItem: (k, v) => m.set(k, String(v)), removeItem: (k) => m.delete(k) }; })(),
};
ctx.globalThis = ctx;
ctx.setInterval = () => 0; ctx.clearInterval = () => {};
vm.createContext(ctx);
try {
  vm.runInContext(jsExp, ctx, { filename: 'assets-inline.js' });
  check('加载并初始化', true);
} catch (e) {
  check('加载并初始化', false, `${e.name}: ${e.message}`);
  process.exit(1);
}

// ---------- 3. tab 与 DOM 元素解耦 ----------
// tab id 含远端路径（C:\... 或 /var/...）。曾把 tab id 直接当成 DOM 元素 id 用，
// 导致点开任何文件都抛异常。
for (const id of ['file:C:\\Windows\\System32\\drivers\\etc\\hosts', 'file:/var/log/syslog', 'dir:C:\\temp']) {
  try {
    ctx.openTab(id, 'x', 'file-box', () => {});
    check(`openTab(${JSON.stringify(id)}) 显示 file-box`, els.get('file-box').style.display === 'flex');
  } catch (e) {
    check(`openTab(${JSON.stringify(id)})`, false, `${e.name}: ${e.message}`);
  }
}
try {
  ctx.openTerm();
  check('切到终端后隐藏其它 box',
    els.get('term-box').style.display === 'flex' && els.get('file-box').style.display === 'none');
} catch (e) {
  check('切到终端', false, e.message);
}

// ---------- 4. base64 编码 ----------
// write_file 的 content 是 base64。发明文时，恰好落在 base64 字母表且长度为 4 倍数
// 的短内容会被静默解成垃圾字节写进远端文件（"test" -> b5 eb 2d）。
const b64ok = (label, got, want) => check(`b64 ${label}`, got === want, `得到 ${got}，期望 ${want}`);
b64ok('ASCII', ctx.b64FromText('hello world'), 'aGVsbG8gd29ybGQ=');
b64ok('4 字节陷阱内容', ctx.b64FromText('test'), 'dGVzdA==');
b64ok('中文', ctx.b64FromText('中文内容'), Buffer.from('中文内容', 'utf8').toString('base64'));
b64ok('空串', ctx.b64FromText(''), '');
const bin = new Uint8Array([0, 1, 2, 255, 254, 65]);
b64ok('二进制字节', ctx.b64FromBytes(bin), Buffer.from(bin).toString('base64'));
const big = new Uint8Array(300000).fill(88); // 分块编码，不能爆栈
try {
  b64ok('300KB 不爆栈', ctx.b64FromBytes(big), Buffer.from(big).toString('base64'));
} catch (e) {
  check('b64 300KB 不爆栈', false, e.message);
}

// ---------- 5. 终端流式输出的解码 ----------
// 远端控制台不一定说 UTF-8：中文 Windows 上 ping 吐的是 GBK，按 UTF-8 解就是 "���� Ping"。
// 更阴的是跨块切断：GBK 的 0xD5 恰好是合法的 UTF-8 起始字节，用 fatal TextDecoder 试探时
// 它会被吞进解码器内部缓冲，等下一块抛错才改判 GBK，那几个字节已经找不回来——中文首字
// 被静默吃掉。所以这里逐条钉住，包括"每次只喂 1 字节"这种最恶劣的切法。
const GBK_ZHENGZAI = [0xd5, 0xfd, 0xd4, 0xda]; // "正在"
const decEq = (label, got, want) => check(`decode ${label}`, got === want, `得到 ${JSON.stringify(got)}，期望 ${JSON.stringify(want)}`);
// 一次喂完
decEq('GBK 整块', ctx.makeDecoder()(Uint8Array.from([...GBK_ZHENGZAI, 0x20, 0x50, 0x69, 0x6e, 0x67])), '正在 Ping');
decEq('UTF-8 整块', ctx.makeDecoder()(Buffer.from('你好世界', 'utf8')), '你好世界');
decEq('纯 ASCII', ctx.makeDecoder()(Buffer.from('hello\r\n', 'ascii')), 'hello\r\n');
// 跨块切断
{
  const d = ctx.makeDecoder(), b = Buffer.from('你好', 'utf8');
  decEq('UTF-8 跨块切断', d(b.subarray(0, 2)) + d(b.subarray(2)), '你好');
}
{
  const d = ctx.makeDecoder(), b = Uint8Array.from(GBK_ZHENGZAI);
  decEq('GBK 跨块切断', d(b.subarray(0, 1)) + d(b.subarray(1)), '正在');
}
// 先 ASCII 后中文：不能因为开头是合法 UTF-8 就把整条流锁死在 UTF-8
{
  const d = ctx.makeDecoder();
  decEq('ASCII 后接 GBK', d(Buffer.from('Reply from ', 'ascii')) + d(Uint8Array.from(GBK_ZHENGZAI)), 'Reply from 正在');
}
// 逐字节喂（最恶劣切法）
for (const [label, bytes, want] of [
  ['UTF-8 逐字节', Buffer.from('你好世界', 'utf8'), '你好世界'],
  ['GBK 逐字节', Uint8Array.from([...GBK_ZHENGZAI, ...GBK_ZHENGZAI]), '正在正在'],
]) {
  const d = ctx.makeDecoder();
  let s = '';
  for (let i = 0; i < bytes.length; i++) s += d(bytes.subarray(i, i + 1));
  decEq(label, s, want);
}

// ---------- 6. 面板滚动 ----------
// flex 子项默认 min-height:auto = "不许缩到比内容矮"，于是输出区把自己撑高、被
// .tabcontent 的 overflow:hidden 裁掉：没有滚动条且内容被截断。overflow:auto 必须
// 配 min-height:0 才生效。
const cssMatch = html.match(/<style>([\s\S]*?)<\/style>/);
const css = cssMatch ? cssMatch[1] : '';
for (const sel of ['#term-output', '#file-content', '#search-output', '#proc-wrap', '#term-box', '#file-box', '#search-box', '#proc-box']) {
  const bodies = [...css.replace(/\/\*[\s\S]*?\*\//g, '').matchAll(/([^{}]+)\{([^}]*)\}/g)]
    .filter((m) => m[1].split(',').map((x) => x.trim()).includes(sel))
    .map((m) => m[2]);
  check(`${sel} 可滚动(min-height:0)`, bodies.some((b) => /min-height:0/.test(b)),
    bodies.length ? `规则里没有 min-height:0: ${bodies.join(' | ')}` : '找不到该 CSS 规则');
}

// ---------- 7. 目录树宽度拖拽 ----------
// 这里原本只有 CSS、没有任何 JS：分隔条拖不动，且横拖会把界面文字选中。
{
  const rz = els.get('resizer'), panel = els.get('tree-panel'), body = document.body;
  const ev = (x) => ({ pointerId: 1, clientX: x, preventDefault() {} });
  rz._fire('pointerdown', ev(260));
  check('拖动时禁止选中文字(body.resizing)', body.classList.contains('resizing'));
  rz._fire('pointermove', ev(400));
  check('拖动改变目录树宽度', panel.style.width === '400px', `得到 ${panel.style.width}`);
  rz._fire('pointerup', ev(400));
  check('松手后恢复可选中', !body.classList.contains('resizing'));
  // 松手后再动不应继续改宽度
  rz._fire('pointermove', ev(700));
  check('松手后拖动不再生效', panel.style.width === '400px', `得到 ${panel.style.width}`);
  // 边界夹取：太窄看不到树，太宽把右侧挤没
  rz._fire('pointerdown', ev(400));
  rz._fire('pointermove', ev(10));
  check('宽度下限 120px', panel.style.width === '120px', `得到 ${panel.style.width}`);
  rz._fire('pointermove', ev(99999));
  check('宽度上限 innerWidth-240', panel.style.width === '1040px', `得到 ${panel.style.width}`);
  rz._fire('pointerup', ev(10));
}

// ---------- 8. 连接/断开是同一个按钮 ----------
{
  const btn = els.get('connect');
  ctx.setStatus(true, '已连接');
  check('已连接时按钮显示「断开」', btn.textContent === '断开', `得到 ${btn.textContent}`);
  ctx.setStatus(false, '未连接');
  check('未连接时按钮显示「连接」', btn.textContent === '连接', `得到 ${btn.textContent}`);
  check('已移除独立的断开按钮', !realIds.has('disconnect'));
  check('已移除终端按钮', !realIds.has('btnTerm'));
  check('已移除顶部搜索按钮', !realIds.has('btnSearch'));
  check('底部可收起日志面板已提供', realIds.has('log-panel') && realIds.has('log-toggle') && realIds.has('log-body'));
  check('品牌悬停提示与连接详情包含 WebUI 与 CLI 版本', (() => {
    ctx.renderVersionBadge('v1.5.0', 'v1.5.1');
    const tip = els.get('brand').title || '';
    return /WebUI 版本: v1\.5\.0/.test(tip) && /Help CLI 版本: v1\.5\.1/.test(tip) && /WebUI 版本/.test(js);
  })());
  check('自定义中转默认关闭且输入框隐藏', !els.get('customRelay').checked && els.get('server').hidden === true);
  check('打开自定义中转后显示输入框', (() => {
    els.get('customRelay').checked = true;
    els.get('customRelay')._fire('change', {});
    const shown = els.get('server').hidden === false;
    els.get('customRelay').checked = false;
    els.get('customRelay')._fire('change', {});
    return shown && els.get('server').hidden === true;
  })());
  check('升级条提供一键升级按钮与进度条', realIds.has('upgrade-auto') && realIds.has('upgrade-prog') && realIds.has('upgrade-prog-fill'));
  check('升级进度条更新百分比', (() => {
    ctx.setUpgradeMeter(62.4, true);
    return els.get('upgrade-prog').hidden === false && els.get('upgrade-prog-fill').style.width === '62.4%' && els.get('upgrade-prog-pct').textContent === '62%';
  })());
  check('远程桌面已合并已连接与信号胶囊', !realIds.has('deskPill') && realIds.has('deskSig') && realIds.has('deskPillTxt') && realIds.has('deskClock'));
  check('目录树按钮与主题按钮尺寸一致且区分按下/弹起', /#treeToggle\{[^}]*width:30px;height:30px/.test(css) && /#treeToggle svg\{[^}]*width:16px;height:16px/.test(css) && /#treeToggle\[aria-pressed=true\]/.test(css));
  check('底部日志面板支持追加、未读提示与展开清空', (() => {
    els.get('log-panel').classList.add('collapsed');
    ctx.window.__logPanel.append({ seq: 1, time: '10:00:00', source: 'webui', level: 'info', text: '启动完成' });
    const hasBadge = els.get('log-badge').hidden === false && els.get('log-badge').textContent === '1';
    ctx.window.__logPanel.setCollapsed(false);
    const cleared = els.get('log-badge').hidden === true && !ctx.window.__logPanel.isCollapsed();
    ctx.window.__logPanel.setCollapsed(true);
    return hasBadge && cleared;
  })());
  check('decodeToolText 不把 Unix 路径误当 Base64 解码', (
    ctx.decodeToolText('/home/Admin/Desktop\n') === '/home/Admin/Desktop\n' &&
    ctx.decodeToolText('/tmp\n') === '/tmp\n' &&
    ctx.decodeToolText('/home/Admin/桌面\n') === '/home/Admin/桌面\n'
  ));
}

// ---------- 9. 目录菜单搜索与二进制文本试读 ----------
{
  ctx.openSearch('/var/log');
  check('目录菜单搜索预填当前目录', els.get('grepRoot').value === '/var/log', `得到 ${els.get('grepRoot').value}`);
  check('二进制文件提供文本试读入口', /按文本查看/.test(html));
  for (const path of ['photo.png', 'PHOTO.JPG', 'a.jpeg', 'a.gif', 'a.webp', 'a.bmp']) {
    check(`${path} 识别为可预览图片`, ctx.isPreviewableImage(path));
  }
  for (const path of ['a.svg', 'a.txt', 'png.txt', 'a.png.exe']) {
    check(`${path} 不作为图片预览`, !ctx.isPreviewableImage(path));
  }
  check('图片预览使用受鉴权接口', /\/api\/preview\?path=/.test(js));
  check('图片另存为复用预览缓存', /\/api\/preview\?download=1&path=/.test(js));
  check('图片支持滚轮缩放', /\.onwheel=/.test(js) && /applyImageScale/.test(js));
  for (const id of ['fZoomOut', 'fZoomFit', 'fZoomIn', 'fDownload']) {
    check(`图片工具 ${id} 已提供`, realIds.has(id));
  }
  const c=mkEl('zoom-container'),stage=mkEl('zoom-stage'),img=mkEl('zoom-image');
  c.clientWidth=800;c.clientHeight=600;c.getBoundingClientRect=()=>({left:0,top:0,width:800,height:600});img.naturalWidth=1000;img.naturalHeight=500;
  const imageTab={id:'zoom-test',imageContainer:c,imageStage:stage,imageElement:img,imageScale:1};ctx.applyImageScale(imageTab,2);
  check('图片缩放更新实际尺寸', img.style.width==='2000px' && img.style.height==='1000px');
  ctx.downloadPreview('/tmp/photo.png');
  const download=ctx.document.body.children[ctx.document.body.children.length-1];
  check('图片另存为携带 token', /download=1/.test(download.href||'') && /token=test-token-123/.test(download.href||''));
}

// ---------- 10. 旧 share 兼容与升级提示 ----------
{
  check('0.0.5 比 0.0.6 旧', ctx.isVersionOlder('0.0.5', '0.0.6'));
  check('同版本不提示升级', !ctx.isVersionOlder('0.0.6', '0.0.6'));
  check('git distance 可比较', ctx.isVersionOlder('0.0.6', '0.0.6-7-gabcdef'));
  check('Windows 对端识别', ctx.peerHostIsWindows('Administrator@srv Windows 10 amd64'));
  check('主机名含 windows 的 Linux 不算 Windows', !ctx.peerHostIsWindows('u@windows-box kylin amd64'));
  check('只有主机名时不算 Windows', !ctx.peerHostIsWindows('windows'));
  ctx.setUpgradeInfo({ peer_version: '0.0.5', help_version: '0.0.6' });
  check('旧 share 显示升级条', els.get('upgrade-notice').style.display === 'flex');
  check('升级条显示两端版本', /0\.0\.5/.test(els.get('upgrade-msg').textContent) && /0\.0\.6/.test(els.get('upgrade-msg').textContent));
  ctx.setUpgradeInfo({ peer_version: '0.0.6', help_version: '0.0.6' });
  check('同版本隐藏升级条', els.get('upgrade-notice').style.display === 'none');

  const term = els.get('term-log');term.innerHTML='';
  ctx.execEvent({type:'result',result:{stdout:'old stdout',stderr:'old stderr',exit_code:0}},{});
  check('0.0.5 最终响应 stdout 可见', term.children.some((n)=>n.textContent==='old stdout'));
  check('0.0.5 最终响应 stderr 可见', term.children.some((n)=>n.textContent==='old stderr'));
}

// ---------- 11. Linux 默认目录 ----------
{
  const probe = (cwd, argv) => cwd + '\n' + Buffer.from(argv.join('\0') + '\0', 'utf8').toString('base64') + '\n';
  check('Linux 未限制 root 时默认打开 /', ctx.unixStartPathFromProbe(probe('/srv/app', ['/opt/remote', 'share'])) === '/');
  check('Linux 识别绝对 --root', ctx.unixStartPathFromProbe(probe('/srv/app', ['/opt/remote', 'share', '--root', '/data'])) === '/data');
  check('Linux 识别相对 --root', ctx.unixStartPathFromProbe(probe('/srv/app', ['/opt/remote', 'share', '--root=files'])) === '/srv/app/files');
  ctx.fetchDir = async () => [];
  const tree = els.get('tree');tree.innerHTML='';ctx.addDirNode(tree, '/', true, true);
  check('Linux 默认根节点立即展开', tree.children.length === 2 && tree.children[1].style.display === '');
  check('Linux 根节点显示 /', tree.children[0] && tree.children[0].children.some((n) => /\//.test(n.textContent)));
}

// ---------- 12. 连接状态 ----------
{
  ctx.setStatus(true, '已连接');
  check('已连接状态可点击', els.get('status').disabled === false && typeof els.get('status').onclick === 'function');
  els.get('status').onclick({stopPropagation(){}});
  check('点击状态显示详情面板', els.get('conn-info').style.display === 'block');
  check('状态面板请求即时延迟', /\/api\/status/.test(js) && /latency_ms/.test(js));
  check('状态面板区分 P2P 直连 / UDP 中继 / 中继转发', /P2P 直连/.test(js) && /UDP 中继/.test(js) && /中继转发/.test(js));
  els.get('conn-info').style.display='none';
}

// ---------- 13. 终端页常驻 ----------
// 顶部「终端」按钮已移除，终端页若还能关掉就再也开不出来了。
{
  ctx.openTab('file:/tmp/a.txt', 'a.txt', 'file-box', () => {});
  ctx.openTerm();
  const bar = els.get('tabbar');
  const termEl = bar.children.find((d) => d.children[0] && d.children[0].textContent === '终端');
  const fileEl = bar.children.find((d) => d.children[0] && d.children[0].textContent === 'a.txt');
  check('终端页没有关闭叉', !!termEl && termEl.children.length === 1, termEl ? `子节点 ${termEl.children.length} 个` : '没找到终端页');
  check('普通页有关闭叉', !!fileEl && fileEl.children.length === 2, fileEl ? `子节点 ${fileEl.children.length} 个` : '没找到文件页');
  ctx.closeTab('term');
  const still = els.get('tabbar').children.find((d) => d.children[0] && d.children[0].textContent === '终端');
  check('终端页关不掉', !!still);
}

// ---------- 16. 画面尺寸 / 数据量上限 ----------
// 被控端不可信：单边限 16384 挡不住面积（16384x16384 的画布约 1GB），还可能在 width/height
// 里报小尺寸、实际塞一张巨图。净化要按面积封顶、限制数据量，并在解码前读 JPEG 头里的真实尺寸。
{
  const big = ctx.deskSanitize({ width: 16384, height: 16384, data: 'AAAA' });
  check('面积超限的帧被标记拒绝', !!big.bad && big.width === 0 && big.height === 0 && big.data === '');
  const ok = ctx.deskSanitize({ width: 1920, height: 1080, data: 'AAAA' });
  check('正常尺寸的帧不被拒绝', !ok.bad && ok.width === 1920 && ok.height === 1080 && ok.data === 'AAAA');
  const huge = ctx.deskSanitize({ width: 100, height: 100, data: 'A'.repeat(16 * 1024 * 1024 + 4) });
  check('数据量超限的帧被标记拒绝', !!huge.bad && huge.data === '');

  // agent 实际产出的 JPEG（并行条带拼接，含 RST 标记）：48x640
  const real = Uint8Array.from(Buffer.from('/9j/2wCEAA0JCgsKCA0LCgsODg0PEyAVExISEyccHhcgLikxMC4pLSwzOko+MzZGNywtQFdBRkxOUlNSMj5aYVpQYEpRUk8BDg4OExETJhUVJk81LTVPT09PT09PT09PT09PT09PT09PT09PT09PT09PT09PT09PT09PT09PT09PT09PT09PT//AABEIAoAAMAMBIgACEQEDEQH/xAGiAAABBQEBAQEBAQAAAAAAAAAAAQIDBAUGBwgJCgsQAAIBAwMCBAMFBQQEAAABfQECAwAEEQUSITFBBhNRYQcicRQygZGhCCNCscEVUtHwJDNicoIJChYXGBkaJSYnKCkqNDU2Nzg5OkNERUZHSElKU1RVVldYWVpjZGVmZ2hpanN0dXZ3eHl6g4SFhoeIiYqSk5SVlpeYmZqio6Slpqeoqaqys7S1tre4ubrCw8TFxsfIycrS09TV1tfY2drh4uPk5ebn6Onq8fLz9PX29/j5+gEAAwEBAQEBAQEBAQAAAAAAAAECAwQFBgcICQoLEQACAQIEBAMEBwUEBAABAncAAQIDEQQFITEGEkFRB2FxEyIygQgUQpGhscEJIzNS8BVictEKFiQ04SXxFxgZGiYnKCkqNTY3ODk6Q0RFRkdISUpTVFVWV1hZWmNkZWZnaGlqc3R1dnd4eXqCg4SFhoeIiYqSk5SVlpeYmZqio6Slpqeoqaqys7S1tre4ubrCw8TFxsfIycrS09TV1tfY2dri4+Tl5ufo6ery8/T19vf4+fr/3QAEAA//2gAMAwEAAhEDEQA/APMKKKKACiiigAooooAKKKKACiiigAooooAKKKKACiiigAooooAKKKKACiiigAooooAKKKKACiiigAooooA//9DzCiiigAooooAKKKKACiiigAooooAKKKKACiiigAooooAKKKKACiiigAooooAKKKKACiiigAooooAKKKKAP//R8wooooAKKKKACiiigAooooAKKKKACiiigAooooAKKKKACiiigAooooAKKKKACiiigAooooAKKKKACiiigD//0vMKKKKACiiigAooooAKKKKACiiigAooooAKKKKACiiigAooooAKKKKACiiigAooooAKKKKACiiigAooooA//9PzCiiigAooooAKKKKACiiigAooooAKKKKACiiigAooooAKKKKACiiigAooooAKKKKACiiigAooooAKKKKAP//U8wooooAKKKKACiiigAooooAKKKKACiiigAooooAKKKKACiiigAooooAKKKKACiiigAooooAKKKKACiiigD//1fMKKKKACiiigAooooAKKKKACiiigAooooAKKKKACiiigAooooAKKKKACiiigAooooAKKKKACiiigAooooA//9bzCiiigAooooAKKKKACiiigAooooAKKKKACiiigAooooAKKKKACiiigAooooAKKKKACiiigAooooAKKKKAP//Z', 'base64'));
  const sz = ctx.deskJpegSize(real);
  check('从 agent 实际产出的 JPEG 读出真实尺寸', !!sz && sz.w === 48 && sz.h === 640, JSON.stringify(sz));
  check('正常尺寸可解码', ctx.deskFrameOK(sz));
  // 构造：SOI + APP0 + SOF0(40000x40000)
  const bomb = Uint8Array.from([0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x04, 0x00, 0x00,
    0xFF, 0xC0, 0x00, 0x0B, 0x08, 0x9C, 0x40, 0x9C, 0x40, 0x01, 0x01, 0x11, 0x00]);
  const bsz = ctx.deskJpegSize(bomb);
  check('读出 JPEG 头里声明的巨大尺寸', !!bsz && bsz.w === 40000 && bsz.h === 40000, JSON.stringify(bsz));
  check('巨大尺寸拒绝解码', !ctx.deskFrameOK(bsz));
  check('非 JPEG 拒绝解码', !ctx.deskFrameOK(ctx.deskJpegSize(Uint8Array.from([0x89, 0x50, 0x4E, 0x47, 0, 0, 0, 0, 0, 0]))));
  // 接线：帧循环必须先拒绝 bad 帧、先查真实尺寸再 createImageBitmap
  const loop = js.slice(js.indexOf('d=deskSanitize(parseMCP(r.result))'));
  check('帧循环拒绝 bad 帧', /^[^\n]*\n\s*if\(d&&d\.bad\)\{fail=d\.bad;break\}/.test(loop.replace(/\r/g, '')));
  const iOK = loop.indexOf('deskFrameOK(deskJpegSize('), iDec = loop.indexOf('createImageBitmap(');
  check('解码前先检查真实尺寸', iOK > 0 && iDec > iOK);
}

// ---------- 15. 快捷键按钮 ----------
// 桌面页：每个组合键必须在「一次 input 调用」里发完整的 按下…抬起，修饰键才不会卡住；
// 允许操控关闭时不得发送；发送失败要有可见提示。终端页：紧急输入失败（pty_write_blocked）不得被吞掉。
const keysChecks = (async () => {
  const keyOf = (id, darwin) => {
    const it = ctx.deskKeyList.find((x) => x.id === id) || {};
    return darwin && it.darwinKeys ? it.darwinKeys : it.keys;
  };
  const ev = (id, darwin) => JSON.stringify(ctx.deskComboEvents(id, darwin));
  const seq = (...a) => JSON.stringify(a.map(([t, k]) => ({ type: t, key: k })));
  check('Ctrl+C 序列', ev('ctrl-c', false) === seq(['key_down', 'Control'], ['key_down', 'c'], ['key_up', 'c'], ['key_up', 'Control']), ev('ctrl-c', false));
  check('Alt+Tab 序列', ev('alt-tab', false) === seq(['key_down', 'Alt'], ['key_down', 'Tab'], ['key_up', 'Tab'], ['key_up', 'Alt']), ev('alt-tab', false));
  check('Win 键序列', ev('win', false) === seq(['key_down', 'Meta'], ['key_up', 'Meta']), ev('win', false));
  check('Esc 序列', ev('esc', false) === seq(['key_down', 'Escape'], ['key_up', 'Escape']), ev('esc', false));
  check('macOS 对端 Ctrl+V 换成 Cmd(Meta)+V', ev('ctrl-v', true) === seq(['key_down', 'Meta'], ['key_down', 'v'], ['key_up', 'v'], ['key_up', 'Meta']), ev('ctrl-v', true));
  check('macOS 对端 Esc 不变', ev('esc', true) === ev('esc', false));
  check('识别 darwin 对端', ctx.peerHostIsDarwin('alice@mac darwin arm64') === true && ctx.peerHostIsDarwin('darwin-box linux amd64') === false);
  check('默认快捷键不含 Ctrl+Alt+Del，含锁屏', !ctx.deskKeyList.some((x) => x.keys.includes('sas')) && ctx.deskKeyList.some((x) => x.keys[0] === 'lock'));
  check('锁屏走后端 lock 事件（不是注入 Win+L）', ev('lock', false) === JSON.stringify([{ type: 'lock' }]), ev('lock', false));
  check('Win 键可发送（单按/组合都合法）', ctx.deskKeysValid(['Meta']) === '' && ctx.deskKeysValid(['Meta', 'e']) === '' && ctx.deskKeysValid(['MetaRight', 'l']) === '');
  check('只有 Ctrl+Alt+Del 被禁', !!ctx.deskKeysValid(['sas']) && !!ctx.deskKeysValid(['Alt', 'Control', 'Delete']) === false);
  check('组合键校验：无修饰键的普通键被拒', !!ctx.deskKeysValid(['a']) && ctx.deskKeysValid(['Escape']) === '' && ctx.deskKeysValid(['Control', 'Alt', 'Delete']) === '');
  check('SAS 一律拒绝（不再支持作为快捷键）', !!ctx.deskKeysValid(['sas']) && !!ctx.deskKeysValid(['sas', 'a']));
  check('右侧修饰键也算修饰键', ctx.deskKeysValid(['ControlRight', 'c']) === '' && ctx.deskKeysValid(['AltRight', 'Tab']) === '');
  const softRows = ctx.DESK_SOFT_KB;
  const rowUnits = (r) => r.reduce((n, d) => n + (d.gap || d.w || 1), 0);
  check('软键盘为 87 键 TKL 布局且每行 18.5 格', softRows.length === 6 && softRows.every((r) => Math.abs(rowUnits(r) - 18.5) < 1e-9), softRows.map(rowUnits).join(','));
  const softKeys = softRows.flat().filter((d) => d.k);
  check('软键盘共 87 键', softKeys.length === 87, String(softKeys.length));
  check('软键盘含右侧修饰键与导航键', ['ControlRight', 'AltRight', 'MetaRight', 'ContextMenu', 'Insert', 'Home', 'PageUp', 'Delete', 'End', 'PageDown', 'ArrowUp', 'ArrowLeft', 'ArrowDown', 'ArrowRight'].every((k) => softKeys.some((d) => d.k === k)));
  check('Backspace 用紧凑符号占 2 格', softKeys.some((d) => d.k === 'Backspace' && d.l === '⌫' && d.w === 2));
  check('软键盘每行 74 列网格轨道一致', softRows.every((r) => r.reduce((n, d) => n + Math.round((d.gap != null ? d.gap : (d.w || 1)) * 4), 0) === 74));

  const realApi = ctx.api;
  const apiCalls = [];
  let apiReply = { ok: true, result: {} };
  ctx.api = async (path, body) => { apiCalls.push({ path, body }); return apiReply; };
  vm.runInContext('connected=true', ctx);
  const ctl = els.get('deskCtl'), toast = els.get('deskToast');
  ctl.checked = true; toast.textContent = '';
  const ok = await ctx.deskCombo('ctrl-c');
  check('Ctrl+C 只发一次 input 调用且含 4 个事件', ok === true && apiCalls.length === 1 && apiCalls[0].body.tool === 'input' && apiCalls[0].body.args.events.length === 4, JSON.stringify(apiCalls));
  apiCalls.length = 0; ctl.checked = false;
  const off = await ctx.deskCombo('ctrl-c');
  check('关闭「允许操控」时不发送并提示', off === false && apiCalls.length === 0 && /允许操控/.test(toast.textContent), toast.textContent);
  ctx.deskKeysRender();
  const keyBtns = ctx.deskKeyBtns.children;
  const keyBtn = (id) => keyBtns.find((b) => b.dataset.keyId === id);
  check('关闭「允许操控」时按钮禁用', !!keyBtn('ctrl-c') && keyBtn('ctrl-c').disabled === true && keyBtn('win').disabled === true);
  check('工具栏不再有 Ctrl+Alt+Del 按钮、保留锁屏按钮', !Array.from(keyBtns).some((b) => /Ctrl\+Alt\+Del/.test(b.textContent)) && Array.from(keyBtns).some((b) => /锁屏/.test(b.textContent)));
  ctl.checked = true; ctx.deskKeysSync();
  check('开启「允许操控」时按钮可用', keyBtn('ctrl-c').disabled === false);
  apiReply = { ok: false, error: 'desktop_disabled' }; toast.textContent = '';
  const bad = await ctx.deskCombo('alt-tab');
  check('发送失败时 deskToast 可见提示', bad === false && /快捷键发送失败/.test(toast.textContent), toast.textContent);
  ctx.api = realApi;

  // 旧配置里存过 SAS / Win 组合键：读入时应被剔除，不留死按钮。
  const store = vm.runInContext('(()=>{try{return localStorage.getItem(DESK_KEYS_STORE)}catch(e){return null}})()', ctx);
  vm.runInContext("localStorage.setItem(DESK_KEYS_STORE, JSON.stringify([{id:'a',label:'Ctrl+Alt+Del',keys:['sas']},{id:'b',label:'Win+L',keys:['Meta','l']},{id:'c',label:'Ctrl+C',keys:['Control','c']}]))", ctx);
  const pruned = vm.runInContext('deskKeysLoad()', ctx);
  check('旧配置：SAS 项剔除，Win+L 锁屏改成后端 lock', pruned.length === 2 && pruned[0].label === '锁屏' && JSON.stringify(pruned[0].keys) === '["lock"]' && pruned[1].label === 'Ctrl+C', JSON.stringify(pruned));
  await new Promise((r) => setTimeout(r, 0)); // 回写走 setTimeout(...,0)
  const wroteBack = JSON.parse(String(vm.runInContext('localStorage.getItem(DESK_KEYS_STORE)', ctx)));
  check('旧配置改写后回写 localStorage', wroteBack.length === 2 && JSON.stringify(wroteBack[0].keys) === '["lock"]' && !JSON.stringify(wroteBack).includes('sas'), JSON.stringify(wroteBack));
  vm.runInContext('localStorage.setItem(DESK_KEYS_STORE, ' + JSON.stringify(store) + ')', ctx);

  // 终端页：单独加载 pty_term.js
  const ptyEls = new Map(['ptyKeyMsg'].map((id) => [id, mkEl(id)]));
  let reply = { ok: false, error: 'pty_write_blocked: 终端输入被阻塞' };
  const pctx = {
    document: { querySelector: (sel) => ptyEls.get(sel.slice(1)) || null, createElement: () => mkEl('c'), head: mkEl('head'), body: mkEl('body') },
    window: { addEventListener() {} },
    location: { search: '?token=t' }, URLSearchParams, TextEncoder, TextDecoder, btoa, atob, setTimeout, clearTimeout,
    getComputedStyle: () => ({ getPropertyValue: () => '' }),
    fetch: async () => ({ ok: reply.ok, status: reply.ok ? 200 : 502, json: async () => reply }),
  };
  vm.createContext(pctx);
  vm.runInContext(fs.readFileSync(path.join(__dirname, '..', '..', 'internal', 'gui', 'assets', 'pty', 'pty_term.js'), 'utf8'), pctx, { filename: 'pty_term.js' });
  const PT = pctx.window.PtyTerm;
  const res = await PT._sendUrgent(new Uint8Array([3]));
  const msg = ptyEls.get('ptyKeyMsg').textContent;
  check('Ctrl+C 被阻塞时终端页给出可见提示', res === false && /阻塞/.test(msg), msg);
  reply = { ok: true }; ptyEls.get('ptyKeyMsg').textContent = '';
  check('Ctrl+C 成功时不提示', (await PT._sendUrgent(new Uint8Array([3]))) === true && ptyEls.get('ptyKeyMsg').textContent === '');
})();

// ---------- 14. 旧版对端降级 ----------
// PR #4 去掉了「兼容旧版」复选框，改由后端按策略降级：内网/本机中继自动降级，公网中继
// 返回 needs_confirm，必须由用户确认后带 allow_legacy=true 重连（中继可伪造「旧版」诱导降级）。
// 降级成功要把警告亮出来；未确认前前端不得自行重试。
(async () => {
  await keysChecks;
  const calls = [];
  let connectReply = { ok: true, result: {} };
  ctx.fetch = async (p, opts) => {
    const body = JSON.parse(opts.body || '{}');
    calls.push({ path: p, body });
    return { json: async () => (p === '/api/connect' ? connectReply : { ok: true, result: {} }) };
  };
  const term = els.get('term-log');
  const connects = () => calls.filter((c) => c.path === '/api/connect');
  const lastConnect = () => connects().pop();
  const mcpText = (obj) => ({ content: [{ type: 'text', text: JSON.stringify(obj) }] });

  connectReply = { ok: true, result: mcpText({ connected: true, proto_version: '2' }) };
  term.innerHTML = '';
  await ctx.doConnect();
  check('默认连接不允许降级(allow_legacy=false)', !!lastConnect() && lastConnect().body.allow_legacy === false);
  check('谈成 v2 不显示警告', !/\[警告\]/.test(term.innerHTML));

  connectReply = { ok: false, code: 'peer_legacy', needs_confirm: true, reason: '对端是旧版', error: 'connect failed: peer is legacy' };
  term.innerHTML = '';
  const n0 = connects().length;
  await ctx.doConnect();
  check('公网中继遇旧版对端：不自动降级重试', connects().length === n0 + 1);
  check('公网中继遇旧版对端：弹出确认提示', els.get('connToast').dataset.state === undefined
    ? els.get('connToast').className === 'confirm' : els.get('connToast').dataset.state === 'confirm');

  connectReply = { ok: true, fallback: true, result: mcpText({ connected: true, proto_version: '1' }) };
  term.innerHTML = '';
  await ctx.doConnect(true);
  check('用户确认后带 allow_legacy=true', !!lastConnect() && lastConnect().body.allow_legacy === true);
  check('降级成功时终端显示警告', /\[警告\].*兼容模式/.test(term.innerHTML));

  // ---------- 15. 上传期间保护远程桌面流与首帧关键帧恢复 ----------
  const mockBuf = new Uint8Array([1, 2, 3, 4, 5, 6]).buffer;
  const sliced = await ctx.readFileSlice({ slice: (a, b) => ({ arrayBuffer: async () => mockBuf.slice(a, b) }) }, 2, 5);
  check('readFileSlice 优先按块切片读取', sliced.length === 3 && sliced[0] === 3 && sliced[2] === 5, String(Array.from(sliced)));
  const fallbackSliced = await ctx.readFileSlice({ arrayBuffer: async () => mockBuf }, 1, 4);
  check('readFileSlice 兼容无 slice 的对象', fallbackSliced.length === 3 && fallbackSliced[0] === 2 && fallbackSliced[2] === 4, String(Array.from(fallbackSliced)));
  check('桌面上传期间暂停自动降档重开流', /desk\.uploading>0/.test(js) && /desk\.uploading=\(desk\.uploading\|\|0\)\+1/.test(js));
  check('视频流缺失关键帧时带超时自动重开保护', /DESK_WAIT_KEY_MS=5000/.test(js) && /waitKeySince/.test(js));
  check('解码退避窗内跳过关键帧时仍启动超时恢复计时', /performance\.now\(\)<decReadyAt\)\{if\(!waitKeySince\)waitKeySince=decReadyAt;continue\}/.test(js));
  check('桌面上传使用 128 KiB 柔和分块避免打满 P2P 窗口', /const CH=128\*1024;/.test(js));
  {
    vm.runInContext('desk.lastSeq=0;desk.seqGot=0;desk.seqGap=0;', ctx);
    ctx.deskFrameMeta({ seq: 10 });
    ctx.deskFrameMeta({ seq: 11 });
    ctx.deskFrameMeta({ seq: 10 }); // 模拟双通道乱序到达的旧心跳帧
    ctx.deskFrameMeta({ seq: 12 });
    const st = vm.runInContext('({lastSeq:desk.lastSeq,seqGot:desk.seqGot,seqGap:desk.seqGap})', ctx);
    check('乱序旧心跳不倒拨 desk.lastSeq 且不产生虚假 seqGap', st.lastSeq === 12 && st.seqGot === 3 && st.seqGap === 0, JSON.stringify(st));
  }

  // ---------- 16. 命令行模式 Tab 路径补全与 sudo 无 TTY 提示 ----------
  {
    const p1 = ctx.termParseTabToken('dpkg -i com.if', 14);
    check('Tab token 解析普通参数', p1.start === 8 && p1.token === 'com.if' && p1.quote === '', JSON.stringify(p1));
    const p2 = ctx.termParseTabToken('cd "Program Fi', 14);
    check('Tab token 解析带引号参数', p2.start === 3 && p2.token === 'Program Fi' && p2.quote === '"', JSON.stringify(p2));
    const p3 = ctx.termParseTabToken('ls "app"', 8);
    check('Tab token 识别紧贴闭合引号参数', p3.start === 3 && p3.token === 'app' && p3.quote === '"', JSON.stringify(p3));
    const sp1 = ctx.termSplitPathPrefix('~/Des', '/home/Admin', '/home/Admin', false);
    check('Tab 路径拆分支持 Unix ~/', sp1.dirPart === '~/' && sp1.namePrefix === 'Des' && sp1.remoteDir === '/home/Admin/' && sp1.sep === '/', JSON.stringify(sp1));
    const spRoot = ctx.termSplitPathPrefix('~/etc', '/', '/', false);
    check('Tab 路径拆分支持 HOME=/ 展开为 /', spRoot.remoteDir === '/', JSON.stringify(spRoot));
    const sp2 = ctx.termSplitPathPrefix('sub\\fi', 'C:\\Users\\Admin', 'C:\\Users\\Admin', true);
    check('Tab 路径拆分支持 Windows 相对路径', sp2.dirPart === 'sub\\' && sp2.namePrefix === 'fi' && sp2.remoteDir === 'C:\\Users\\Admin\\sub\\' && sp2.sep === '\\', JSON.stringify(sp2));
    const spWinRoot = ctx.termSplitPathPrefix('\\Win', 'C:\\Users\\Admin', 'C:\\Users\\Admin', true);
    check('Tab 路径拆分支持 Windows 盘根相对路径', spWinRoot.remoteDir === 'C:\\', JSON.stringify(spWinRoot));
    const spWinHome = ctx.termSplitPathPrefix('~\\Des', 'D:\\work', 'C:\\Users\\Admin', true);
    check('Tab 路径拆分支持 Windows ~\\', spWinHome.remoteDir === 'C:\\Users\\Admin\\', JSON.stringify(spWinHome));
    check('最长公共前缀（大小写敏感）', ctx.termCommonPrefix(['com.iflytek.a.deb', 'com.iflytek.b.deb'], false) === 'com.iflytek.');
    check('最长公共前缀（Windows 忽略大小写）', ctx.termCommonPrefix(['Program Files', 'programdata'], true) === 'Program');

    // 模拟端到端补全：唯一文件 / 唯一目录 / 带空格目录引号闭合 / 已有右引号不重复 / 多候选
    vm.runInContext('connected=true;termRunning=false;remoteOS="unix";termCwd="/home/Admin";termHome="/home/Admin";', ctx);
    let mockEntries = [];
    ctx.fetch = async (p, opts) => {
      const body = JSON.parse(opts.body || '{}');
      if (p === '/api/call' && body.tool === 'list_dir') {
        return { json: async () => ({ ok: true, result: mcpText({ entries: mockEntries }) }) };
      }
      return { json: async () => ({ ok: true, result: {} }) };
    };
    const tinp = els.get('termInput');
    let lastRange = null;
    tinp.setSelectionRange = (a, b) => { lastRange = [a, b]; tinp.selectionStart = a; tinp.selectionEnd = b; };

    // 1) 唯一文件匹配：补全文件名并带空格
    mockEntries = [{ name: 'com.iflytek.teaching_1.0.deb', kind: 'file' }, { name: 'other.txt', kind: 'file' }];
    tinp.value = 'sudo dpkg -i com.if';
    tinp.selectionStart = tinp.selectionEnd = tinp.value.length;
    await ctx.termTabComplete();
    check('Tab 唯一文件补全成功', tinp.value === 'sudo dpkg -i com.iflytek.teaching_1.0.deb ', tinp.value);

    // 2) 唯一目录匹配：末尾补 / 且不加空格，便于继续按 Tab 进入子目录
    mockEntries = [{ name: 'Desktop', kind: 'dir' }, { name: 'Documents', kind: 'dir' }];
    tinp.value = 'cd Des';
    tinp.selectionStart = tinp.selectionEnd = tinp.value.length;
    await ctx.termTabComplete();
    check('Tab 唯一目录补全末尾带 /', tinp.value === 'cd Desktop/', tinp.value);

    // 3) 带空格目录：成对闭合引号且光标停在右引号之前，回车可直接执行、再按 Tab 可继续补全
    mockEntries = [{ name: 'My Folder', kind: 'dir' }];
    tinp.value = 'cd My';
    tinp.selectionStart = tinp.selectionEnd = tinp.value.length;
    await ctx.termTabComplete();
    check('Tab 带空格目录生成成对引号且光标在右引号内', tinp.value === 'cd "My Folder/"' && lastRange && lastRange[0] === tinp.value.length - 1, `${tinp.value} @ ${JSON.stringify(lastRange)}`);

    // 4) 已闭合引号内补全文件：不产生重复右引号
    mockEntries = [{ name: 'hello world.txt', kind: 'file' }];
    tinp.value = 'cat "hello wo"';
    tinp.selectionStart = tinp.selectionEnd = 13;
    await ctx.termTabComplete();
    check('Tab 已闭合引号内补全不重复右引号', tinp.value === 'cat "hello world.txt" ', tinp.value);

    // 5) 多候选：第一次补公共前缀，第二次打印候选清单
    mockEntries = [{ name: 'app_v1.deb', kind: 'file' }, { name: 'app_v2.deb', kind: 'file' }];
    tinp.value = 'ls a';
    tinp.selectionStart = tinp.selectionEnd = tinp.value.length;
    await ctx.termTabComplete();
    check('Tab 多候选先补全公共前缀', tinp.value === 'ls app_v', tinp.value);
    term.innerHTML = '';
    tinp.selectionStart = tinp.selectionEnd = tinp.value.length;
    await ctx.termTabComplete();
    check('Tab 公共前缀已齐时列出候选清单', /app_v1\.deb/.test(term.innerHTML) && /app_v2\.deb/.test(term.innerHTML), term.innerHTML);

    // 6) keydown 必须拦截 Tab 默认切换焦点行为（用 shiftKey=true 避免触发悬空异步请求）
    let prevented = false;
    tinp.value = '';
    tinp.selectionStart = tinp.selectionEnd = 0;
    tinp._fire('keydown', { key: 'Tab', ctrlKey: false, altKey: false, metaKey: false, shiftKey: true, isComposing: false, preventDefault() { prevented = true; } });
    check('终端输入框按 Tab 阻止浏览器切焦点', prevented === true);

    // 7) sudo 无 TTY 失败时自动提示 echo <密码> | sudo -S（含跨 chunk 切分）
    term.innerHTML = '';
    const decs = { stdout: ctx.makeDecoder(), stderr: ctx.makeDecoder() };
    ctx.execEvent({ type: 'chunk', stream: 'stderr', data: Buffer.from('sudo: ').toString('base64') }, decs);
    ctx.execEvent({ type: 'chunk', stream: 'stderr', data: Buffer.from('no tty present and no askpass program specified\n').toString('base64') }, decs);
    ctx.execEvent({ type: 'result', result: mcpText({ exit_code: 1 }) }, decs);
    check('sudo 无 TTY 跨 chunk 失败时提示改用 sudo -S', /sudo -S/.test(term.innerHTML) && /--allow-pty/.test(term.innerHTML), term.innerHTML);
  }

  // ---------- 17. 未连接状态也可点开连接状态面板查看本端版本 ----------
  {
    ctx.setStatus(false, '未连接');
    check('未连接状态按钮仍可点击', els.get('status').disabled === false && !/<button id="status"[^>]*disabled/.test(html));
    ctx.fetch = async (p) => {
      if (String(p).startsWith('/api/status')) {
        return { json: async () => ({ ok: false, connected: false, webui_version: 'v1.9.1', cli_version: 'v1.9.1' }) };
      }
      return { json: async () => ({ ok: true }) };
    };
    await ctx.showConnectionInfo();
    const infoHtml = els.get('conn-info').innerHTML;
    check('未连接面板展示本端 WebUI/Help 版本与占位符', els.get('conn-info').style.display === 'block'
      && /未连接/.test(infoHtml) && /v1\.9\.1/.test(infoHtml) && /—/.test(infoHtml), infoHtml);
    els.get('conn-info').style.display = 'none';
  }

  // ---------- 18. 60fps H.264/HEVC codec level 与 Main/High profile 排序 ----------
  {
    const h264_1080_60 = ctx.deskH264CodecStrings(1920, 60);
    const h264_4k_60 = ctx.deskH264CodecStrings(3840, 60);
    const h264_720_60 = ctx.deskH264CodecStrings(1280, 60);
    const hevc_1080_60 = ctx.deskHEVCCodecStrings(1920, 60);
    const hevc_1080_30 = ctx.deskHEVCCodecStrings(1920, 30);
    check('H.264 1080p60 优先 Main 4.2 (avc1.4D402A) 且备选 High', h264_1080_60[0] === 'avc1.4D402A' && h264_1080_60[1] === 'avc1.64002A', JSON.stringify(h264_1080_60));
    check('H.264 4K60 升档至 Level 5.2 (avc1.4D4034)', h264_4k_60[0] === 'avc1.4D4034', JSON.stringify(h264_4k_60));
    check('H.264 720p60 升档至 Level 3.2 (avc1.4D4020)', h264_720_60[0] === 'avc1.4D4020', JSON.stringify(h264_720_60));
    check('HEVC 1080p60 升档至 L123 且优先 hev1', hevc_1080_60[0] === 'hev1.1.6.L123.B0', JSON.stringify(hevc_1080_60));
    check('HEVC 1080p30 保持 L120 且优先 hev1', hevc_1080_30[0] === 'hev1.1.6.L120.B0', JSON.stringify(hevc_1080_30));
  }

  console.log(failed ? `\n${failed} 项失败` : '\n全部通过');
  process.exit(failed ? 1 : 0);
})().catch((e) => {
  check('旧版对端降级', false, `${e.name}: ${e.message}`);
  console.log(`\n${failed} 项失败`);
  process.exit(1);
});
