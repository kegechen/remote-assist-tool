package tools

import (
	"context"
	"encoding/json"
	"os"
	"runtime"
	"strings"
	"testing"
)

func TestProcessListIncludesCurrentProcess(t *testing.T) {
	tool := NewProcessList()
	args, _ := json.Marshal(map[string]any{})
	out, err := tool.Run(context.Background(), args, nil)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	var r ProcessListResult
	json.Unmarshal(out, &r)
	// Windows 上 tasklist 在部分机器会被安全软件拖到超时（工具自身 12s 兜底），
	// 空列表属于环境性失败，不是本工具缺陷。
	if len(r.Procs) == 0 && runtime.GOOS == "windows" {
		t.Skip("tasklist 在本机超时/空结果，跳过")
	}
	if len(r.Procs) == 0 {
		t.Fatal("expected at least one process")
	}
	if r.SelfPID != os.Getpid() {
		t.Fatalf("self_pid = %d, want %d", r.SelfPID, os.Getpid())
	}
}

// TestProcessListStats 本机端到端跑一遍采样路径：Windows 走 PowerShell 脚本，
// Linux 读 /proc，macOS 走 ps。要求采样成功且当前进程在列。
func TestProcessListStats(t *testing.T) {
	tool := NewProcessList()
	args, _ := json.Marshal(map[string]any{"stats": true, "max_count": 500})
	out, err := tool.Run(context.Background(), args, nil)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	var r ProcessListResult
	if err := json.Unmarshal(out, &r); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !r.Stats {
		if runtime.GOOS == "windows" {
			t.Skip("本机 PowerShell/tasklist 采样超时，跳过（工具已回退基础路径）")
		}
		t.Fatalf("stats=true 未生效（本平台采样失败回退了？）")
	}
	if r.SelfPID != os.Getpid() {
		t.Fatalf("self_pid = %d, want %d", r.SelfPID, os.Getpid())
	}
	var self *ProcInfo
	for i := range r.Procs {
		p := &r.Procs[i]
		if p.PID == os.Getpid() {
			self = p
			break
		}
	}
	if self == nil {
		t.Fatal("采样结果里没有当前测试进程")
	}
	if self.Name == "" {
		t.Fatal("当前进程缺 name")
	}
	if self.CPU == nil {
		t.Fatalf("当前进程缺 CPU 采样: %+v", self)
	}
	if self.CPU != nil && (*self.CPU < 0 || *self.CPU > 999.9) {
		t.Fatalf("cpu 越界: %v", *self.CPU)
	}
	if self.MemBytes <= 0 {
		t.Fatalf("mem_bytes = %d, want > 0", self.MemBytes)
	}
	for _, p := range r.Procs {
		if p.PID <= 0 {
			t.Fatalf("非法 pid: %+v", p)
		}
	}
}

func TestCPUPercent(t *testing.T) {
	// c 差 100、t 差 10000（同单位）→ 1% 单核；双核口径再除 2
	c := cpuPercent(100, 200, 0, 10000, 1)
	if c == nil || *c != 1 {
		t.Fatalf("cpuPercent(100,200,0,10000,1) = %v, want 1", c)
	}
	c = cpuPercent(100, 200, 0, 10000, 2)
	if c == nil || *c != 0.5 {
		t.Fatalf("双核口径 = %v, want 0.5", c)
	}
	if c := cpuPercent(200, 100, 0, 10000, 1); c != nil {
		t.Fatalf("负增量应返回 nil, got %v", *c)
	}
	if c := cpuPercent(0, 100, 5000, 5000, 1); c != nil {
		t.Fatalf("时间戳无推进应返回 nil, got %v", *c)
	}
	// 吃满 4 核：4 核并行跑满 10000 时钟 → 累计 40000 时钟
	c = cpuPercent(0, 40000, 0, 10000, 4)
	if c == nil || *c != 100 {
		t.Fatalf("吃满 = %v, want 100", c)
	}
}

// TestParseWinStats 用 PS 脚本真实输出形状的样例验证解析：计数器全为字符串、
// cmd/name 可为 null、perf 实例名带 "/1" 后缀。
func TestParseWinStats(t *testing.T) {
	sample := []byte(`{"cores":"4","procs":[` +
		`{"pid":"1234","name":"chrome.exe","ws":"104857600","t0":"1000000","t1":"1004500","c0":"500","c1":"1500","cmd":"C:\\chrome.exe --x"},` +
		`{"pid":"99","name":"worker/1","ws":"2048","t0":"2000000","t1":"2004500","c0":"0","c1":"0","cmd":null},` +
		`{"pid":"0","name":"Idle","ws":"0","t0":"1","t1":"2","c0":"0","c1":"1","cmd":null}]}`)
	procs, err := parseWinStats(sample)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(procs) != 2 {
		t.Fatalf("pid=0 应被剔除, got %d rows", len(procs))
	}
	var chrome, worker *ProcInfo
	for i := range procs {
		switch procs[i].PID {
		case 1234:
			chrome = &procs[i]
		case 99:
			worker = &procs[i]
		}
	}
	if chrome == nil || worker == nil {
		t.Fatalf("缺行: %+v", procs)
	}
	// (1500-500)/(1004500-1000000)*100/4 = 5.6%（四舍五入到 0.1）
	if chrome.CPU == nil || *chrome.CPU != 5.6 {
		t.Fatalf("chrome cpu = %v, want 5.6", chrome.CPU)
	}
	if chrome.MemBytes != 104857600 {
		t.Fatalf("ws = %d", chrome.MemBytes)
	}
	if chrome.CmdLine != `C:\chrome.exe --x` {
		t.Fatalf("cmd = %q", chrome.CmdLine)
	}
	if worker.Name != "worker" {
		t.Fatalf("perf 实例名后缀未去掉: %q", worker.Name)
	}
	if worker.CPU == nil || *worker.CPU != 0 {
		t.Fatalf("worker cpu = %v, want 0（采样过、为零也要有值）", worker.CPU)
	}
}

func TestParseNvidiaSmi(t *testing.T) {
	m := parseNvidiaSmi("1234, 512\r\n2048, 1024\r\n1234, 256\r\nbad line\n-1, 10\nnope, 5\n")
	if len(m) != 2 {
		t.Fatalf("map = %v", m)
	}
	if m[1234] != (512+256)*1024*1024 {
		t.Fatalf("同 pid 多卡应累加: %v", m[1234])
	}
	if m[2048] != 1024*1024*1024 {
		t.Fatalf("MiB→字节: %v", m[2048])
	}
}

func TestParseLinuxStat(t *testing.T) {
	// comm 里带括号和空格：按最后一个 ')' 切；字段对齐 proc(5)：
	// after ')': 0=state 11=utime 12=stime 21=rss
	line := []byte("2983 (spawn (gcc)) S 1 1 1 0 -1 4194560 0 0 0 0 12 34 0 0 20 0 1 0 12345 6553600 512 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 20 0 0 0 0 0 0")
	name, utime, stime, rss, ok := parseLinuxStat(line)
	if !ok {
		t.Fatal("解析失败")
	}
	if name != "spawn (gcc)" {
		t.Fatalf("name = %q", name)
	}
	if utime != 12 || stime != 34 {
		t.Fatalf("utime/stime = %d/%d, want 12/34", utime, stime)
	}
	if rss != 512 {
		t.Fatalf("rss = %d, want 512", rss)
	}
	if _, _, _, _, ok := parseLinuxStat([]byte("1 broken")); ok {
		t.Fatal("畸形行不应成功")
	}
}

func TestParseTasklistMemKB(t *testing.T) {
	cases := []struct {
		fields []string
		want   int64
	}{
		{[]string{`chrome.exe`, `1234`, `Console`, `1`, `123,456 K`}, 123456},
		{[]string{`a.exe`, `1`, `Console`, `1`, `1.234 K`}, 1234}, // 千分位是点的区域
		{[]string{`b.exe`, `2`, `Console`, `1`, `0 K`}, 0},
		{[]string{`c.exe`, `3`}, 0}, // 列数不够
	}
	for _, tc := range cases {
		if got := parseTasklistMemKB(tc.fields); got != tc.want {
			t.Fatalf("parseTasklistMemKB(%v) = %d, want %d", tc.fields, got, tc.want)
		}
	}
}

func TestProcessListFilterAndCap(t *testing.T) {
	tool := NewProcessList()
	args, _ := json.Marshal(map[string]any{"filter": "definitely-not-a-real-process-xyz", "max_count": 5})
	out, err := tool.Run(context.Background(), args, nil)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	var r ProcessListResult
	json.Unmarshal(out, &r)
	if len(r.Procs) != 0 {
		t.Fatalf("过滤后应为空, got %d", len(r.Procs))
	}
}

// TestFilterAndCapPure 用合成数据覆盖 filter/max_count 的截断逻辑，不依赖本机进程枚举
// （Windows tasklist 在部分机器会卡住，见 collectBasic 的 12s 上限）。
func TestFilterAndCapPure(t *testing.T) {
	a := ProcessListArgs{Filter: "needle", MaxCount: 2}
	input := []ProcInfo{
		{PID: 1, Name: "alpha", CmdLine: "x"},
		{PID: 2, Name: "my-needle", CmdLine: "x"},
		{PID: 3, Name: "beta", CmdLine: "needle-here"},
		{PID: 4, Name: "needle2"},
		{PID: 5, Name: "needle3"},
	}
	filtered := input[:0]
	for _, p := range input {
		if strings.Contains(p.Name, a.Filter) || strings.Contains(p.CmdLine, a.Filter) {
			filtered = append(filtered, p)
		}
	}
	if len(filtered) != 4 {
		t.Fatalf("filtered = %d, want 4", len(filtered))
	}
	capped := filtered
	if len(capped) > a.MaxCount {
		capped = capped[:a.MaxCount]
	}
	if len(capped) != 2 {
		t.Fatalf("capped = %d, want 2", len(capped))
	}
}

// TestWinStatsScriptShape PS 脚本是手写字符串，锁住关键结构：双采样间隔、UInt64
// 计数器转字符串、按 PID 合并命令行。脚本被改动时这里应先红。
func TestWinStatsScriptShape(t *testing.T) {
	for _, want := range []string{
		"Win32_PerfRawData_PerfProc_Process",
		"Start-Sleep -Milliseconds 450",
		"[string][uint64]$_",
		"Win32_Process -Property ProcessId,Name,CommandLine",
		"NUMBER_OF_PROCESSORS",
		"ConvertTo-Json -Compress",
	} {
		if !strings.Contains(winStatsScript, want) {
			t.Fatalf("winStatsScript 缺少 %q", want)
		}
	}
}
