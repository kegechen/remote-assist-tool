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

// TestWebAssetsProcAutoRefresh 锁定进程页的 2 秒自动刷新：只在标签活动时触发，
// 离开标签立即停止，加载中的重复刷新被忽略。
func TestWebAssetsProcAutoRefresh(t *testing.T) {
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
globalThis.__openTab = typeof openTab !== 'undefined' ? openTab : null;
globalThis.__activateTab = typeof activateTab !== 'undefined' ? activateTab : null;
globalThis.__procState = typeof procState !== 'undefined' ? procState : null;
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
	harness.WriteString(procAutoDriver)

	f := filepath.Join(t.TempDir(), "proc_auto_harness.mjs")
	if err := os.WriteFile(f, []byte(harness.String()), 0o600); err != nil {
		t.Fatalf("写 harness 失败: %v", err)
	}
	cmd := exec.Command(node, f)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("进程页自动刷新验证失败:\n%s\n%v", string(out), err)
	}
	t.Logf("进程页自动刷新验证输出:\n%s", string(out))
}

const procAutoDriver = `
const qcache = new Map();
const realQ = document.querySelector;
document.querySelector = (s) => { if (!qcache.has(s)) qcache.set(s, realQ(s)); return qcache.get(s); };
const q = (s) => qcache.get(s);

const f = path.join(os.tmpdir(), 'ra_proc_' + process.pid + '.mjs');
writeFileSync(f, SRC);
try { await import(pathToFileURL(f).href); }
catch (e) { say('FAIL: script 顶层执行失败 → ' + e.constructor.name + ': ' + e.message); process.exit(1); }

let fail = 0;
const need = (cond, msg) => { if (!cond) { say('FAIL: ' + msg); fail = 1; } };
const sleep = ms => new Promise(r => setTimeout(r, ms));

globalThis.__setPeer('u@DESKTOP-9PT3MJ9 Windows 10 amd64');

// 统计 process_list 调用次数（每次刷新至少一次）
let calls = 0;
const realFetch = globalThis.fetch;
globalThis.fetch = async (p, opts) => {
  if (p === '/api/call') { try { const b = JSON.parse(opts.body); if (b.tool === 'process_list') calls++; } catch {} }
  return realFetch(p, opts);
};

// 1) 打开进程页：活动标签应自动刷新（2s 计时）
globalThis.__openTab('proc', '进程', 'proc-box', () => {});
await sleep(2600);
need(calls >= 1, '进程页活动时应在 2s 内自动刷新，实际调用 ' + calls + ' 次');

// 2) 加载中的重复刷新必须被忽略
const before = calls;
q('#procRefresh').onclick();
q('#procRefresh').onclick();
need(calls - before <= 1, '加载中重复点击刷新应被忽略，期间新增 ' + (calls - before) + ' 次');

// 3) 离开进程标签后停止自动刷新
globalThis.__activateTab('term');
await sleep(300);
const afterLeave = calls;
await sleep(2600);
need(calls === afterLeave, '离开进程标签后不应再自动刷新（新增 ' + (calls - afterLeave) + ' 次）');

if (fail) process.exit(1);
say('PROC AUTO OK');
process.exit(0);
`
