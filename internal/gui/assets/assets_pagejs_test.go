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

// TestWebAssetsPageJS 在 node 里真实执行 IndexHTML 的全部内嵌 script，并驱动
// loadProc 完整流程（四路采样合并、状态置位），捕捉 node --check 查不出的
// 运行时引用错误（如引用了未声明的变量）与合并逻辑回归。无 node 时跳过。
func TestWebAssetsPageJS(t *testing.T) {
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
	// 多个 <script> 块在浏览器里共享全局词法作用域，这里拼接成单模块以贴近该语义；
	// 同名顶层声明会像浏览器一样报错。
	var src strings.Builder
	for _, b := range blocks {
		src.WriteString(b)
		src.WriteString("\n;\n")
	}
	src.WriteString(`
globalThis.__loadProc = typeof loadProc !== 'undefined' ? loadProc : null;
globalThis.__procState = typeof procState !== 'undefined' ? procState : null;
globalThis.__setPeer = function (h) { peerHost = h; connected = true; };
`)

	var harness strings.Builder
	blkJSON, err := json.Marshal(src.String())
	if err != nil {
		t.Fatalf("序列化 script 块失败: %v", err)
	}
	// 顺序：环境 stub（无 import 依赖）→ SRC 常量 → 写文件并执行页面 script → 驱动断言
	harness.WriteString(harnessStubPrefix)
	harness.WriteString("const SRC = ")
	harness.Write(blkJSON)
	harness.WriteString(";\n")
	harness.WriteString(harnessDriver)

	f := filepath.Join(t.TempDir(), "page_harness.mjs")
	if err := os.WriteFile(f, []byte(harness.String()), 0o600); err != nil {
		t.Fatalf("写 harness 失败: %v", err)
	}
	cmd := exec.Command(node, f)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("页面级 JS 验证失败:\n%s\n%v", string(out), err)
	}
	t.Logf("页面级 JS 验证输出:\n%s", string(out))
}

// harnessStubPrefix 提供 fetch/DOM stub 并捕获浏览器全局；fetch 按 GUI API 形状
// 返回模拟数据：process_list 三行（含无 cmdline 的行），exec 按 argv 特征返回
// {stdout,stderr,exit_code}。与真实 share/MCP 的字段形状一致。
const harnessStubPrefix = `import { writeFileSync } from 'node:fs';
const say = (...a) => process.stdout.write(a.join(' ') + String.fromCharCode(10));
import { pathToFileURL } from 'node:url';
import os from 'node:os';
import path from 'node:path';
function makeEl() {
  const el = function () {};
  return new Proxy(el, {
    get: (t, p) => {
      if (p === Symbol.toPrimitive) return () => '';
      if (!(p in t)) t[p] = makeEl();
      return t[p];
    },
    set: (t, p, v) => { t[p] = v; return true; },
    apply: () => makeEl(),
  });
}
const el = makeEl();
globalThis.window = el;
globalThis.document = el;
globalThis.matchMedia = () => ({ matches: false, addEventListener: () => {}, removeEventListener: () => {} });
globalThis.EventSource = class { constructor() { this.addEventListener = () => {}; } close() {} };
globalThis.ResizeObserver = class { observe() {} unobserve() {} disconnect() {} };
globalThis.PtyTerm = makeEl();
globalThis.localStorage = { getItem: () => null, setItem: () => {} };
try { Object.defineProperty(globalThis, 'navigator', { value: el, configurable: true }); } catch {}
globalThis.location = { hash: '', search: '?token=x', pathname: '/' };
globalThis.history = el;
globalThis.alert = () => {};
globalThis.confirm = () => false;
globalThis.prompt = () => null;
const PROC_WIN_CPU_ROWS = [
  { pid: 100, name: 'alpha.exe', cpu: 3.2, mem: 12345678 },
  { pid: 200, name: 'beta.exe', cpu: 0.5, mem: 9876543 },
];
const PROC_WIN_CMD_ROWS = [
  { pid: 100, cmd: 'C:\\\\alpha.exe -x' },
  { pid: 200, cmd: 'C:\\\\beta.exe' },
  { pid: 300, cmd: 'C:\\\\gamma.exe' },
];
const PL = {
  procs: [
    { pid: 100, name: 'alpha.exe', user: 'u1', cmdline: 'C:\\\\alpha.exe -x', mem_bytes: 12345678 },
    { pid: 200, name: 'beta.exe', user: '', cmdline: '', mem_bytes: 9876543 },
    { pid: 300, name: 'gamma.exe' },
  ],
  total: 3, truncated: false, stats: false, self_pid: 4321,
};
globalThis.fetch = async (p, opts) => {
  let body = {};
  try { body = JSON.parse(opts.body); } catch {}
  if (p === '/api/status') {
    return { json: async () => ({ ok: true, connected: true, peer_host: 'u@DESKTOP Windows 10 amd64', peer_version: 'v1.4.0-1', proto_version: '2' }), ok: true };
  }
  let text = {};
  if (p === '/api/call') {
    if (body.tool === 'process_list') text = PL;
    else if (body.tool === 'exec') {
      const cmd = (body.args.argv || []).join(' ');
      if (cmd.includes('Get-CimInstance Win32_Process')) text = { stdout: JSON.stringify(PROC_WIN_CMD_ROWS), stderr: '', exit_code: 0 };
      else if (cmd.includes('Get-Process')) text = { stdout: JSON.stringify(PROC_WIN_CPU_ROWS), stderr: '', exit_code: 0 };
      else if (cmd.includes('nvidia-smi')) text = { stdout: '', stderr: '', exit_code: 1 };
      else text = { stdout: '', stderr: '', exit_code: 0 };
    }
  }
  const payload = { ok: true, result: { content: [{ type: 'text', text: JSON.stringify(text) }] } };
  return { json: async () => payload, ok: true };
};
`

// harnessDriver 写入并执行页面 script（须在 SRC 声明之后）、设置对端为 Windows、
// 驱动 loadProc 并断言合并结果。
const harnessDriver = `
const f = path.join(os.tmpdir(), 'ra_page_' + process.pid + '.mjs');
writeFileSync(f, SRC);
try { await import(pathToFileURL(f).href); }
catch (e) { say('FAIL: script 顶层执行失败 → ' + e.constructor.name + ': ' + e.message); process.exit(1); }
say('顶层执行: OK');
globalThis.__procState.loading = false;
globalThis.__setPeer('u@DESKTOP-9PT3MJ9 Windows 10 amd64');
await new Promise(r => setTimeout(r, 50));
await globalThis.__loadProc(false);
const ps = globalThis.__procState;
const rows = ps.rows;
const a = rows.find(r => r.pid === 100), b = rows.find(r => r.pid === 200), g = rows.find(r => r.pid === 300);
say('loadProc: rows=' + rows.length + ' stats=' + ps.stats + ' gpu=' + ps.gpu + ' selfPid=' + ps.selfPid + ' total=' + ps.total);
say('alpha: cpu=' + a.cpu + ' mem=' + a.mem + ' cmd="' + a.cmdline + '"');
say('beta : cpu=' + b.cpu + ' mem=' + b.mem + ' cmd="' + b.cmdline + '"');
say('gamma: cpu=' + g.cpu + ' mem=' + g.mem + ' cmd="' + g.cmdline + '"');
let fail = 0;
const need = (cond, msg) => { if (!cond) { say('FAIL: ' + msg); fail = 1; } };
need(rows.length === 3, 'rows 数量');
need(ps.selfPid === 4321, 'selfPid');
need(a.cpu !== null && b.cpu !== null, 'CPU 采样未合并');
need(a.mem > 0 && b.mem > 0, '内存未合并');
need(a.cmdline === 'C:\\\\alpha.exe -x', '命令行未合并');
need(g.cmdline === 'C:\\\\gamma.exe', '无 cmdline 行的命令行补全失败');
need(ps.stats === true, 'statsMode 未置位');
need(ps.total === 3, 'total');

// 静默自动刷新时：即使 exec 采样比 process_list 晚到，也不得把已有 CPU/命令行/stats 清空闪烁
const origFetch = globalThis.fetch;
let midStats = null, midCpu = null, midCmd = null;
globalThis.fetch = async (url, opts) => {
  const body = JSON.parse(opts.body);
  if (body.tool === 'exec') {
    await new Promise(r => setTimeout(r, 40));
    if (midStats === null) {
      const aMid = ps.rows.find(r => r.pid === 100);
      midStats = ps.stats;
      midCpu = aMid ? aMid.cpu : null;
      midCmd = aMid ? aMid.cmdline : '';
    }
  }
  return origFetch(url, opts);
};
await globalThis.__loadProc(true);
globalThis.fetch = origFetch;
need(midStats === true, '静默刷新期间 stats 不应闪退为 false，实际 ' + midStats);
need(midCpu !== null, '静默刷新期间 CPU 不应被清空为 null');
need(midCmd === 'C:\\\\alpha.exe -x', '静默刷新期间命令行不应被清空，实际 ' + midCmd);

if (fail) process.exit(1);
say('PAGE JS OK');
process.exit(0);
`
