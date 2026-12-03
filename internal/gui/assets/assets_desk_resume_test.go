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

// TestWebAssetsDeskResumeFrame 锁定「切走桌面页只是停流、不清画面」的行为：
// 曾经 deskAbort 会 clearRect 画布并把状态置成 loading，切回标签后只能看到
// 「正在获取画面…」的空屏。这里在 node 里执行真实页面脚本，驱动 openTab/activateTab
// 与 deskAbort/deskStart，断言最后一帧保留、状态为 resume、且不出现 loading 遮罩。
func TestWebAssetsDeskResumeFrame(t *testing.T) {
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
globalThis.__deskState = typeof deskState !== 'undefined' ? deskState : null;
globalThis.__deskAbort = typeof deskAbort !== 'undefined' ? deskAbort : null;
globalThis.__deskStart = typeof deskStart !== 'undefined' ? deskStart : null;
globalThis.__openTab = typeof openTab !== 'undefined' ? openTab : null;
globalThis.__activateTab = typeof activateTab !== 'undefined' ? activateTab : null;
globalThis.__resetRemoteState = typeof resetRemoteState !== 'undefined' ? resetRemoteState : null;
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
	harness.WriteString(deskResumeDriver)

	f := filepath.Join(t.TempDir(), "desk_resume_harness.mjs")
	if err := os.WriteFile(f, []byte(harness.String()), 0o600); err != nil {
		t.Fatalf("写 harness 失败: %v", err)
	}
	cmd := exec.Command(node, f)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("桌面页末帧保留验证失败:\n%s\n%v", string(out), err)
	}
	t.Logf("桌面页末帧保留验证输出:\n%s", string(out))
}

const deskResumeDriver = `
const f = path.join(os.tmpdir(), 'ra_desk_' + process.pid + '.mjs');
writeFileSync(f, SRC);
try { await import(pathToFileURL(f).href); }
catch (e) { say('FAIL: script 顶层执行失败 → ' + e.constructor.name + ': ' + e.message); process.exit(1); }

let fail = 0;
const need = (cond, msg) => { if (!cond) { say('FAIL: ' + msg); fail = 1; } };

// 用可控 canvas/ctx 替换 #deskCv，统计 clearRect 次数
let clears = 0;
const ctx2d = {
  clearRect() { clears++; },
  drawImage() {}, setTransform() {}, reset() {}, fillRect() {},
  save() {}, restore() {}, beginPath() {}, closePath() {}, arc() {}, fill() {},
  getImageData() { return { data: new Uint8Array(4), width: 1, height: 1 }; },
};
const cvMock = {
  width: 640, height: 360, style: {}, dataset: {}, classList: { add() {}, remove() {}, contains() { return false } },
  getContext() { return ctx2d; }, addEventListener() {}, removeEventListener() {},
  getBoundingClientRect() { return { left: 0, top: 0, width: 640, height: 360 }; },
  focus() {}, toBlob() {}, requestFullscreen() {},
};
// 页面脚本每次 querySelector 都会拿到新代理，这里按选择器缓存，保证 dataset/文案可观察
const realQ = document.querySelector;
const qcache = new Map();
const q = (s) => (qcache.has(s) ? qcache.get(s) : (qcache.set(s, realQ(s)), qcache.get(s)));
document.querySelector = (s) => (s === '#deskCv' ? cvMock : q(s));

globalThis.__setPeer('u@DESKTOP-9PT3MJ9 Windows 10 amd64');
globalThis.__openTab('desk', '远程桌面', 'desk-box', () => {});
globalThis.__openTab('term', '终端', 'term-box', () => {});

const view = () => q('#desk-view');
const pill = () => q('#deskPillTxt');

// 场景 1：还没有任何画面时切走 —— 保持原来的 loading 文案
globalThis.__desk.hasFrame = false;
globalThis.__desk.ac = { abort() {} };
globalThis.__activateTab('desk');
globalThis.__activateTab('term');
need(view().dataset.s === 'loading', '无画面切走应保持 loading，实际 ' + view().dataset.s);

// 场景 2：已有画面时切走 —— 保留最后一帧，进入 resume，不得清空画布
clears = 0;
globalThis.__deskState('live', '');
globalThis.__desk.hasFrame = true;
globalThis.__desk.ac = { abort() {} };
globalThis.__activateTab('desk');
globalThis.__activateTab('term');
need(clears === 0, '切走时不应清空画布，实际 clearRect ' + clears + ' 次');
need(view().dataset.s === 'resume', '有画面切走应进入 resume，实际 ' + view().dataset.s);
need(pill().textContent === '恢复中…', '恢复态胶囊文案错误：' + pill().textContent);

// 场景 3：切回桌面页重新拉流 —— 首帧到达前不得清画面、不得显示 loading
globalThis.__activateTab('desk');
const p = globalThis.__deskStart();
if (p && p.catch) p.catch(() => {});
need(view().dataset.s === 'resume', '重新拉流时不应回到 loading，实际 ' + view().dataset.s);
need(clears === 0, '重新拉流时不应清空画布，实际 clearRect ' + clears + ' 次');
// 停止在途拉流，避免 harness 继续跑
if (globalThis.__desk.ac) globalThis.__desk.ac.abort();
globalThis.__desk.loopId++;
globalThis.__desk.running = false;

// 场景 4：换远端后旧帧必须丢弃，不能把上一台机器的画面当恢复帧
globalThis.__desk.hasFrame = true;
clears = 0;
globalThis.__resetRemoteState();
need(globalThis.__desk.hasFrame === false, '换远端后 hasFrame 未复位');
need(clears === 1, '换远端后应清空旧画面，实际 clearRect ' + clears + ' 次');

if (fail) process.exit(1);
say('DESK RESUME OK');
process.exit(0);
`
