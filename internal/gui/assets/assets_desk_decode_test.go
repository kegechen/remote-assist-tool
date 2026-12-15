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

// TestWebAssetsDeskDecodeRecover 锁定「解码自愈」的控制流：单个解码器出错不再立刻重开整条流、
// 也不再永久禁用该 codec，而是关掉解码器、退避后等下一个关键帧重建；成功出画会清零失败计数
// （偶发抖动不会累积成判废）；连续失败到阈值才回落到换 codec 的原有路径。
// 这里在 node 里执行真实页面脚本，注入脚本化的 fake VideoDecoder 与可手动投递帧的二进制流，
// 驱动 deskStart → deskRunBinaryStream。
func TestWebAssetsDeskDecodeRecover(t *testing.T) {
	runDeskHarness(t, "desk_decode_harness.mjs", deskDecodeDriver)
}

// TestWebAssetsDeskDecodeWatchdog 单独覆盖看门狗：它只在「退避重建后已喂进关键帧」时起，
// 到时没出画才记一次失败；后台标签页/最小化窗口时定时器会被浏览器节流，不能据此判失败。
func TestWebAssetsDeskDecodeWatchdog(t *testing.T) {
	runDeskHarness(t, "desk_watch_harness.mjs", deskDecodeWatchdogDriver)
}

// TestWebAssetsDeskDecodeWatchdogHidden 单独覆盖「后台标签页」分支：看门狗到点时若
// document.hidden===true，不能记失败（浏览器会节流定时器、推迟 WebCodecs 输出），而应
// 重新起表顺延。否则用户切走后，静止画面的正常解码会被反复误判，把好 codec 误判废。
func TestWebAssetsDeskDecodeWatchdogHidden(t *testing.T) {
	runDeskHarness(t, "desk_watch_hidden_harness.mjs", deskDecodeWatchdogHiddenDriver)
}

// runDeskHarness 抽出两个解码用例共用的准备：把页面 script 块拼成 SRC、尾注暴露模块作用域符号、
// 交给 node 执行驱动脚本。
func runDeskHarness(t *testing.T, name, driver string) {
	t.Helper()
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
	// 尾注把模块作用域里的变量/函数暴露给驱动脚本：import() 出来的页面脚本有自己的模块作用域，
	// 驱动脚本里直接写 activeTab/desk 是访问不到的。
	src.WriteString(`
globalThis.__desk = desk;
globalThis.__deskStart = deskStart;
globalThis.__deskDecodeBackoff = deskDecodeBackoff;
globalThis.__DESK_CODEC_H265 = DESK_CODEC_H265;
globalThis.__DESK_FLAG_KEY = DESK_FLAG_KEY;
globalThis.__setPeer = function (h) { peerHost = h; connected = true; };
globalThis.__setDeskTab = function () { activeTab = 'desk'; };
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
	harness.WriteString(driver)

	tmpDir := t.TempDir()
	f := filepath.Join(tmpDir, name)
	if err := os.WriteFile(f, []byte(harness.String()), 0o600); err != nil {
		t.Fatalf("写 harness 失败: %v", err)
	}
	cmd := exec.Command(node, f)
	cmd.Env = append(os.Environ(), "TZ=UTC", "RA_TMP_DIR="+tmpDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("页面级验证失败:\n%s\n%v", string(out), err)
	}
	t.Logf("页面级验证输出:\n%s", string(out))
}

const deskDecodeDriver = `
const f = path.join(process.env.RA_TMP_DIR || os.tmpdir(), 'ra_dec_' + process.pid + '.mjs');
writeFileSync(f, SRC);
try { await import(pathToFileURL(f).href); }
catch (e) { say('FAIL: script 顶层执行失败 → ' + e.constructor.name + ': ' + e.message); process.exit(1); }

let fail = 0;
const need = (cond, msg) => { if (!cond) { say('FAIL: ' + msg); fail = 1; } };
const sleep = ms => new Promise(r => setTimeout(r, ms));

// ---- 纯函数边界 ----
const B = globalThis.__deskDecodeBackoff;
need(B(0) === 0, '0 次失败不该退避，实际 ' + B(0));
need(B(1) === 1000, '第 1 次失败退避 1s，实际 ' + B(1));
need(B(2) === 2000, '第 2 次失败退避 2s，实际 ' + B(2));
need(B(3) === -1, '第 3 次失败应判该 codec 不可用（-1），实际 ' + B(3));
need(B(9) === -1, '超过阈值一律 -1，实际 ' + B(9));

// ---- 可控二进制帧流 ----
const HDR = 36;
function frame(codec, flags, seq, payloadLen) {
  const buf = new Uint8Array(HDR + payloadLen);
  buf[0] = 82; buf[1] = 65; buf[2] = 84; buf[3] = 70; // "RATF"
  buf[4] = 1; buf[5] = codec; buf[6] = flags; buf[7] = 1;
  const dv = new DataView(buf.buffer);
  dv.setUint32(8, 0, false); dv.setUint32(12, seq >>> 0, false);
  dv.setUint16(16, 1280, false); dv.setUint16(18, 720, false);
  dv.setUint16(24, 1280, false); dv.setUint16(26, 720, false);
  dv.setUint16(28, 1280, false); dv.setUint16(30, 720, false);
  for (let i = 0; i < payloadLen; i++) buf[HDR + i] = 0x11;
  return buf;
}
const KEY = globalThis.__DESK_FLAG_KEY, H265 = globalThis.__DESK_CODEC_H265;
const withLen = u8 => { const out = new Uint8Array(4 + u8.byteLength); new DataView(out.buffer).setUint32(0, u8.byteLength, false); out.set(u8, 4); return out; };
// 手动投递的流：driver 调 push 才出帧；abort 时让挂起的 read 抛 AbortError，模拟真实 fetch 流被中止。
const streams = [];
function makePushStream() {
  const q = []; let waiter = null;
  const st = {
    push(u8) { if (waiter) { const w = waiter; waiter = null; w.resolve({ value: withLen(u8), done: false }); } else q.push(u8); },
    abortPending() { if (waiter) { const w = waiter; waiter = null; w.reject(Object.assign(new Error('aborted'), { name: 'AbortError' })); } },
    getReader() {
      return {
        read() {
          if (q.length) return Promise.resolve({ value: withLen(q.shift()), done: false });
          return new Promise((resolve, reject) => { waiter = { resolve, reject }; });
        },
        cancel() { return Promise.resolve(); },
      };
    },
  };
  streams.push(st);
  return st;
}

// ---- fake VideoDecoder ----
const decInstances = [];
globalThis.VideoDecoder = class {
  static async isConfigSupported(cfg) { return { supported: true, config: cfg }; }
  constructor(init) { this.state = 'unconfigured'; this.init = init; decInstances.push(this); }
  configure(cfg) { this.cfg = cfg; this.state = 'configured'; }
  decode() {}
  close() { this.state = 'closed'; }
};
globalThis.EncodedVideoChunk = class { constructor(o) { this.type = o.type; this.timestamp = o.timestamp; this.data = o.data; } };
globalThis.createImageBitmap = async () => ({ width: 1280, height: 720, close() {} });

const bodies = [];
globalThis.fetch = async (p, opts) => {
  if (p === '/api/desktop/stream') {
    let body = null; try { body = JSON.parse(opts.body); } catch {}
    bodies.push(body);
    const st = makePushStream();
    if (opts && opts.signal) opts.signal.addEventListener('abort', () => st.abortPending(), { once: true });
    return { status: 200, ok: true, body: st, json: async () => ({}) };
  }
  return { ok: true, json: async () => ({ ok: true, result: { content: [{ type: 'text', text: '{}' }] } }) };
};

// DOM：#deskCv 必须是能返回 2d 上下文的假 canvas，其余选择器交给通用假元素。
const ctx2d = { drawImage() {}, setTransform() {}, reset() {}, clearRect() {}, save() {}, restore() {} };
const cvMock = { width: 640, height: 360, style: {}, dataset: {}, classList: { add() {}, remove() {}, contains() { return false } }, getContext() { return ctx2d; }, addEventListener() {}, removeEventListener() {}, getBoundingClientRect() { return { left: 0, top: 0, width: 640, height: 360 }; }, focus() {} };
const realQ = document.querySelector;
document.querySelector = (s) => (s === '#deskCv' ? cvMock : realQ(s));

globalThis.__setPeer('u@host');
globalThis.__setDeskTab();
const desk = globalThis.__desk;
desk.hasFrame = true;
desk.streamUnsupported = false;
desk.loopId = 0;
desk.running = false;

const p = globalThis.__deskStart();
if (p && p.catch) p.catch(() => {});

// 第一条流建立后投递 K + 两个 delta：第一个解码器应被创建
await sleep(30);
need(streams.length === 1, '应发出一次推流请求，实际 ' + streams.length);
if (!streams.length) { say('no stream'); process.exit(1); }
const s0 = streams[0];
s0.push(frame(H265, KEY, 1, 32));
s0.push(frame(H265, 0, 2, 16));
s0.push(frame(H265, 0, 3, 16));
await sleep(40);
need(decInstances.length === 1, '应创建第一个解码器，实际 ' + decInstances.length);
if (!decInstances.length) { process.exit(1); }

// 一次抖动：退避 1s 内不重建、不重开流、不判废 codec
decInstances[0].init.error();
await sleep(60);
need(decInstances.length === 1, '一次报错后不应立刻重建解码器，实际 ' + decInstances.length);
need(streams.length === 1, '一次抖动不应重开整条流，实际流数 ' + streams.length);
need(desk.streamUnsupported !== true, '一次抖动不应触发回落');

// 退避窗口后遇到关键帧 → 重建出第二个解码器
await sleep(1150);
s0.push(frame(H265, KEY, 5, 32));
await sleep(40);
need(decInstances.length === 2, '退避后遇到关键帧应重建解码器，实际 ' + decInstances.length);
if (decInstances.length < 2) { process.exit(1); }

// 成功出画后失败计数清零：先判「成功后的首次失败退避 1s」而不是 2s。
const vf = { displayWidth: 1280, displayHeight: 720, close() {} };
decInstances[1].init.output(vf);   // 出画 → 清零
decInstances[1].init.error();      // 清零后的首次失败
await sleep(1200);                 // 若清零生效，1s 退避早已过去
s0.push(frame(H265, KEY, 6, 32));
await sleep(40);
need(decInstances.length === 3, '成功出画后的首次失败只应退避 1s，实际实例数 ' + decInstances.length);
if (decInstances.length < 3) { process.exit(1); }

// 第 2 次连续失败 → 退避 2s
decInstances[2].init.error();
await sleep(1200);                 // 2s 退避还没过
// 过期 output 回调：第二个解码器已报错换代，它迟到的 output 不得清掉当前实例的退避。
// （WebCodecs 的 output 与 error 走同一 task source，A 的 output 可能在 error 之后才被调度。）
decInstances[1].init.output(vf);
await sleep(200);
s0.push(frame(H265, KEY, 8, 32));
await sleep(40);
need(decInstances.length === 3, '过期 output 不得清掉退避：2s 窗口内不应重建，实际 ' + decInstances.length);
// 2s 退避过后（相对 idx2 报错），下一个关键帧才重建
await sleep(700);
s0.push(frame(H265, KEY, 10, 32));
await sleep(40);
need(decInstances.length === 4, '2s 退避过后应重建，实际 ' + decInstances.length);
if (decInstances.length < 4) { process.exit(1); }

// 第三次连续失败 → 判废 h265、换 codec 重开流
decInstances[3].init.error();
await sleep(100);
need(streams.length === 2, '第 3 次连续失败应换 codec 重开流，实际流数 ' + streams.length);
const codes = (bodies[1] && Array.isArray(bodies[1].codecs)) ? bodies[1].codecs : [];
need(codes.indexOf('h265') < 0, '重开流的 codecs 应排除已判废的 h265，实际 ' + JSON.stringify(codes));
need(desk.streamUnsupported !== true, '换 codec 不应降级到 JPEG 轮询');

desk.loopId++;
say('streams=' + streams.length + ' decoders=' + decInstances.length + ' codecs=' + JSON.stringify(codes));
if (fail) process.exit(1);
say('DESK DECODE OK');
process.exit(0);
`

const deskDecodeWatchdogDriver = `
const f = path.join(process.env.RA_TMP_DIR || os.tmpdir(), 'ra_wd_' + process.pid + '.mjs');
writeFileSync(f, SRC);
try { await import(pathToFileURL(f).href); }
catch (e) { say('FAIL: script 顶层执行失败 → ' + e.constructor.name + ': ' + e.message); process.exit(1); }

let fail = 0;
const need = (cond, msg) => { if (!cond) { say('FAIL: ' + msg); fail = 1; } };
const sleep = ms => new Promise(r => setTimeout(r, ms));

const HDR = 36;
function frame(codec, flags, seq, payloadLen) {
  const buf = new Uint8Array(HDR + payloadLen);
  buf[0] = 82; buf[1] = 65; buf[2] = 84; buf[3] = 70;
  buf[4] = 1; buf[5] = codec; buf[6] = flags; buf[7] = 1;
  const dv = new DataView(buf.buffer);
  dv.setUint32(12, seq >>> 0, false);
  dv.setUint16(16, 1280, false); dv.setUint16(18, 720, false);
  dv.setUint16(24, 1280, false); dv.setUint16(26, 720, false);
  dv.setUint16(28, 1280, false); dv.setUint16(30, 720, false);
  for (let i = 0; i < payloadLen; i++) buf[HDR + i] = 0x11;
  return buf;
}
const KEY = globalThis.__DESK_FLAG_KEY, H265 = globalThis.__DESK_CODEC_H265;
const withLen = u8 => { const out = new Uint8Array(4 + u8.byteLength); new DataView(out.buffer).setUint32(0, u8.byteLength, false); out.set(u8, 4); return out; };
const streams = [];
function makePushStream() {
  const q = []; let waiter = null;
  streams.push({
    push(u8) { if (waiter) { const w = waiter; waiter = null; w.resolve({ value: withLen(u8), done: false }); } else q.push(u8); },
    getReader() { return { read() { if (q.length) return Promise.resolve({ value: withLen(q.shift()), done: false }); return new Promise((resolve) => { waiter = { resolve }; }); }, cancel() { return Promise.resolve(); } }; },
  });
  return streams[streams.length - 1];
}
const decs = [];
globalThis.VideoDecoder = class {
  static async isConfigSupported(cfg) { return { supported: true, config: cfg }; }
  constructor(init) { this.state = 'unconfigured'; this.init = init; decs.push(this); }
  configure() { this.state = 'configured'; }
  decode() {}
  close() { this.state = 'closed'; }
};
globalThis.EncodedVideoChunk = class { constructor(o) { this.type = o.type; this.data = o.data; } };
globalThis.createImageBitmap = async () => ({ width: 1280, height: 720, close() {} });
globalThis.fetch = async (p) => {
  if (p === '/api/desktop/stream') return { status: 200, ok: true, body: makePushStream(), json: async () => ({}) };
  return { ok: true, json: async () => ({ ok: true, result: { content: [{ type: 'text', text: '{}' }] } }) };
};
const ctx2d = { drawImage() {}, setTransform() {}, reset() {}, clearRect() {}, save() {}, restore() {} };
const cvMock = { width: 640, height: 360, style: {}, dataset: {}, classList: { add() {}, remove() {}, contains() { return false } }, getContext() { return ctx2d; }, addEventListener() {}, removeEventListener() {}, getBoundingClientRect() { return { left: 0, top: 0, width: 640, height: 360 }; }, focus() {} };
const realQ = document.querySelector;
// 手动固定画质：自动调档会在画面静止时按帧率切档并重开整条流（restart），
// 而重开时解码自愈的失败计数本就该随流清零——那会盖掉本用例要验证的看门狗语义。
const qMock = { value: '70', addEventListener() {}, removeEventListener() {}, classList: { toggle() {}, add() {}, remove() {} }, dataset: {} };
document.querySelector = (s) => (s === '#deskCv' ? cvMock : (s === '#deskQ' ? qMock : realQ(s)));

document.hidden = false; // node 桩环境：显式声明"前台"，否则看门狗会被当成后台而一直顺延
globalThis.__setPeer('u@host');
globalThis.__setDeskTab();
const desk = globalThis.__desk;
desk.hasFrame = true; desk.streamUnsupported = false; desk.loopId = 0; desk.running = false;
const p = globalThis.__deskStart();
if (p && p.catch) p.catch(() => {});
await sleep(30);
const s0 = streams[0];
s0.push(frame(H265, KEY, 1, 32));
await sleep(30);
need(decs.length === 1, '应先建立解码器');
if (!decs.length) process.exit(1);

// 先让解码器正常出画，把失败计数清零（看门狗场景要从"干净"的一次失败起算，
// 否则会直接凑满 3 次判废、走换 codec 路径而不是我们要验证的"看门狗记一次失败"）。
const vf = { displayWidth: 1280, displayHeight: 720, close() {} };
decs[0].init.output(vf);

// 一次失败 → 退避 1s → 重建，并在重建后喂进关键帧 → arm 看门狗。
decs[0].init.error();
await sleep(1150);
s0.push(frame(H265, KEY, 3, 32));
await sleep(40);
need(decs.length === 2, '退避后应重建，实际 ' + decs.length);
if (decs.length < 2) process.exit(1);

// 重建后的解码器既不出画也不报错：看门狗 4s 到点应记一次失败（这是第 2 次连续失败 → 2s 退避）。
await sleep(4300);
s0.push(frame(H265, KEY, 5, 32)); // 落在 2s 退避窗口内
await sleep(40);
need(decs.length === 2, '看门狗到点应记一次失败（2s 退避窗口内不应重建），实际 ' + decs.length);
if (decs.length !== 2) process.exit(1);

// 等过 2s，再连续喂关键帧 → 应重建（退避到点，未到 3 次判废阈值）
await sleep(1800);
let rebuilt = false;
for (let i = 0; i < 20 && !rebuilt; i++) { s0.push(frame(H265, KEY, 7 + i, 32)); await sleep(60); rebuilt = decs.length >= 3; }
need(decs.length >= 3, '看门狗失败退避 2s 后应重建，实际 ' + decs.length);
desk.loopId++;
say('watchdog decoders=' + decs.length);
if (fail) process.exit(1);
say('DESK WATCHDOG OK');
process.exit(0);
`

// deskDecodeWatchdogHiddenDriver 覆盖「后台标签页」分支：看门狗到点时 document.hidden
// 为 true，就顺延重起、绝不记失败。做法：解码器出错→退避重建并喂关键帧→把页面标为
// 后台→等过一个看门狗窗口（约 1.2s 缩短验证）→断言失败计数没有被推进（仍停在 1，
// 即没有因为静止/后台再记一次失败而触发 2s 退避）。
const deskDecodeWatchdogHiddenDriver = `
const f = path.join(process.env.RA_TMP_DIR || os.tmpdir(), 'ra_wdh_' + process.pid + '.mjs');
writeFileSync(f, SRC);
try { await import(pathToFileURL(f).href); }
catch (e) { say('FAIL: script 顶层执行失败 → ' + e.constructor.name + ': ' + e.message); process.exit(1); }

let fail = 0;
const need = (cond, msg) => { if (!cond) { say('FAIL: ' + msg); fail = 1; } };
const sleep = ms => new Promise(r => setTimeout(r, ms));

const HDR = 36;
function frame(codec, flags, seq, payloadLen) {
  const buf = new Uint8Array(HDR + payloadLen);
  buf[0] = 82; buf[1] = 65; buf[2] = 84; buf[3] = 70;
  buf[4] = 1; buf[5] = codec; buf[6] = flags; buf[7] = 1;
  const dv = new DataView(buf.buffer);
  dv.setUint32(12, seq >>> 0, false);
  dv.setUint16(16, 1280, false); dv.setUint16(18, 720, false);
  dv.setUint16(24, 1280, false); dv.setUint16(26, 720, false);
  dv.setUint16(28, 1280, false); dv.setUint16(30, 720, false);
  for (let i = 0; i < payloadLen; i++) buf[HDR + i] = 0x11;
  return buf;
}
const KEY = globalThis.__DESK_FLAG_KEY, H265 = globalThis.__DESK_CODEC_H265;
const withLen = u8 => { const out = new Uint8Array(4 + u8.byteLength); new DataView(out.buffer).setUint32(0, u8.byteLength, false); out.set(u8, 4); return out; };
const streams = [];
function makePushStream() {
  const q = []; let waiter = null;
  streams.push({
    push(u8) { if (waiter) { const w = waiter; waiter = null; w.resolve({ value: withLen(u8), done: false }); } else q.push(u8); },
    getReader() { return { read() { if (q.length) return Promise.resolve({ value: withLen(q.shift()), done: false }); return new Promise((resolve) => { waiter = { resolve }; }); }, cancel() { return Promise.resolve(); } }; },
  });
  return streams[streams.length - 1];
}
const decs = [];
globalThis.VideoDecoder = class {
  static async isConfigSupported(cfg) { return { supported: true, config: cfg }; }
  constructor(init) { this.state = 'unconfigured'; this.init = init; decs.push(this); }
  configure() { this.state = 'configured'; }
  decode() {}
  close() { this.state = 'closed'; }
};
globalThis.EncodedVideoChunk = class { constructor(o) { this.type = o.type; this.data = o.data; } };
globalThis.createImageBitmap = async () => ({ width: 1280, height: 720, close() {} });
globalThis.fetch = async (p) => {
  if (p === '/api/desktop/stream') return { status: 200, ok: true, body: makePushStream(), json: async () => ({}) };
  return { ok: true, json: async () => ({ ok: true, result: { content: [{ type: 'text', text: '{}' }] } }) };
};
const ctx2d = { drawImage() {}, setTransform() {}, reset() {}, clearRect() {}, save() {}, restore() {} };
const cvMock = { width: 640, height: 360, style: {}, dataset: {}, classList: { add() {}, remove() {}, contains() { return false } }, getContext() { return ctx2d; }, addEventListener() {}, removeEventListener() {}, getBoundingClientRect() { return { left: 0, top: 0, width: 640, height: 360 }; }, focus() {} };
const realQ = document.querySelector;
const qMock = { value: '70', addEventListener() {}, removeEventListener() {}, classList: { toggle() {}, add() {}, remove() {} }, dataset: {} };
document.querySelector = (s) => (s === '#deskCv' ? cvMock : (s === '#deskQ' ? qMock : realQ(s)));

document.hidden = false;
globalThis.__setPeer('u@host');
globalThis.__setDeskTab();
const desk = globalThis.__desk;
desk.hasFrame = true; desk.streamUnsupported = false; desk.loopId = 0; desk.running = false;
const p = globalThis.__deskStart();
if (p && p.catch) p.catch(() => {});
await sleep(30);
const s0 = streams[0];
s0.push(frame(H265, KEY, 1, 32));
await sleep(30);
need(decs.length === 1, '应先建立解码器');
if (!decs.length) process.exit(1);
// 正常出画一次，把失败计数清零（与看门狗用例同起点）
decs[0].init.output({ displayWidth: 1280, displayHeight: 720, close() {} });

// 一次失败 → 退避 1s → 重建。此时 decFails=1，decNeedWatch=true（重建+喂关键帧即 arm 看门狗）。
decs[0].init.error();
await sleep(1150);
s0.push(frame(H265, KEY, 3, 32));
await sleep(40);
need(decs.length === 2, '退避后应重建，实际 ' + decs.length);
if (decs.length < 2) process.exit(1);
// 前提校验：重建成功即证明 arm 了看门狗（armDecWatch 只在 decNeedWatch 时起）。重建后
// 立刻把页面标为后台，让 4s 看门狗到点时命中后台分支。
document.hidden = true;

// 等过完整看门狗窗口（4s）再多一点。前台时 4s 到点会记一次失败→2s 退避；后台分支则应
// 顺延重起表、永不记失败。所以"4.4s 后仍只有 2 个解码器、且期间没有任何重建"就证明后台顺延生效。
// 若把后台分支去掉，4s 到点会记失败、2s 后退避结束时喂到的关键帧会建出第 3 个解码器。
await sleep(4700);
// 退避到点后解码器要「喂进关键帧」才重建，所以连喂递增 seq 的关键帧把它逼出来。
// 若后台顺延生效，不会有失败、也不会有退避，这些帧只会被现有解码器 decode，不会重建。
for (let i = 0; i < 25 && decs.length === 2; i++) { s0.push(frame(H265, KEY, 100 + i, 32)); await sleep(80); }
need(decs.length === 2, '后台标签页看门狗应顺延、不记失败（不应因误判重建第 3 个解码器），实际 ' + decs.length + ' 已重建=' + decs.map(d => d.state).join(','));
document.hidden = false;
desk.loopId++;
say('hidden watchdog decoders=' + decs.length);
if (fail) process.exit(1);
say('DESK WATCHDOG HIDDEN OK');
process.exit(0);
`
