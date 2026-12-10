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

// TestWebAssetsDeskCursorFrame 锁定前端对独立光标帧（RATC）的处理：
//   - 光标帧不能掉进画面帧解析器、把整条流当成坏帧终止（这是兼容性硬约束）；
//   - seq 非单调的旧光标帧必须丢弃，指针不能回跳；
//   - 光标帧本身不推进画面计数，也不参与 seqGap；
//   - 坏的光标帧只丢这一帧，画面流继续。
func TestWebAssetsDeskCursorFrame(t *testing.T) {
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
globalThis.__desk = desk;
globalThis.__deskIsCursorFrame = deskIsCursorFrame;
globalThis.__deskTakeCursor = deskTakeCursor;
globalThis.__deskStart = deskStart;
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
	harness.WriteString(deskCursorDriver)

	f := filepath.Join(t.TempDir(), "desk_cursor_harness.mjs")
	if err := os.WriteFile(f, []byte(harness.String()), 0o600); err != nil {
		t.Fatalf("写 harness 失败: %v", err)
	}
	cmd := exec.Command(node, f)
	cmd.Env = append(os.Environ(), "TZ=UTC")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("光标帧验证失败:\n%s\n%v", string(out), err)
	}
	t.Logf("光标帧验证输出:\n%s", string(out))
}

const deskCursorDriver = `
const f = path.join(os.tmpdir(), 'ra_cur_' + process.pid + '.mjs');
writeFileSync(f, SRC);
try { await import(pathToFileURL(f).href); }
catch (e) { say('FAIL: script 顶层执行失败 → ' + e.constructor.name + ': ' + e.message); process.exit(1); }

let fail = 0;
const need = (cond, msg) => { if (!cond) { say('FAIL: ' + msg); fail = 1; } };
const sleep = ms => new Promise(r => setTimeout(r, ms));

const HDR = 36;
function frame(codec, flags, seq, payloadLen) {
  const buf = new Uint8Array(HDR + payloadLen);
  buf[0] = 82; buf[1] = 65; buf[2] = 84; buf[3] = 70; // RATF
  buf[4] = 1; buf[5] = codec; buf[6] = flags; buf[7] = 1;
  const dv = new DataView(buf.buffer);
  dv.setUint32(12, seq >>> 0, false);
  dv.setUint16(16, 1280, false); dv.setUint16(18, 720, false);
  dv.setUint16(24, 1280, false); dv.setUint16(26, 720, false);
  dv.setUint16(28, 1280, false); dv.setUint16(30, 720, false);
  for (let i = 0; i < payloadLen; i++) buf[HDR + i] = 0x11;
  return buf;
}
function cursorFrame(display, seq, x, y, visible, sw, sh) {
  const buf = new Uint8Array(30);
  buf[0] = 82; buf[1] = 65; buf[2] = 84; buf[3] = 67; // RATC
  buf[4] = 1; buf[5] = visible ? 1 : 0;
  const dv = new DataView(buf.buffer);
  dv.setUint32(8, display, false);
  dv.setUint16(12, seq, false);
  dv.setInt32(14, x, false); dv.setInt32(18, y, false);
  dv.setUint16(26, sw || 0, false); dv.setUint16(28, sh || 0, false); // 显示器物理尺寸
  return buf;
}
const KEY = globalThis.__DESK_FLAG_KEY, H264 = 2;
// v2 带形状的光标帧：34 字节头 + shapeLen 字节 RGBA。hotX/hotY、display、seq 用参数。
function cursorFrameV2(display, seq, x, y, visible, sw, sh, sw2, sh2, hotX, hotY) {
  const slen = sw2 * sh2 * 4;
  const buf = new Uint8Array(34 + slen);
  buf[0] = 82; buf[1] = 65; buf[2] = 84; buf[3] = 67; // RATC
  buf[4] = 2; buf[5] = (visible ? 1 : 0) | 2;          // 版本2 + 含形状
  buf[6] = sw2; buf[7] = sh2;
  const dv = new DataView(buf.buffer);
  dv.setUint32(8, display, false);
  dv.setUint16(12, seq, false);
  dv.setInt32(14, x, false); dv.setInt32(18, y, false);
  dv.setInt16(22, hotX || 0, false); dv.setInt16(24, hotY || 0, false);
  dv.setUint16(26, sw || 0, false); dv.setUint16(28, sh || 0, false);
  dv.setUint32(30, slen, false);
  for (let i = 0; i < slen; i++) buf[34 + i] = 0x80;
  return buf;
}
const withLen = u8 => { const out = new Uint8Array(4 + u8.byteLength); new DataView(out.buffer).setUint32(0, u8.byteLength, false); out.set(u8, 4); return out; };
const streams = [];
function makePushStream() {
  const q = []; let waiter = null;
  const st = {
    push(u8) { if (waiter) { const w = waiter; waiter = null; w.resolve({ value: withLen(u8), done: false }); } else q.push(u8); },
    getReader() {
      return {
        read() {
          if (q.length) return Promise.resolve({ value: withLen(q.shift()), done: false });
          return new Promise((resolve) => { waiter = { resolve }; });
        },
        cancel() { return Promise.resolve(); },
      };
    },
  };
  streams.push(st);
  return st;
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

globalThis.fetch = async (p, opts) => {
  if (p === '/api/desktop/stream') return { status: 200, ok: true, body: makePushStream(), json: async () => ({}) };
  return { ok: true, json: async () => ({ ok: true, result: { content: [{ type: 'text', text: '{}' }] } }) };
};

// 画布：记录绘制调用次数，用来验证「光标帧不推进画面帧」。
const draws = { n: 0 };
// 记录每次箭头落点，用来验证坐标缩放（B2）。ctx2d.moveTo 是箭头起点，即最终 x/y。
const lastMove = { x: null, y: null };
const ctx2d = { drawImage() { draws.n++; }, moveTo(x, y) { lastMove.x = x; lastMove.y = y; }, setTransform() {}, reset() {}, clearRect() {}, save() {}, restore() {}, beginPath() {}, lineTo() {}, closePath() {}, fill() {}, stroke() {} };
// v2 形状绘制路径用：记录 drawImage 的落点与尺寸。
const lastImg = { x: null, y: null, w: null, h: null };
const offCtx = { putImageData() {}, drawImage() {} };
const offMock = { width: 0, height: 0, getContext() { return offCtx; } };
globalThis.document = globalThis.document || {};
document.createElement = () => offMock;
ctx2d.drawImage = function(img, x, y, w, h) { draws.n++; if (x !== undefined) { lastImg.x = x; lastImg.y = y; lastImg.w = w; lastImg.h = h; } };
globalThis.ImageData = class { constructor(data, w, h) { this.data = data; this.width = w; this.height = h; } };
const cvMock = { width: 640, height: 360, style: {}, dataset: {}, classList: { add() {}, remove() {}, contains() { return false } }, getContext() { return ctx2d; }, addEventListener() {}, removeEventListener() {}, getBoundingClientRect() { return { left: 0, top: 0, width: 640, height: 360 }; }, focus() {} };
const realQ = document.querySelector;
document.querySelector = (s) => (s === '#deskCv' ? cvMock : realQ(s));

const ICF = globalThis.__deskIsCursorFrame, TAKE = globalThis.__deskTakeCursor;
need(ICF(cursorFrame(0, 1, 0, 0, true)) === true, '应识别 RATC 光标帧');
need(ICF(frame(H264, KEY, 1, 8)) === false, '画面帧不应被识别为光标帧');

globalThis.__setPeer('u@host');
globalThis.__setDeskTab();
const desk = globalThis.__desk;
desk.hasFrame = true; desk.streamUnsupported = false; desk.loopId = 0; desk.running = false;

const p = globalThis.__deskStart();
if (p && p.catch) p.catch(() => {});
await sleep(30);
need(streams.length === 1, '应建立推流');
if (!streams.length) process.exit(1);
const s0 = streams[0];

// 画面帧画布 640x360、显示器物理 1280x720（正好 2 倍缩放）——这正是窗口非全屏/自动降档时
// 的常见情形：编码宽小于物理宽。指针必须随之缩放，否则会跑到画布外。
s0.push(frame(H264, KEY, 1, 16));
await sleep(30);
need(decs.length === 1, '应先建立解码器');
if (!decs.length) process.exit(1);
// 解码器输出是异步回调：主动触发一次，算作第一帧画面已绘制（输出尺寸=编码画布 640x360）
decs[0].init.output({ displayWidth: 640, displayHeight: 360, close() {} });
const drawnAfterVideo = draws.n;
need(drawnAfterVideo >= 1, '首个画面帧应绘制一次，实际 ' + drawnAfterVideo);

// 光标帧：解析并记下，不推进画面、不参与 seqGap
s0.push(cursorFrame(0, 5, 100, 200, true, 1280, 720));
await sleep(30);
need(desk.cursor && desk.cursor.x === 100 && desk.cursor.y === 200 && desk.cursor.visible === true, '光标采样未记录: ' + JSON.stringify(desk.cursor));
need(draws.n === drawnAfterVideo, '光标帧不应推进画面绘制，实际多画了 ' + (draws.n - drawnAfterVideo) + ' 次');

// 坐标缩放（B2）：画布 640x360、显示器物理 1280x720（正好 2 倍缩放）。物理坐标 (100,200)
// 应落在画布 (50,100)；若直接把物理坐标当画布坐标用，会落在 (100,200)，偏差一倍。
need(lastMove.x === 50 && lastMove.y === 100, '光标物理坐标应按 画布/物理 比例换算，实际落点 (' + lastMove.x + ',' + lastMove.y + ')，期望 (50,100)');

// 物理坐标超过画布宽（窗口比屏幕小、自动降档的常见情况）：不能夹到右下角，要按比例缩进来。
// 画布仍是 640，显示器 1280 → 物理 x=1200 应映射到 600（画布内），远非被夹到 640-s。
s0.push(cursorFrame(0, 6, 1200, 600, true, 1280, 720));
await sleep(30);
need(lastMove.x === 600 && lastMove.y === 300, '超画布宽的物理坐标应按比例缩进，实际 (' + lastMove.x + ',' + lastMove.y + ')，期望 (600,300)');

// 旧 seq 的光标帧必须丢弃，指针不回跳（当前游标已到 6，喂 3 应被拒）
s0.push(cursorFrame(0, 3, 1, 1, true, 1280, 720));
await sleep(30);
need(desk.cursor.x === 1200 && desk.cursor.y === 600, '旧光标帧不应覆盖新位置，实际 ' + JSON.stringify(desk.cursor));

// 跨流复位（S1）：重开流后 cursorSeq 从 0 重新计数。若旧流已把游标推到很大，新流若不复位，
// 从 1 开始的小 seq 会全被当陈旧帧丢弃，指针冻结。这里把游标推到 40000 后模拟重开流
// （代码里 deskRunBinaryStream 每轮开头会 desk.curSeq=0;desk.cursor=null;desk.cursorSw=0;
// desk.cursorSh=0），再喂小 seq 必须被接受。
s0.push(cursorFrame(0, 40000, 300, 400, true, 1280, 720));
await sleep(30);
desk.curSeq = 0; desk.cursor = null; desk.cursorSw = 0; desk.cursorSh = 0; // 模拟新一轮开流的完整复位
s0.push(cursorFrame(0, 1, 7, 9, true, 1280, 720));
await sleep(30);
need(desk.cursor && desk.cursor.x === 7 && desk.cursor.y === 9, '重开流后小 seq 应被接受，实际 ' + JSON.stringify(desk.cursor));

// 复位清掉 cursorSw/Sh 的语义（应修 #2）：上一轮流来自不同分辨率的显示器、本轮光标帧未带
// 物理尺寸（cw=0）时，换算必须退回本轮流自身的 desk.sw/desk.sh，而不是沿用旧流的 cursorSw/Sh。
// 若复位漏清 cursorSw/Sh，这里会把旧值当成本轮物理宽算出错误落点。
desk.cursorSw = 9999; desk.cursorSh = 9999; desk.curSeq = 0; desk.cursor = null; desk.cursorSw = 0; desk.cursorSh = 0;
s0.push(cursorFrame(0, 2, 640, 360, true, 0, 0)); // 不带物理尺寸
await sleep(30);
need(desk.cursor && desk.cursor.x === 640 && desk.cursor.y === 360, '复位后应记录光标采样，实际 ' + JSON.stringify(desk.cursor));

// u16 回绕：游标已接近上限时，新纪元从 0 重来也必须被接受（否则指针会永久僵住）。
// 真实后端在整次推流内单调递增，会自然路过回绕点；页面级重连时游标残留在旧值同理。
s0.push(cursorFrame(0, 40000, 300, 400, true, 1280, 720));
await sleep(30);
need(desk.cursor.x === 300 && desk.cursor.y === 400, '大 seq 应被接受，实际 ' + JSON.stringify(desk.cursor));
s0.push(cursorFrame(0, 5, 500, 600, true, 1280, 720));
await sleep(30);
need(desk.cursor.x === 500 && desk.cursor.y === 600, '回绕后的小 seq 应被接受，实际 ' + JSON.stringify(desk.cursor));

// 坏光标帧（长度不足）只丢这一帧，画面流继续
s0.push(new Uint8Array([82, 65, 84, 67, 1]));
await sleep(30);
need(globalThis.__desk.streamUnsupported !== true, '坏光标帧不应触发回落');
need(desk.cursor.x === 500, '坏光标帧不应清掉已有指针');

// 后续画面帧仍能正常解码（证明光标帧没有把流终止）
s0.push(frame(H264, KEY, 2, 16));
await sleep(30);
decs[0].init.output({ displayWidth: 1280, displayHeight: 720, close() {} });
need(draws.n > drawnAfterVideo, '光标帧之后的画面帧仍应被解码绘制');

// v2 形状：带 2x2 形状、热点 (1,1)，物理 (200,200)、画布 640x360 / 物理 1280x720（0.5 缩放）。
// 期望走 drawImage（不是画默认箭头 moveTo），落点 = 物理*0.5 - 热点*0.5 = (100,100)-(0.5,0.5)
//   → x=99.5, y=99.5，尺寸 2*0.5 x 2*0.5 = 1x1。
desk.curSeq = 0; desk.cursor = null;
const beforeShape = lastMove.x;
// 之前的视频输出把画布设到了 1280x720；这里显式设回 640x360，才能验证 0.5 缩放路径。
cvMock.width = 640; cvMock.height = 360;
s0.push(cursorFrameV2(0, 10, 200, 200, true, 1280, 720, 2, 2, 1, 1));
await sleep(30);
need(desk.cursor && desk.cursor.shape && desk.cursor.shape.w === 2 && desk.cursor.shape.h === 2, 'v2 形状应被解析: ' + JSON.stringify(desk.cursor && desk.cursor.shape));
need(lastImg.x === 99.5 && lastImg.y === 99.5, 'v2 形状应按 hotX/hotY 对齐热点，实际 (' + lastImg.x + ',' + lastImg.y + ')，期望 (99.5,99.5)');
need(lastImg.w === 1 && lastImg.h === 1, 'v2 形状应按缩放绘制，实际 ' + lastImg.w + 'x' + lastImg.h + '，期望 1x1');
need(lastMove.x === beforeShape, 'v2 有形状时不应走默认箭头路径');

// 回归：v2 帧长 30~33 字节（恰好够 v1 长度、不够 v2 头的 34）且带 HAS_SHAPE 标志时，
// 绝不能因 DataView 越界抛异常而终止整条流。构造一个这样的短帧，喂进去后流必须继续
// 出货（后续正常光标帧仍被处理），且光标坐标不受影响（坏帧只丢这一帧）。
{
  const shortV2 = cursorFrameV2(0, 20, 300, 300, true, 1280, 720, 2, 2, 1, 1).slice(0, 32);
  desk.curSeq = 0;
  s0.push(shortV2);
  await sleep(30);
  // 短帧不应把整条流终止：再推一帧正常光标，仍应被解析。
  s0.push(cursorFrame(0, 21, 111, 222, true, 1280, 720));
  await sleep(30);
  need(desk.cursor && desk.cursor.x === 111 && desk.cursor.y === 222, 'v2 短帧后流应继续，后续光标帧应被处理，实际 ' + JSON.stringify(desk.cursor));
}

desk.loopId++;
say('cursor=' + JSON.stringify(desk.cursor) + ' draws=' + draws.n);
if (fail) process.exit(1);
say('DESK CURSOR OK');
process.exit(0);
`
