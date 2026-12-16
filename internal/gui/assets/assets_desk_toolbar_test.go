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

// TestWebAssetsDeskToolbar 锁定工具栏新交互：第二排默认收起、点「更多」展开、
// 连接时长按秒走、信号颜色随延迟/丢包变化、状态面板包含约定的全部字段。
func TestWebAssetsDeskToolbar(t *testing.T) {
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
	// 防止 #desk-bar 漏闭合导致 #desk-view 被吞进水平 flex 工具栏
	html := string(IndexHTML)
	barStart := strings.Index(html, `<div id="desk-bar">`)
	viewStart := strings.Index(html, `<div id="desk-view"`)
	if barStart < 0 || viewStart <= barStart {
		t.Fatalf("未找到 #desk-bar 或 #desk-view 顺序异常: bar=%d view=%d", barStart, viewStart)
	}
	seg := html[barStart:viewStart]
	opens := strings.Count(seg, "<div")
	closes := strings.Count(seg, "</div>")
	if opens != closes {
		t.Fatalf("#desk-bar 到 #desk-view 之间的 div 标签未闭合: open=%d close=%d（会导致画面和工具栏排在同一行）", opens, closes)
	}
	var src strings.Builder
	for _, b := range blocks {
		src.WriteString(b)
		src.WriteString("\n;\n")
	}
	src.WriteString(`
globalThis.__desk = typeof desk !== 'undefined' ? desk : null;
globalThis.__deskState = typeof deskState !== 'undefined' ? deskState : null;
globalThis.__deskHEVC = typeof deskHEVCCodecStrings !== 'undefined' ? deskHEVCCodecStrings : null;
globalThis.__deskH264 = typeof deskH264CodecStrings !== 'undefined' ? deskH264CodecStrings : null;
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
	harness.WriteString(deskToolbarDriver)

	f := filepath.Join(t.TempDir(), "desk_toolbar_harness.mjs")
	if err := os.WriteFile(f, []byte(harness.String()), 0o600); err != nil {
		t.Fatalf("写 harness 失败: %v", err)
	}
	cmd := exec.Command(node, f)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("工具栏交互验证失败:\n%s\n%v", string(out), err)
	}
	t.Logf("工具栏交互验证输出:\n%s", string(out))
}

const deskToolbarDriver = `
// 按选择器缓存元素，让页面脚本与断言看到同一个（代理）元素
const qcache = new Map();
const realQ = document.querySelector;
document.querySelector = (s) => { if (!qcache.has(s)) qcache.set(s, realQ(s)); return qcache.get(s); };
const q = (s) => qcache.get(s);

const f = path.join(os.tmpdir(), 'ra_bar_' + process.pid + '.mjs');
writeFileSync(f, SRC);
try { await import(pathToFileURL(f).href); }
catch (e) { say('FAIL: script 顶层执行失败 → ' + e.constructor.name + ': ' + e.message); process.exit(1); }

let fail = 0;
const need = (cond, msg) => { if (!cond) { say('FAIL: ' + msg); fail = 1; } };
const fire = (el) => el.onclick({ stopPropagation() {} });

globalThis.__setPeer('alice@workstation Windows 11 amd64');

// 0) HEVC codec level 随分辨率分档，避免 4K 用 L93 被解码器拒绝
need(globalThis.__deskHEVC(1280)[0] === 'hev1.1.6.L93.B0', '720p 应使用 L93，实际 ' + globalThis.__deskHEVC(1280)[0]);
need(globalThis.__deskHEVC(1920)[0] === 'hev1.1.6.L120.B0', '1080p 应使用 L120，实际 ' + globalThis.__deskHEVC(1920)[0]);
need(globalThis.__deskHEVC(2560)[0] === 'hev1.1.6.L150.B0', '2K 应使用 L150，实际 ' + globalThis.__deskHEVC(2560)[0]);
need(globalThis.__deskHEVC(3840)[0] === 'hev1.1.6.L153.B0', '4K 应使用 L153，实际 ' + globalThis.__deskHEVC(3840)[0]);
need(globalThis.__deskHEVC(3840)[1].indexOf('hvc1.1.6.L153') === 0, '应同时提供 hvc1 变体');

// 0b) H.264 codec level 同样随分辨率分档，避免 1080p/4K 硬编码 720p Baseline 42E01F
need(globalThis.__deskH264(1280)[0] === 'avc1.4D401F', '720p H.264 应优先 Main 3.1，实际 ' + globalThis.__deskH264(1280)[0]);
need(globalThis.__deskH264(1920)[0] === 'avc1.4D402A', '1080p H.264 应优先 Main 4.2，实际 ' + globalThis.__deskH264(1920)[0]);
need(globalThis.__deskH264(2560)[0] === 'avc1.4D4032', '2K H.264 应优先 Main 5.0，实际 ' + globalThis.__deskH264(2560)[0]);
need(globalThis.__deskH264(3840)[0] === 'avc1.4D4033', '4K H.264 应优先 Main 5.1，实际 ' + globalThis.__deskH264(3840)[0]);
need(globalThis.__deskH264(3840).includes('avc1.42E01F'), '高分辨率列表末尾应保留 avc1.42E01F 兜底');

// 1) 默认收起
need(q('#deskMoreTxt').textContent === '更多', '第二排应默认收起（按钮文案=更多），实际 ' + q('#deskMoreTxt').textContent);
need(q('#deskMore').dataset.open === 'false', '默认应处于收起态');

// 2) 展开 / 再收起
fire(q('#deskMore'));
need(q('#deskMoreTxt').textContent === '收起', '展开后按钮应显示收起，实际 ' + q('#deskMoreTxt').textContent);
need(q('#deskMore').dataset.open === 'true', '展开后应处于展开态');
fire(q('#deskMore'));
need(q('#deskMoreTxt').textContent === '更多', '再次点击应回到更多');

// 3) 连接时长：设置为 61 秒前，等一个 1s tick
globalThis.__desk.sessStart = Date.now() - 61000;
globalThis.__deskState('live', '');
await new Promise(r => setTimeout(r, 1200));
need(/^00:01:0[12]$/.test(q('#deskClock').textContent), '连接时长格式错误：' + q('#deskClock').textContent);

// 4) 信号颜色：高延迟 → bad；恢复 → ok
globalThis.__desk.rtt = 260;
await new Promise(r => setTimeout(r, 1100));
need(q('#deskSig').dataset.s === 'bad', '高延迟应为 bad，实际 ' + q('#deskSig').dataset.s);
globalThis.__desk.rtt = 20;
await new Promise(r => setTimeout(r, 1100));
need(q('#deskSig').dataset.s === 'ok', '低延迟应恢复 ok，实际 ' + q('#deskSig').dataset.s);

// 5) 状态面板字段
Object.assign(globalThis.__desk, { mode: 'H.265', encId: 3, capId: 1, procMs: 12, bps: 3 * 1024 * 1024, fps: '24.5', res: '1632x918（源 1920x1080）', seqGot: 120, seqGap: 1, rtt: 20, dec: { h265: 'hw', h264: 'hw' } });
fire(q('#deskSig'));
const html = q('#deskInfo').innerHTML || '';
need(q('#deskInfo').hidden === false, '点击信号应展开状态面板');
for (const kw of ['远端系统', 'alice@workstation', '网络延时', '帧延时', '丢帧率', '实时帧率', '24.5 fps', '画面分辨率', '1632x918', '带宽占用', '编解码器', '编码模式', '采集方式', '硬编 QSV', '浏览器硬解', 'H.265', 'DXGI 桌面复制']) {
  need(html.indexOf(kw) >= 0, '状态面板缺少字段：' + kw);
}
need(/0\.[0-9]%/.test(html), '丢包率未显示百分比');
need(/3\.0 MB\/s/.test(html), '带宽未换算为 MB/s');

if (fail) process.exit(1);
say('DESK TOOLBAR OK');
process.exit(0);
`
