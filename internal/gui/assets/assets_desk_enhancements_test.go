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

// TestWebAssetsDeskEnhancements 覆盖前端四项核心增强：
// 1. deskCreateByteBuf 滑动复用缓冲的跨块分帧、切片安全与大峰值收缩；
// 2. VideoDecoder decodeQueueSize >= 12 时的背压丢 delta 与关键帧恢复；
// 3. deskReleaseAllInputs 按「鼠→普→修饰」顺序释放，且取消勾选 #deskCtl 时不被吞；
// 4. visibilitychange 切后台暂停推流/切前台恢复，且录屏中不中断流。
func TestWebAssetsDeskEnhancements(t *testing.T) {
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
globalThis.__deskRec = deskRec;
globalThis.__deskStart = deskStart;
globalThis.__deskAbort = deskAbort;
globalThis.__deskCreateByteBuf = deskCreateByteBuf;
globalThis.__deskReleaseAllInputs = deskReleaseAllInputs;
globalThis.__DESK_CODEC_H264 = DESK_CODEC_H264;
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
	harness.WriteString(deskEnhancementsDriver)

	tmpDir := t.TempDir()
	f := filepath.Join(tmpDir, "desk_enhancements_harness.mjs")
	if err := os.WriteFile(f, []byte(harness.String()), 0o600); err != nil {
		t.Fatalf("写 harness 失败: %v", err)
	}
	cmd := exec.Command(node, f)
	cmd.Env = append(os.Environ(), "TZ=UTC", "RA_TMP_DIR="+tmpDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("前端增强验证失败:\n%s\n%v", string(out), err)
	}
}

const deskEnhancementsDriver = `
// 拦截 document.addEventListener 以手工触发 visibilitychange
const docListeners = new Map();
const origDocAdd = document.addEventListener.bind(document);
document.addEventListener = (ev, fn, opts) => {
  if (!docListeners.has(ev)) docListeners.set(ev, []);
  docListeners.get(ev).push(fn);
  return origDocAdd(ev, fn, opts);
};
const qcache = new Map();
const realQ = document.querySelector;
document.querySelector = (s) => { if (!qcache.has(s)) qcache.set(s, realQ(s)); return qcache.get(s); };
const q = (s) => document.querySelector(s);

const f = path.join(process.env.RA_TMP_DIR || os.tmpdir(), 'ra_enh_' + process.pid + '.mjs');
writeFileSync(f, SRC);
try { await import(pathToFileURL(f).href); }
catch (e) { say('FAIL: script 顶层执行失败 → ' + e.constructor.name + ': ' + e.message); process.exit(1); }

let fail = 0;
const need = (cond, msg) => { if (!cond) { say('FAIL: ' + msg); fail = 1; } };
const sleep = ms => new Promise(r => setTimeout(r, ms));

// 1) deskCreateByteBuf：分片写入、跨块读取、连续 consume 不覆写同轮切片、大缓冲清空回缩
{
  const bb = globalThis.__deskCreateByteBuf();
  const makeMsg = (v, n) => {
    const u = new Uint8Array(4 + n);
    new DataView(u.buffer).setUint32(0, n, false);
    u.fill(v, 4);
    return u;
  };
  const m1 = makeMsg(0x11, 100);
  const m2 = makeMsg(0x22, 120);
  // 故意把 m1+m2 拆成碎块推进
  const combined = new Uint8Array(m1.length + m2.length);
  combined.set(m1, 0); combined.set(m2, m1.length);
  bb.push(combined.subarray(0, 3));
  need(bb.len() === 3, '碎块长度应为 3');
  bb.push(combined.subarray(3, 50));
  need(bb.peekU32() === 100, 'peekU32 应为 100，实际 ' + bb.peekU32());
  bb.push(combined.subarray(50));
  const s1 = bb.slice(4, 100);
  bb.consume(104);
  const s2 = bb.slice(4, 120);
  bb.consume(124);
  need(s1[0] === 0x11 && s1[99] === 0x11, '第一帧切片被 consume 覆写');
  need(s2[0] === 0x22 && s2[119] === 0x22, '第二帧切片数据不对');
  need(bb.len() === 0, '消费完毕应为 0');
  // 触发 copyWithin 滑动搬移分支：64KB 初始容量下先推 50KB 消费掉一部分（head>0），再推 20KB 超过末尾但总空余足够
  const partA = makeMsg(0x44, 50000);
  bb.push(partA);
  bb.consume(40000); // head=40000, tail=50004, used=10004
  const partB = makeMsg(0x55, 20000); // 65536 - 50004 < 20004，但 65536 - 10004 >= 20004，必走 copyWithin
  bb.push(partB);
  need(bb.len() === 10004 + 20004, '滑动搬移后长度错误: ' + bb.len());
  const remA = bb.slice(0, 10004);
  need(remA[0] === 0x44 && remA[10003] === 0x44, '滑动搬移后保留段数据损坏');
  bb.consume(10004);
  need(bb.peekU32() === 20000, '滑动搬移后第二帧长度错误: ' + bb.peekU32());
  const sB = bb.slice(4, 20000);
  bb.consume(20004);
  need(sB[0] === 0x55 && sB[19999] === 0x55 && bb.len() === 0, '滑动搬移后第二帧数据损坏');
  // 触发大扩容 (>512KB) 后完全消费回缩，再继续推入新帧验证复用正常
  const big = makeMsg(0x33, 600000);
  bb.push(big);
  need(bb.peekU32() === 600000, '大帧长度应为 600000');
  const sb = bb.slice(4, 600000);
  bb.consume(600004);
  need(sb[0] === 0x33 && sb[599999] === 0x33, '大帧切片被 consume 污染');
  need(bb.len() === 0, '大帧消费完毕应归零');
  const afterShrink = makeMsg(0x66, 64);
  bb.push(afterShrink);
  need(bb.peekU32() === 64 && bb.slice(4, 64)[0] === 0x66, '回缩后再次推入数据异常');
  bb.consume(68);
}

// 2) deskReleaseAllInputs：释放顺序（鼠标 → 普通键 → 修饰键）+ #deskCtl=false 仍放行
{
  const desk = globalThis.__desk;
  globalThis.__setPeer('alice@win Windows 11 amd64');
  const sentBatches = [];
  globalThis.fetch = async (p, opts) => {
    if (p === '/api/desktop/input') {
      sentBatches.push(JSON.parse(opts.body).events);
      return { ok: true, json: async () => ({ ok: true }) };
    }
    return { ok: true, json: async () => ({ ok: true }) };
  };
  desk.queue.length = 0;
  desk.pressed.clear();
  desk.downBtns.clear();
  desk.lastPos = { x: 0.25, y: 0.75 };
  desk.downBtns.add(2); // right button
  desk.pressed.add('Control');
  desk.pressed.add('c');
  desk.pressed.add('Shift');
  // 模拟用户取消勾选“允许操控”：checked 已变成 false
  q('#deskCtl').checked = false;
  globalThis.__deskReleaseAllInputs();
  await sleep(30);
  const evs = sentBatches.flat();
  need(evs.length === 4, '取消勾选后仍应发送 4 个抬起事件，实际: ' + JSON.stringify(evs));
  need(evs[0].type === 'up' && evs[0].button === 'right' && evs[0].x === 0.25, '首个释放应为鼠标右键且带坐标: ' + JSON.stringify(evs[0]));
  need(evs[1].type === 'key_up' && evs[1].key === 'c', '普通键应在修饰键前释放: ' + JSON.stringify(evs));
  const tailKeys = evs.slice(2).map(e => e.key).sort();
  need(tailKeys.join(',') === 'Control,Shift', '修饰键应在最后释放: ' + JSON.stringify(evs));
  need(desk.pressed.size === 0 && desk.downBtns.size === 0, '释放后状态集合应清空');
  q('#deskCtl').checked = true;
}

// 3) VideoDecoder 队列背压（decodeQueueSize >= 12 跳过 delta，下个关键帧恢复）
{
  const HDR = 36;
  const frame = (codec, flags, seq) => {
    const buf = new Uint8Array(HDR + 8);
    buf[0] = 82; buf[1] = 65; buf[2] = 84; buf[3] = 70;
    buf[4] = 1; buf[5] = codec; buf[6] = flags; buf[7] = 1;
    const dv = new DataView(buf.buffer);
    dv.setUint32(12, seq >>> 0, false);
    dv.setUint16(16, 1920, false); dv.setUint16(18, 1080, false);
    dv.setUint16(24, 1920, false); dv.setUint16(26, 1080, false);
    dv.setUint16(28, 1920, false); dv.setUint16(30, 1080, false);
    return buf;
  };
  const withLen = u8 => { const out = new Uint8Array(4 + u8.byteLength); new DataView(out.buffer).setUint32(0, u8.byteLength, false); out.set(u8, 4); return out; };
  const chunks = [];
  let waiter = null;
  const stream = {
    push(u8) { if (waiter) { const w = waiter; waiter = null; w.resolve({ value: withLen(u8), done: false }); } else chunks.push(u8); },
    end() { if (waiter) { const w = waiter; waiter = null; w.resolve({ value: undefined, done: true }); } },
    getReader() {
      return {
        read() {
          if (chunks.length) return Promise.resolve({ value: withLen(chunks.shift()), done: false });
          return new Promise(res => { waiter = { resolve: res }; });
        },
        cancel() { return Promise.resolve(); },
      };
    },
  };
  const decoded = [];
  let curVdec = null;
  globalThis.VideoDecoder = class {
    static async isConfigSupported(cfg) { return { supported: true, config: cfg }; }
    constructor(init) { this.state = 'unconfigured'; this.init = init; this.decodeQueueSize = 0; curVdec = this; }
    configure(cfg) { this.cfg = cfg; this.state = 'configured'; }
    decode(chunk) { decoded.push(chunk.type); }
    close() { this.state = 'closed'; }
  };
  globalThis.EncodedVideoChunk = class { constructor(o) { this.type = o.type; this.timestamp = o.timestamp; this.data = o.data; } };
  globalThis.createImageBitmap = async () => ({ width: 1920, height: 1080, close() {} });
  globalThis.fetch = async (p) => {
    if (p === '/api/desktop/stream') return { ok: true, status: 200, body: stream };
    return { ok: true, json: async () => ({ ok: true }) };
  };

  globalThis.__setPeer('alice@win Windows 11 amd64');
  globalThis.__setDeskTab();
  q('#deskW').value = '1920';
  const runP = globalThis.__deskStart();
  const H264 = globalThis.__DESK_CODEC_H264, KEY = globalThis.__DESK_FLAG_KEY;
  // 推 1 个关键帧 + 1 个正常 delta
  stream.push(frame(H264, KEY, 1));
  await sleep(30);
  need(curVdec && curVdec.cfg && curVdec.cfg.codec === 'avc1.4D402A', '1080p H.264 应使用动态探测的 avc1.4D402A，实际: ' + JSON.stringify(curVdec && curVdec.cfg));
  stream.push(frame(H264, 0, 2));
  await sleep(20);
  // 模拟解码队列积压 >= 12：后续 delta 必须跳过，直到下一个 key 到来才恢复
  curVdec.decodeQueueSize = 12;
  stream.push(frame(H264, 0, 3));
  await sleep(15);
  curVdec.decodeQueueSize = 0; // 即便队列降回 0，参考链已断，必须继续跳过 delta 等 key
  stream.push(frame(H264, 0, 4));
  stream.push(frame(H264, KEY, 5));
  stream.push(frame(H264, 0, 6));
  await sleep(30);
  need(decoded.join(',') === 'key,delta,key,delta', '背压后应跳过 3/4 并在 key(5) 恢复，实际: ' + decoded.join(','));

  // 4) visibilitychange：录屏中切后台不中断流；非录屏切后台暂停，切前台恢复
  const fireVis = (hidden) => {
    document.hidden = hidden;
    for (const fn of (docListeners.get('visibilitychange') || [])) fn();
  };
  globalThis.__deskRec.active = true;
  fireVis(true);
  need(globalThis.__desk.running === true && !globalThis.__desk.pausedByHidden, '录屏中切后台不应中断推流');
  globalThis.__deskRec.active = false;

  fireVis(true);
  need(globalThis.__desk.running === false && globalThis.__desk.pausedByHidden === true, '非录屏切后台应暂停推流并记 pausedByHidden');

  let restarted = false;
  globalThis.fetch = async (p) => {
    if (p === '/api/desktop/stream') { restarted = true; return { ok: true, status: 200, body: { getReader: () => ({ read: () => new Promise(() => {}), cancel: () => Promise.resolve() }) } }; }
    return { ok: true, json: async () => ({ ok: true }) };
  };
  fireVis(false);
  await sleep(30);
  need(restarted && globalThis.__desk.running === true && globalThis.__desk.pausedByHidden === false, '切回前台应自动恢复拉流');
  globalThis.__deskAbort();
  stream.end();
  if (runP && runP.catch) runP.catch(() => {});
}

if (fail) process.exit(1);
process.exit(0);
`
