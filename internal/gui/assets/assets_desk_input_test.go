package assets

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestWebAssetsDeskInputUnknown 锁定「结果未知」的处理口径：
// 输入超时不再原样显示英文 context deadline exceeded，也不丢弃排队中还没发的按键。
func TestWebAssetsDeskInputUnknown(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node 不可用，跳过页面级 JS 验证")
	}
	var blocks []string
	for _, m := range regexp.MustCompile(`(?s)<script>(.*?)</script>`).FindAllStringSubmatch(string(IndexHTML), -1) {
		blocks = append(blocks, m[1])
	}
	if len(blocks) == 0 {
		t.Fatal("IndexHTML 中未找到 script 块")
	}
	var src strings.Builder
	for _, b := range blocks {
		src.WriteString(b)
		src.WriteString("\n;\n")
	}
	src.WriteString(`
globalThis.__desk = typeof desk !== 'undefined' ? desk : null;
globalThis.__deskErrText = typeof deskErrText !== 'undefined' ? deskErrText : null;
globalThis.__deskInputUnknown = typeof deskInputUnknown !== 'undefined' ? deskInputUnknown : null;
globalThis.__deskFlush = typeof deskFlush !== 'undefined' ? deskFlush : null;
globalThis.__deskLevelNext = typeof deskLevelNext !== 'undefined' ? deskLevelNext : null;
globalThis.__setPeerHandshakeReadOnly = typeof setPeerHandshakeReadOnly !== 'undefined' ? setPeerHandshakeReadOnly : null;
globalThis.__resetRemoteState = typeof resetRemoteState !== 'undefined' ? resetRemoteState : null;
globalThis.__rtcDirect = typeof rtcDirect !== 'undefined' ? rtcDirect : null;
globalThis.__rtcHandleBinaryChunk = typeof rtcHandleBinaryChunk !== 'undefined' ? rtcHandleBinaryChunk : null;
globalThis.__deskRefreshHzCap = typeof deskRefreshHzCap !== 'undefined' ? deskRefreshHzCap : null;
globalThis.__setPeer = function (h) { peerHost = h; connected = true; };
`)

	var harness strings.Builder
	blkJSON, err := json.Marshal(src.String())
	if err != nil {
		t.Fatalf("序列化 script 块失败: %v", err)
	}
	harness.WriteString(harnessStubPrefix)
	harness.WriteString("const SRC = ")
	harness.Write(blkJSON)
	harness.WriteString(";\n")
	harness.WriteString(deskInputDriver)

	f := filepath.Join(t.TempDir(), "desk_input_harness.mjs")
	if err := os.WriteFile(f, []byte(harness.String()), 0o600); err != nil {
		t.Fatalf("写 harness 失败: %v", err)
	}
	if out, err := exec.Command(node, f).CombinedOutput(); err != nil {
		t.Fatalf("输入错误口径验证失败:\n%s\n%v", string(out), err)
	}
}

const deskInputDriver = `
// 页面脚本大量 $('#id') 取元素；harness 默认的 makeEl 每次调用返回新对象，
// 这里换成按选择器复用同一份可写的假元素，才能读到 style/toast 等副作用。
const els = new Map();
const fakeEl = () => ({ style: {}, value: '', checked: true, textContent: '', innerHTML: '', hidden: false, dataset: {}, children: [], classList: { add() {}, remove() {}, toggle() {} }, addEventListener() {}, removeEventListener() {}, appendChild() {}, removeChild() {}, insertBefore() {}, setAttribute() {}, getAttribute() { return null; }, focus() {}, click() {}, querySelector() { return null; }, querySelectorAll() { return []; }, getBoundingClientRect() { return { left: 0, top: 0, width: 100, height: 100 }; } });
document.querySelector = (s) => { if (!els.has(s)) els.set(s, fakeEl()); return els.get(s); };
const q = (s) => document.querySelector(s);
const f = path.join(os.tmpdir(), 'ra_din_' + process.pid + '.mjs');
writeFileSync(f, SRC);
try { await import(pathToFileURL(f).href); }
catch (e) { say('FAIL: script 顶层执行失败 → ' + e.constructor.name + ': ' + e.message); process.exit(1); }

let fail = 0;
const need = (cond, msg) => { if (!cond) { say('FAIL: ' + msg); fail = 1; } };
globalThis.__setPeer('alice@workstation Windows 11 amd64');

// 1) 分类：只有超时算「结果未知」；连接级失败必须明确提示，对端明确拒绝也不是。
for (const s of ['context deadline exceeded', 'deadline_exceeded: tool input', 'TypeError: Failed to fetch', 'AbortError: The user aborted a request.']) {
  need(globalThis.__deskInputUnknown(s) === true, '超时/本机请求失败应识别为结果未知: ' + s);
}
for (const s of ['tunnel_lost: no response within deadline', 'mcp process exited', 'not_connected: 隧道已断开', 'context canceled', 'desktop_disabled: 未开启', 'invalid args: events[0] (move) failed after 0 applied']) {
  need(globalThis.__deskInputUnknown(s) === false, '不应识别为结果未知: ' + s);
}

// 2) 文案：不得把英文 context deadline exceeded 原样甩给用户。
const t1 = globalThis.__deskErrText('context deadline exceeded');
need(t1.indexOf('准时') < 0 && t1.indexOf('响应较慢') >= 0, '超时应给中文提示，实际: ' + t1);
need(globalThis.__deskErrText('desktop_disabled: x').indexOf('enable-desktop') >= 0, '未启用桌面提示被破坏');
const t2 = globalThis.__deskErrText('tunnel_lost: 隧道已断开');
need(t2.indexOf('tunnel_lost') < 0 && t2.indexOf('连接已断开') >= 0, '连接级失败应给中文提示，实际: ' + t2);

// 2b) 推流档位：连续两窗同向才调；极慢一步降到 2；恢复要两窗达标才升回一档。
const LN = globalThis.__deskLevelNext;
const step = (lv, fps, down, up) => LN(lv, fps, 30, down, up);
let r = step(0, 10, 0, 0);
need(r.level === 0 && r.downStreak === 1, '单窗偏慢不应立即降档: ' + JSON.stringify(r));
r = step(0, 10, r.downStreak, r.upStreak);
need(r.level === 1, '连续两窗偏慢应降一档: ' + JSON.stringify(r));
r = step(0, 3, 0, 0);
r = step(0, 3, r.downStreak, r.upStreak);
need(r.level === 2, '极慢（低于目标三成）应一步降到最低档: ' + JSON.stringify(r));
r = step(2, 28, 0, 0);
need(r.level === 2 && r.upStreak === 1, '单窗达标不应立即升档: ' + JSON.stringify(r));
r = step(2, 28, r.downStreak, r.upStreak);
need(r.level === 1, '连续两窗达标应从很慢档升回一档: ' + JSON.stringify(r));
r = step(1, 28, 0, 0);
r = step(1, 28, r.downStreak, r.upStreak);
need(r.level === 0, '一档连续两窗达标应升回好档: ' + JSON.stringify(r));
r = step(0, 5, 0, 0);
r = step(0, 5, r.downStreak, r.upStreak);
need(r.level === 2, '从好档遇极慢应一次降到 2: ' + JSON.stringify(r));
r = step(2, 5, 0, 0);
r = step(2, 5, r.downStreak, r.upStreak);
need(r.level === 2, '已是最低档不会再降: ' + JSON.stringify(r));

const desk = globalThis.__desk;
const resetToast = () => { q('#deskToast').style.display = 'none'; q('#deskToast').textContent = ''; };
const toastShown = () => q('#deskToast').style.display === 'block';

// 3) deskFlush：结果未知时不清空排队按键。
let calls = [];
globalThis.fetch = async (p, opts) => {
  let body = {};
  try { body = JSON.parse(opts.body); } catch {}
  if (p === '/api/desktop/input') { calls.push(body); return { ok: true, json: async () => ({ ok: false, error: 'context deadline exceeded' }) }; }
  return { ok: true, json: async () => ({ ok: true }) };
};
resetToast();
desk.queue.length = 0;
desk.queue.push({ type: 'move', x: 0.1, y: 0.1 }, { type: 'key_down', key: 'b' }, { type: 'key_up', key: 'b' }, { type: 'key_down', key: 'c' }, { type: 'key_up', key: 'c' });
await globalThis.__deskFlush();
const sent = calls.length ? calls[0].events : [];
const keyDowns = sent.filter(e => e.type === 'key_down').length;
need(keyDowns === 2, '结果未知不得丢掉排队中的按键，首批应含 2 个 key_down，实际: ' + keyDowns + ' / ' + JSON.stringify(sent));
// 批内已成对的 b、c 不要再补抬起（多余的 up 在修饰键/拖拽场景会误放），队列里只该有挪到队首的那批。
need(desk.queue.length === 0, '批内已配对完毕时不应补抬起，实际队列: ' + JSON.stringify(desk.queue));

// 3b) 只补「按下了却没能抬起」的键，且排在之后新按下的键之前。
calls = [];
desk.queue.length = 0;
desk.queue.push({ type: 'key_down', key: 'a' }, { type: 'key_down', key: 'Shift' });
await globalThis.__deskFlush();
const ups = desk.queue.filter(e => e.type === 'key_up').map(e => e.key);
need(ups.length === 2 && desk.queue.length === 2, '应只给仍按住的 a/Shift 补抬起，实际队列: ' + JSON.stringify(desk.queue));
desk.queue.push({ type: 'key_down', key: 'd' });
await globalThis.__deskFlush();
const second = calls.length > 1 ? calls[1].events : [];
need(second.findIndex(e => e.type === 'key_down' && e.key === 'd') > second.findIndex(e => e.type === 'key_up'), '新按键必须排在补的抬起之后');
need(!toastShown(), '结果未知不应弹错误 toast');

// 4) 确定失败：弹提示并清掉未发的按键（已发批次不在队列里，无需保留）。
globalThis.fetch = async (p, opts) => {
  if (p === '/api/desktop/input') return { ok: true, json: async () => ({ ok: false, error: 'desktop_disabled: 未开启' }) };
  return { ok: true, json: async () => ({ ok: true }) };
};
resetToast();
desk.queue.length = 0;
desk.queue.push({ type: 'key_down', key: 'x' }, { type: 'key_up', key: 'x' }, { type: 'key_down', key: 'y' });
await globalThis.__deskFlush();
need(toastShown() && q('#deskToast').textContent.indexOf('enable-desktop') >= 0, '确定失败应弹中文提示');
need(desk.queue.length === 0, '确定失败应停发并清掉未发的按键，实际: ' + JSON.stringify(desk.queue));

// 5) ok 响应里的 notice：只提示，不影响继续发送后续批次。
let n = 0;
globalThis.fetch = async (p, opts) => {
  n++;
  if (p === '/api/desktop/input') return { ok: true, json: async () => (n === 1 ? { ok: true, notice: 'desktop_disabled: late' } : { ok: true }) };
  return { ok: true, json: async () => ({ ok: true }) };
};
resetToast();
desk.queue.length = 0;
for (let i = 0; i < 150; i++) desk.queue.push(i % 2 ? { type: 'key_up', key: 'm' } : { type: 'key_down', key: 'm' });
await globalThis.__deskFlush();
need(toastShown(), 'notice 应弹提示');
need(n === 2, 'notice 不影响继续发送后续批次，实际发送 ' + n + ' 批');
need(desk.queue.length === 0, 'notice 不应改动队列，实际: ' + JSON.stringify(desk.queue));

// 6) 连接级失败（ok:false + conn_lost）：提示中文并停发，未发按键不再发。
globalThis.fetch = async (p, opts) => {
  if (p === '/api/desktop/input') return { ok: true, json: async () => ({ ok: false, error: 'not_connected: 隧道已断开', conn_lost: true }) };
  return { ok: true, json: async () => ({ ok: true }) };
};
resetToast();
desk.queue.length = 0;
desk.queue.push({ type: 'key_down', key: 'z' }, { type: 'key_up', key: 'z' }, { type: 'key_down', key: 'w' });
await globalThis.__deskFlush();
need(toastShown() && q('#deskToast').textContent.indexOf('连接已断开') >= 0, 'conn_lost 应弹连接已断开提示');
need(desk.queue.length === 0, '连接已断时应停发后续按键，实际: ' + JSON.stringify(desk.queue));

// 6b) conn_lost 优先于文案匹配：后端把失败文案改成不带关键字时，也不能当成「结果未知」继续发。
globalThis.fetch = async (p, opts) => {
  if (p === '/api/desktop/input') return { ok: true, json: async () => ({ ok: false, error: 'some new wording', conn_lost: true }) };
  return { ok: true, json: async () => ({ ok: true }) };
};
resetToast();
desk.queue.length = 0;
desk.queue.push({ type: 'key_down', key: 'q' }, { type: 'key_up', key: 'q' }, { type: 'key_down', key: 'r' });
await globalThis.__deskFlush();
need(toastShown(), '带 conn_lost 的失败应弹提示');
need(desk.queue.length === 0, '带 conn_lost 时应停发，不依赖文案匹配，实际: ' + JSON.stringify(desk.queue));

// 7) 对端无操控权限（如手机未开启无障碍）：握手阶段与运行期 desktop_readonly 均必须禁用并取消勾选 #deskCtl。
const ctl = q('#deskCtl');
ctl.checked = true;
ctl.disabled = false;
ctl.parentElement = { title: '' };
globalThis.__setPeerHandshakeReadOnly(true);
need(ctl.checked === false && ctl.disabled === true, '握手 desktop_readonly=true 时必须取消勾选并禁用 #deskCtl');
globalThis.__setPeerHandshakeReadOnly(false);
need(ctl.disabled === false && ctl.checked === true, '恢复支持操控的对端时应重新启用 #deskCtl');

globalThis.fetch = async (p, opts) => {
  if (p === '/api/desktop/input') return { ok: true, json: async () => ({ ok: false, error: 'permission denied: desktop_readonly 手机端未开启无障碍远程触控（当前仅支持看屏）' }) };
  return { ok: true, json: async () => ({ ok: true }) };
};
resetToast();
desk.queue.length = 0;
desk.queue.push({ type: 'down', x: 0.5, y: 0.5, button: 'left' }, { type: 'up', x: 0.5, y: 0.5, button: 'left' });
await globalThis.__deskFlush();
need(ctl.checked === false && ctl.disabled === true, '运行期收到 desktop_readonly 必须取消勾选并禁用 #deskCtl');
need(toastShown() && q('#deskToast').textContent.indexOf('无障碍') >= 0, 'desktop_readonly 应给出中文只看提示');
need(desk.queue.length === 0, 'desktop_readonly 应清空队列且不重试，实际: ' + JSON.stringify(desk.queue));
globalThis.__setPeerHandshakeReadOnly(false);
need(ctl.disabled === true, '运行期锁定只读后，状态轮询 desktop_readonly=false 不应误解锁 #deskCtl');
globalThis.__resetRemoteState();
need(ctl.disabled === false && ctl.checked === true, '断开重置后应恢复 #deskCtl 可用状态');

// 8) WebRTC 分片重组（含 sid 过滤与异常边界）与 60fps 帧率上限解锁：两片分包应精准拼出 [4B len][payload]。
const rtc = globalThis.__rtcDirect;
const pushed = [];
rtc.sink = { push(b) { pushed.push(b); }, close() {}, fail() {} };
rtc.reasm = null;
rtc.activeSid = 3;
const mkChunk = (sid, fid, idx, total, body, magic = 0x52) => {
  const out = new Uint8Array(13 + body.length);
  const dv = new DataView(out.buffer);
  out[0] = magic;
  dv.setUint32(1, sid, false);
  dv.setUint32(5, fid, false);
  dv.setUint16(9, idx, false);
  dv.setUint16(11, total, false);
  out.set(body, 13);
  return out.buffer;
};
// 异常分片：错误 magic / 错误 sid / total=0 / idx>=total / total>2048 均应忽略
globalThis.__rtcHandleBinaryChunk(mkChunk(3, 1, 0, 1, new Uint8Array([1]), 0x00));
globalThis.__rtcHandleBinaryChunk(mkChunk(2, 1, 0, 1, new Uint8Array([1]))); // 旧流 sid=2
globalThis.__rtcHandleBinaryChunk(mkChunk(0, 1, 0, 1, new Uint8Array([1]))); // sid=0
globalThis.__rtcHandleBinaryChunk(mkChunk(3, 1, 0, 0, new Uint8Array([1])));
globalThis.__rtcHandleBinaryChunk(mkChunk(3, 1, 2, 2, new Uint8Array([1])));
globalThis.__rtcHandleBinaryChunk(mkChunk(3, 1, 0, 2049, new Uint8Array([1])));
need(pushed.length === 0, '异常或旧 sid 分片不得投递');

// 半帧切换 fid 应丢弃不完整旧帧，且重复分片应幂等去重
globalThis.__rtcHandleBinaryChunk(mkChunk(3, 6, 0, 2, new Uint8Array([9, 9])));
globalThis.__rtcHandleBinaryChunk(mkChunk(3, 7, 0, 2, new Uint8Array([0x52, 0x41, 0x54, 0x46])));
globalThis.__rtcHandleBinaryChunk(mkChunk(3, 7, 0, 2, new Uint8Array([0x52, 0x41, 0x54, 0x46]))); // 重复分片
need(pushed.length === 0, '未收齐分片前不得提前投递');
globalThis.__rtcHandleBinaryChunk(mkChunk(3, 7, 1, 2, new Uint8Array([1, 2, 3])));
need(pushed.length === 1 && pushed[0].byteLength === 11, '收齐两片后应拼出 4+7=11 字节帧，实际: ' + (pushed[0] && pushed[0].byteLength));
need(new DataView(pushed[0].buffer).getUint32(0, false) === 7, '前 4 字节长度头应为 7');
rtc.sink = null;
rtc.activeSid = 0;
rtc.open = false;
need(globalThis.__deskRefreshHzCap() === 30, '未开 WebRTC 且无数据报时自动帧率上限应为 30');
rtc.open = true;
need(globalThis.__deskRefreshHzCap() === 60, '开启 WebRTC 直连后自动帧率上限应解锁至 60');
rtc.open = false;

if (fail) process.exit(1);
say('DESK INPUT OK');
process.exit(0);
`
