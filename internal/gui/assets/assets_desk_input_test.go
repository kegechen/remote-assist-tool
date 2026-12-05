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

// 1) 分类：超时 / 隧道断开是「结果未知」，对端明确拒绝不是。
for (const s of ['context deadline exceeded', 'tunnel_lost: no response within deadline', 'deadline_exceeded: tool input', 'mcp process exited', 'not_connected: 隧道已断开']) {
  need(globalThis.__deskInputUnknown(s) === true, '结果未知应识别: ' + s);
}
for (const s of ['desktop_disabled: 未开启', 'invalid args: events[0] (move) failed after 0 applied']) {
  need(globalThis.__deskInputUnknown(s) === false, '确定失败不应识别为结果未知: ' + s);
}

// 2) 文案：不得把英文 context deadline exceeded 原样甩给用户。
const t1 = globalThis.__deskErrText('context deadline exceeded');
need(t1.indexOf('准时') < 0 && t1.indexOf('响应较慢') >= 0, '超时应给中文提示，实际: ' + t1);
need(globalThis.__deskErrText('desktop_disabled: x').indexOf('enable-desktop') >= 0, '未启用桌面提示被破坏');

// 3) deskFlush：结果未知时不清空排队按键。
const calls = [];
globalThis.fetch = async (p, opts) => {
  let body = {};
  try { body = JSON.parse(opts.body); } catch {}
  if (p === '/api/desktop/input') { calls.push(body); return { ok: true, json: async () => ({ ok: false, error: 'context deadline exceeded' }) }; }
  return { ok: true, json: async () => ({ ok: true }) };
};
const desk = globalThis.__desk;
desk.queue.length = 0;
desk.queue.push({ type: 'move', x: 0.1, y: 0.1 }, { type: 'key_down', key: 'b' }, { type: 'key_up', key: 'b' }, { type: 'key_down', key: 'c' }, { type: 'key_up', key: 'c' });
await globalThis.__deskFlush();
const sent = calls.length ? calls[0].events : [];
const keyDowns = sent.filter(e => e.type === 'key_down').length;
need(keyDowns === 2, '结果未知不得丢掉排队中的按键，首批应含 2 个 key_down，实际: ' + keyDowns + ' / ' + JSON.stringify(sent));
// 首批里没拿到确认的按键，要补一个抬起，避免远端卡键（b、c 各一个）；
// 抬起必须排在队首、先于之后新按下的键，否则迟到的 up 会把用户新按的键放掉。
const ups = desk.queue.filter(e => e.type === 'key_up').map(e => e.key);
need(ups.length >= 2 && desk.queue[0].type === 'key_up', '结果未知时应把抬起插在队首，实际队列: ' + JSON.stringify(desk.queue));
desk.queue.push({ type: 'key_down', key: 'd' });
await globalThis.__deskFlush();
const second = calls.length > 1 ? calls[1].events : [];
need(second.findIndex(e => e.type === 'key_down' && e.key === 'd') > second.findIndex(e => e.type === 'key_up'), '新按键必须排在补的抬起之后');
need(q('#deskToast').style.display !== 'block', '结果未知不应弹错误 toast');

// 4) 确定失败：仍要弹提示并清掉未发的按键（与旧行为一致）。
globalThis.fetch = async (p, opts) => {
  if (p === '/api/desktop/input') return { ok: true, json: async () => ({ ok: false, error: 'desktop_disabled: 未开启' }) };
  return { ok: true, json: async () => ({ ok: true }) };
};
desk.queue.length = 0;
desk.queue.push({ type: 'key_down', key: 'x' }, { type: 'key_up', key: 'x' });
await globalThis.__deskFlush();
need(q('#deskToast').style.display === 'block', '确定失败应弹提示');

if (fail) process.exit(1);
say('DESK INPUT OK');
process.exit(0);
`
