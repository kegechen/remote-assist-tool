package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/remote-assist/tool/internal/agent"
)

type ProcessListArgs struct {
	Filter   string `json:"filter,omitempty"`
	MaxCount int    `json:"max_count,omitempty"`
	// Stats 为 true 时额外采样每进程 CPU/内存（并把 NVIDIA 计算进程的显存带回来），
	// 代价是多几百毫秒到数秒。旧版 share 不认识该参数会静默忽略——结果里既没有
	// cpu/mem_bytes 字段也没有 stats 标志，调用方按 stats 判断。
	Stats bool `json:"stats,omitempty"`
}

type ProcInfo struct {
	PID     int    `json:"pid"`
	Name    string `json:"name"`
	CmdLine string `json:"cmdline,omitempty"`
	User    string `json:"user,omitempty"`
	// CPU 占全机算力的百分比（100 = 吃满全部逻辑核，任务管理器口径）。用指针区分
	// 「采样过、恰好 0」与「未采样」。
	CPU *float64 `json:"cpu,omitempty"`
	// MemBytes 物理内存占用（Windows 工作集 / Linux RSS / macOS RSS），字节。
	MemBytes int64 `json:"mem_bytes,omitempty"`
	// GPUMemBytes NVIDIA 计算进程的显存占用（nvidia-smi），字节；仅 Windows/Linux 尝试。
	GPUMemBytes int64 `json:"gpu_mem_bytes,omitempty"`
}

type ProcessListResult struct {
	Procs     []ProcInfo `json:"procs"`
	Total     int        `json:"total,omitempty"`
	Truncated bool       `json:"truncated,omitempty"`
	// Stats=true 表示本次做过 CPU/内存采样，各行 CPU/MemBytes 有效。
	Stats bool `json:"stats,omitempty"`
	// SelfPID 本 share 进程的 PID。网页界面对它做「结束进程」前要弹确认：
	// 杀掉它连接立刻就断了。
	SelfPID int `json:"self_pid,omitempty"`
}

const (
	defaultProcessMaxCount = 50
	// statsSampleGap 两次采样间隔：太短抖动大，太长刷新慢，450ms 是精度与延迟的折中。
	statsSampleGap = 450 * time.Millisecond
	// statsTimeout 采样链路自带的上限：CIM/PowerShell 在被安全软件拖慢的机器上可能
	// 很慢（本机实测 Win32_Process 枚举 >2 分钟），不能让一次 process_list 干等。
	// 超过就直接回退基础路径；agent 端 process_list 的兜底是 30s，这里留足余量。
	statsTimeout = 10 * time.Second
	// listTimeout 给 tasklist/ps 兜底。tasklist 在部分 Windows 机器（安全软件扫描）
	// 上会卡几十秒甚至更久，不能让一条工具调用无限等——超时就当采不到，返回空列表。
	listTimeout = 8 * time.Second
)

type ProcessListTool struct{}

func NewProcessList() *ProcessListTool  { return &ProcessListTool{} }
func (t *ProcessListTool) Name() string { return "process_list" }

func (t *ProcessListTool) Run(ctx context.Context, raw json.RawMessage, _ agent.StreamSink) (json.RawMessage, error) {
	var a ProcessListArgs
	json.Unmarshal(raw, &a)
	var procs []ProcInfo
	stats := false
	if a.Stats {
		sctx, cancel := context.WithTimeout(ctx, statsTimeout)
		list, err := collectWithStats(sctx)
		cancel()
		if err == nil && len(list) > 0 {
			procs = list
			stats = true
			sort.Slice(procs, func(i, j int) bool { return procs[i].PID < procs[j].PID })
		}
	}
	if !stats {
		procs = collectBasic(ctx)
	}
	procs = attachGPU(ctx, procs, stats)
	if a.Filter != "" {
		filtered := procs[:0]
		for _, p := range procs {
			if strings.Contains(p.Name, a.Filter) || strings.Contains(p.CmdLine, a.Filter) {
				filtered = append(filtered, p)
			}
		}
		procs = filtered
	}

	maxCount := a.MaxCount
	if maxCount <= 0 {
		maxCount = defaultProcessMaxCount
	}
	total := len(procs)
	truncated := false
	if len(procs) > maxCount {
		procs = procs[:maxCount]
		truncated = true
	}
	return json.Marshal(ProcessListResult{Procs: procs, Total: total, Truncated: truncated, Stats: stats, SelfPID: os.Getpid()})
}

// collectBasic 轻量路径（也是采样路径失败时的回退）：Windows 用 tasklist 拿
// 名字/PID/内存，POSIX 用 ps 拿名字/PID/用户/命令行。不做 CPU 采样。
func collectBasic(ctx context.Context) []ProcInfo {
	var procs []ProcInfo
	ctx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()
	if runtime.GOOS == "windows" {
		// 优先用 PowerShell Get-Process（本机实测 ~60ms）；tasklist CSV 在部分机器
		// 被安全软件拖到几十秒甚至更久，留作 PS 不可用时的回退。
		if list, err := windowsBasicViaPS(ctx); err == nil && len(list) > 0 {
			return list
		}
		out, err := exec.CommandContext(ctx, "tasklist", "/FO", "CSV", "/NH").Output()
		if err != nil {
			return procs
		}
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			fields := splitCSV(line)
			if len(fields) < 2 {
				continue
			}
			pid, _ := strconv.Atoi(fields[1])
			procs = append(procs, ProcInfo{PID: pid, Name: fields[0], MemBytes: parseTasklistMemKB(fields) * 1024})
		}
	} else {
		out, err := exec.CommandContext(ctx, "ps", "-eo", "pid=,user=,comm=,args=").Output()
		if err != nil {
			return procs
		}
		// 注：ps 输出本身已把 args 内的多空格压缩为单空格，cmdline 字段无法 100% 还原原始值；v1 acceptable。
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			line = strings.TrimSpace(line)
			parts := strings.Fields(line)
			if len(parts) < 3 {
				continue
			}
			pid, _ := strconv.Atoi(parts[0])
			procs = append(procs, ProcInfo{PID: pid, User: parts[1], Name: parts[2], CmdLine: strings.Join(parts[3:], " ")})
		}
	}
	return procs
}

// windowsBasicViaPS 用 Get-Process 代替 tasklist 做基础枚举。输出 CSV：
// pid,name,workingSetBytes。Get-Process 在本机 60ms 返回，tasklist 却可能卡几分钟。
func windowsBasicViaPS(ctx context.Context) ([]ProcInfo, error) {
	const script = `[Console]::OutputEncoding=[Text.Encoding]::UTF8
Get-Process -ErrorAction SilentlyContinue | ForEach-Object { '{0},{1},{2}' -f $_.Id,($_.ProcessName -replace ',',' '),$_.WorkingSet64 }`
	ctx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command", script).Output()
	if err != nil {
		return nil, err
	}
	var procs []ProcInfo
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		f := strings.SplitN(line, ",", 3)
		if len(f) != 3 {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimSpace(f[0]))
		if err != nil || pid <= 0 {
			continue
		}
		mem, _ := strconv.ParseInt(strings.TrimSpace(f[2]), 10, 64)
		procs = append(procs, ProcInfo{PID: pid, Name: strings.TrimSpace(f[1]), MemBytes: mem})
	}
	if len(procs) == 0 {
		return nil, fmt.Errorf("Get-Process 无输出")
	}
	return procs, nil
}

// parseTasklistMemKB 从 tasklist CSV 行提取内存列（如 "123,456 K"），失败返回 0。
// 不同区域可能用 ',' 或 '.' 做千分位，这里一律当分隔符去掉。
func parseTasklistMemKB(fields []string) int64 {
	if len(fields) < 5 {
		return 0
	}
	s := strings.TrimSpace(fields[4])
	s = strings.TrimSuffix(strings.TrimSpace(s), "K")
	s = strings.TrimSuffix(strings.TrimSpace(s), "B")
	s = strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(s), ",", ""), ".", "")
	kb, err := strconv.ParseInt(s, 10, 64)
	if err != nil || kb <= 0 {
		return 0
	}
	return kb
}

// collectWithStats 按平台选择采样实现；任何失败都交给调用方回退 collectBasic。
func collectWithStats(ctx context.Context) ([]ProcInfo, error) {
	switch runtime.GOOS {
	case "windows":
		return windowsStats(ctx)
	case "linux":
		return linuxStats(ctx)
	case "darwin":
		return darwinStats(ctx)
	default:
		return nil, fmt.Errorf("stats sampling not supported on %s", runtime.GOOS)
	}
}

// ---- Windows：PowerShell 双采样 ----
//
// 一条 PS 脚本内完成两次 Win32_PerfRawData_PerfProc_Process 采样（相隔
// statsSampleGap），CPU% 在 Go 侧用原始计数器差值计算。计数器是 UInt64，长跑进程
// 可能超出浮点精确范围，PS 侧一律转成字符串输出，Go 侧 ParseUint 后再做差，不丢精度。
// 权限不足/PS 缺失/被安全软件拦截时整体报错，回退 collectBasic。
const winStatsScript = `$ErrorActionPreference='SilentlyContinue'
[Console]::OutputEncoding=[Text.Encoding]::UTF8
function Snap{
  $h=@{}
  Get-CimInstance Win32_PerfRawData_PerfProc_Process -Property IDProcess,Name,PercentProcessorTime,TimeStamp_Sys100NS,WorkingSet | ForEach-Object {
    $id=[uint32]$_.IDProcess
    if($id -gt 0){ $h[$id]=@([string][uint64]$_.PercentProcessorTime,[string][uint64]$_.TimeStamp_Sys100NS,[string][uint64]$_.WorkingSet,[string]$_.Name) }
  }
  return $h
}
$s1=Snap
Start-Sleep -Milliseconds 450
$s2=Snap
$names=@{}
$cmds=@{}
Get-CimInstance Win32_Process -Property ProcessId,Name,CommandLine | ForEach-Object {
  $id=[uint32]$_.ProcessId
  $names[$id]=[string]$_.Name
  if($_.CommandLine){ $cmds[$id]=[string]$_.CommandLine }
}
$rows=@()
foreach($id in $s2.Keys){
  $a=$s1[$id]
  if(-not $a){ continue }
  $b=$s2[$id]
  $nm=[string]$names[$id]
  if(-not $nm){ $nm=[string]$b[3] }
  $rows += [pscustomobject]@{ pid=[string]$id; name=$nm; ws=$b[2]; t0=$a[1]; t1=$b[1]; c0=$a[0]; c1=$b[0]; cmd=$cmds[$id] }
}
$cores=[int]$env:NUMBER_OF_PROCESSORS
if($cores -le 0){ $cores=1 }
[pscustomobject]@{ cores=[string]$cores; procs=$rows } | ConvertTo-Json -Compress -Depth 3`

func windowsStats(ctx context.Context) ([]ProcInfo, error) {
	out, err := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command", winStatsScript).Output()
	if err != nil {
		return nil, fmt.Errorf("powershell sampling failed: %w", err)
	}
	return parseWinStats(out)
}

// parseWinStats 解析 winStatsScript 的 JSON 并就地算出每进程 CPU%（占全机算力）。
func parseWinStats(out []byte) ([]ProcInfo, error) {
	var envelope struct {
		Cores string           `json:"cores"`
		Procs []map[string]any `json:"procs"`
	}
	if err := json.NewDecoder(bytes.NewReader(out)).Decode(&envelope); err != nil {
		return nil, fmt.Errorf("decode PS sampling output: %w", err)
	}
	cores := parseU64(envelope.Cores)
	if cores == 0 {
		cores = uint64(runtime.NumCPU())
	}
	if cores == 0 {
		cores = 1
	}
	procs := make([]ProcInfo, 0, len(envelope.Procs))
	for _, m := range envelope.Procs {
		pid, _ := strconv.Atoi(strAny(m["pid"]))
		if pid <= 0 {
			continue
		}
		name := strAny(m["name"])
		// perf 实例名对同名义多进程带 "/1"、"/2" 后缀（如 chrome/1），还原成真实映像名
		if i := strings.LastIndex(name, "/"); i > 0 && isDigits(name[i+1:]) {
			name = name[:i]
		}
		p := ProcInfo{
			PID:      pid,
			Name:     name,
			CmdLine:  strAny(m["cmd"]),
			MemBytes: int64(parseU64(strAny(m["ws"]))),
		}
		if c := cpuPercent(parseU64(strAny(m["c0"])), parseU64(strAny(m["c1"])), parseU64(strAny(m["t0"])), parseU64(strAny(m["t1"])), float64(cores)); c != nil {
			p.CPU = c
		}
		procs = append(procs, p)
	}
	return procs, nil
}

// ---- Linux：直接读 /proc，两遍扫描做差 ----

type linuxSample struct {
	utime, stime uint64 // 时钟节拍
	rssPages     uint64
}

type linuxProcRaw struct {
	name, user, cmdline string
	sample              linuxSample
}

func linuxStats(ctx context.Context) ([]ProcInfo, error) {
	clkTck := linuxClkTck(ctx)
	pageSize := int64(os.Getpagesize())
	cores := runtime.NumCPU()
	if cores <= 0 {
		cores = 1
	}
	users := linuxUsernames()

	wall0 := time.Now()
	s1, err := linuxScanProcs(users)
	if err != nil {
		return nil, err
	}
	select {
	case <-time.After(statsSampleGap):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	s2, err := linuxScanProcs(users)
	if err != nil {
		return nil, err
	}
	wall1 := time.Now()
	dt := wall1.Sub(wall0)
	if dt <= 0 {
		dt = statsSampleGap
	}

	procs := make([]ProcInfo, 0, len(s2))
	for pid, b := range s2 {
		p := ProcInfo{PID: pid, Name: b.name, User: b.user, CmdLine: b.cmdline, MemBytes: int64(b.sample.rssPages) * pageSize}
		if a, ok := s1[pid]; ok {
			// 节拍 → 纳秒，让分子分母同单位（clkTck 不会为 0，见 linuxClkTck）
			tickNs := uint64(1000000000 / clkTck)
			c := cpuPercent(
				(a.sample.utime+a.sample.stime)*tickNs,
				(b.sample.utime+b.sample.stime)*tickNs,
				uint64(wall0.UnixNano()), uint64(wall1.UnixNano()),
				float64(cores),
			)
			if c != nil {
				p.CPU = c
			}
		}
		procs = append(procs, p)
	}
	return procs, nil
}

// linuxScanProcs 扫一遍 /proc/[0-9]*。单个进程读失败（正好退出、hidepid）就跳过，
// 不影响整体——两次扫描各自独立成立即可。
func linuxScanProcs(users map[int]string) (map[int]linuxProcRaw, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	out := make(map[int]linuxProcRaw, 256)
	for _, e := range entries {
		if !isDigits(e.Name()) {
			continue
		}
		pid, _ := strconv.Atoi(e.Name())
		if pid <= 0 {
			continue
		}
		if raw, ok := linuxReadProc(pid, users); ok {
			out[pid] = raw
		}
	}
	return out, nil
}

func linuxReadProc(pid int, users map[int]string) (linuxProcRaw, bool) {
	var raw linuxProcRaw
	base := "/proc/" + strconv.Itoa(pid)
	stat, err := os.ReadFile(base + "/stat")
	if err != nil {
		return raw, false
	}
	var ok bool
	raw.name, raw.sample.utime, raw.sample.stime, raw.sample.rssPages, ok = parseLinuxStat(stat)
	if !ok {
		return raw, false
	}
	if cmd, err := os.ReadFile(base + "/cmdline"); err == nil {
		raw.cmdline = strings.TrimSpace(strings.ReplaceAll(string(cmd), "\x00", " "))
	}
	raw.user = linuxUidUser(base, users)
	return raw, true
}

// parseLinuxStat 解析 /proc/<pid>/stat。comm（进程名）可能含空格和括号，必须按
// 「第一个 '(' 到最后一个 ')'」切片；其后相对位置：0=state 11=utime 12=stime 21=rss(页)。
func parseLinuxStat(stat []byte) (name string, utime, stime, rss uint64, ok bool) {
	s := string(stat)
	lp := strings.Index(s, "(")
	rp := strings.LastIndex(s, ")")
	if lp < 0 || rp < lp {
		return
	}
	name = s[lp+1 : rp]
	f := strings.Fields(s[rp+1:])
	if len(f) < 22 {
		return
	}
	utime = parseU64(f[11])
	stime = parseU64(f[12])
	rss = parseU64(f[21])
	ok = true
	return
}

// linuxUsernames 读 /etc/passwd 建 uid→名 映射，失败返回空表（回退显示 uid 数字）。
func linuxUsernames() map[int]string {
	out := map[int]string{}
	data, err := os.ReadFile("/etc/passwd")
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Split(line, ":")
		if len(f) < 3 {
			continue
		}
		uid, err := strconv.Atoi(f[2])
		if err != nil || uid < 0 {
			continue
		}
		if f[0] != "" {
			out[uid] = f[0]
		}
	}
	return out
}

// linuxUidUser 从 /proc/<pid>/status 的 Uid 行取真实 uid 并映射用户名。
func linuxUidUser(base string, users map[int]string) string {
	data, err := os.ReadFile(base + "/status")
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "Uid:") {
			continue
		}
		f := strings.Fields(strings.TrimPrefix(line, "Uid:"))
		if len(f) == 0 {
			return ""
		}
		uid, err := strconv.Atoi(f[0])
		if err != nil {
			return ""
		}
		if name, ok := users[uid]; ok {
			return name
		}
		return f[0]
	}
	return ""
}

// linuxClkTck 取内核时钟频率（utime/stime 的单位，绝大多数系统是 100），取不到按 100。
func linuxClkTck(ctx context.Context) uint64 {
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, "getconf", "CLK_TCK").Output()
	if err == nil {
		if v := parseU64(string(out)); v > 0 {
			return v
		}
	}
	return 100
}

// ---- macOS：一次 ps 拿 %cpu 与 RSS ----
//
// BSD ps 的 %cpu 是衰减平均（近实时口径，可能超 100），够任务管理器用。
// %cpu/rss 放在 args 之后，按「末两个字段」定位，避免含空格的 args 干扰解析。
func darwinStats(ctx context.Context) ([]ProcInfo, error) {
	out, err := exec.CommandContext(ctx, "ps", "-eo", "pid=,user=,comm=,args=,%cpu=,rss=").Output()
	if err != nil {
		return nil, err
	}
	procs := []ProcInfo{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(strings.TrimSpace(line))
		if len(f) < 5 {
			continue
		}
		pid, _ := strconv.Atoi(f[0])
		if pid <= 0 {
			continue
		}
		cpu, err := strconv.ParseFloat(f[len(f)-2], 64)
		if err != nil || cpu < 0 {
			cpu = 0
		}
		cpu = math.Round(cpu*10) / 10
		rssKB, _ := strconv.ParseInt(f[len(f)-1], 10, 64)
		procs = append(procs, ProcInfo{
			PID:      pid,
			User:     f[1],
			Name:     f[2],
			CmdLine:  strings.Join(f[3:len(f)-2], " "),
			MemBytes: rssKB * 1024,
			CPU:      &cpu,
		})
	}
	return procs, nil
}

// ---- GPU（NVIDIA 计算进程显存，Windows/Linux）----

// attachGPU 尝试用 nvidia-smi 给各行补显存占用。工具不存在/无 N 卡/驱动太旧时静默
// 跳过——GPU 列是加分项，缺了不影响其余数据。
func attachGPU(ctx context.Context, procs []ProcInfo, stats bool) []ProcInfo {
	if !stats || len(procs) == 0 {
		return procs
	}
	if runtime.GOOS != "windows" && runtime.GOOS != "linux" {
		return procs
	}
	gctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(gctx, "nvidia-smi", "--query-compute-apps=pid,used_memory", "--format=csv,noheader,nounits").Output()
	if err != nil {
		return procs
	}
	m := parseNvidiaSmi(string(out))
	for i := range procs {
		if v, ok := m[procs[i].PID]; ok && v > procs[i].GPUMemBytes {
			procs[i].GPUMemBytes = v
		}
	}
	return procs
}

// parseNvidiaSmi 解析 --query-compute-apps 的 CSV（每行 "pid, MiB"），同 pid 多卡累加。
func parseNvidiaSmi(s string) map[int]int64 {
	m := map[int]int64{}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, ",", 2)
		if len(parts) != 2 {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimSpace(parts[0]))
		if err != nil || pid <= 0 {
			continue
		}
		mib, err := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
		if err != nil || mib < 0 {
			continue
		}
		m[pid] += int64(mib * 1024 * 1024)
	}
	return m
}

// ---- 共用小工具 ----

// cpuPercent 由两次采样的累计 CPU 时间与时间戳（同单位）计算占全机算力的百分比
// （100 = 全部逻辑核吃满）。时间戳无推进或负增量（计数器异常）时返回 nil。
func cpuPercent(c0, c1, t0, t1 uint64, cores float64) *float64 {
	if t1 <= t0 || c1 < c0 || cores <= 0 {
		return nil
	}
	pct := (float64(c1-c0) / float64(t1-t0)) * 100 / cores
	if pct < 0 {
		pct = 0
	}
	if pct > 999.9 {
		pct = 999.9
	}
	pct = math.Round(pct*10) / 10
	return &pct
}

// strAny 把 JSON 里可能是字符串/数字/null 的值规整成字符串（PS 输出的数字全是字符串）。
func strAny(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case json.Number:
		return x.String()
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		if b, err := json.Marshal(x); err == nil {
			return string(b)
		}
		return ""
	}
}

func parseU64(s string) uint64 {
	v, _ := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
	return v
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func splitCSV(s string) []string {
	var out []string
	var cur strings.Builder
	inQ := false
	for _, r := range s {
		switch {
		case r == '"':
			inQ = !inQ
		case r == ',' && !inQ:
			out = append(out, cur.String())
			cur.Reset()
		default:
			cur.WriteRune(r)
		}
	}
	out = append(out, cur.String())
	return out
}
