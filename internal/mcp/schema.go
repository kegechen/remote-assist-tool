package mcp

import "encoding/json"

// Schema 单个工具的 MCP description+inputSchema。
type Schema struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	// Annotations 是 MCP 规范里的工具提示位。nil 时整个字段从响应里消失——只有需要
	// 与规范默认值区分时才设置（见 annotations）。
	Annotations *Annotations `json:"annotations,omitempty"`
}

// Annotations 工具行为提示。
//
// 字段用指针：MCP 规范对缺省值的默认是"有副作用"（destructiveHint 缺省 true）、
// "不是只读"（readOnlyHint 缺省 false）。若用 bool，凡是想表达"确实是 false/true"的
// 地方都会与"没填"混在一起：把 destructiveHint:false 误当成缺省，宿主会继续当破坏性
// 操作处理；反过来也一样。指针能明确区分"我声明了"和"我没说"。
//
// 这里只声明与默认值**不同**的位：
//   - 只读类工具明确写 true；
//   - 破坏性工具明确写 true；
//   - 其余不写，让宿主按规范默认处理，避免与未来版本冲突。
type Annotations struct {
	Title           string `json:"title,omitempty"`
	ReadOnlyHint    *bool  `json:"readOnlyHint,omitempty"`
	DestructiveHint *bool  `json:"destructiveHint,omitempty"`
	IdempotentHint  *bool  `json:"idempotentHint,omitempty"`
	OpenWorldHint   *bool  `json:"openWorldHint,omitempty"`
}

func boolPtr(b bool) *bool { return &b }

// cloneAnnotations 深拷贝一份注解，含各 *bool 字段指向的值。这样调用方拿到的
// Schema 与全局 toolAnnotations 表完全解耦：直接改字段（如 *a.ReadOnlyHint=false）
// 也不会污染后续请求。指针字段 nil 时保持 nil。
func cloneAnnotations(a *Annotations) *Annotations {
	if a == nil {
		return nil
	}
	c := *a
	c.ReadOnlyHint = cloneBool(a.ReadOnlyHint)
	c.DestructiveHint = cloneBool(a.DestructiveHint)
	c.IdempotentHint = cloneBool(a.IdempotentHint)
	c.OpenWorldHint = cloneBool(a.OpenWorldHint)
	return &c
}

func cloneBool(p *bool) *bool {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// toolAnnotations 按工具声明的注解。只写与 MCP 规范缺省值不同的位：
// 规范默认 destructiveHint=true、readOnlyHint=false，也就是说"什么都不写"等价于
// "有副作用、非只读"。因此：
//   - 纯读取工具显式 readOnlyHint=true（这是最有用的一位：宿主可据此自动放行，
//     不必每次确认）；
//   - 会改动远端状态又不易撤销的工具显式 destructiveHint=true，让宿主弹确认；
//   - 其余留空，按规范默认处理。
//
// 与 schema.go 的 baseSchemas 一一对应；新增工具忘了登记时 schema_test 会失败。
var toolAnnotations = map[string]*Annotations{
	// 只读：只观察远端，不改任何状态。
	"read_file":    {Title: "Read remote file", ReadOnlyHint: boolPtr(true)},
	"list_dir":     {Title: "List remote directory", ReadOnlyHint: boolPtr(true)},
	"stat":         {Title: "Stat remote path", ReadOnlyHint: boolPtr(true)},
	"glob":         {Title: "Glob remote files", ReadOnlyHint: boolPtr(true)},
	"grep":         {Title: "Search remote files", ReadOnlyHint: boolPtr(true)},
	"process_list": {Title: "List remote processes", ReadOnlyHint: boolPtr(true)},
	"tail_log":     {Title: "Read remote log tail", ReadOnlyHint: boolPtr(true)},
	// 窗口枚举/聚焦与 screen_capture 同理，**不**标 readOnlyHint：
	//   - list_windows 把每个窗口标题（常含文档名、私信窗口名等敏感信息）读回，隐私代价与
	//     截图同级；标只读会让宿主免确认自动放行、反复读取。
	//   - focus_window 会把被协助方的前台窗口切走（可见副作用），也不是纯只读。
	// 二者也不写 destructiveHint：规范缺省即 true，宿主会要求确认，正是想要的；显式写 true
	// 只是重复缺省。这与 screen_capture 的处理保持一致。
	"list_windows": {Title: "List remote windows"},
	"focus_window": {Title: "Focus remote window"},
	// screen_capture 特意**不**标 readOnlyHint：它确实不改远端状态，但会把屏幕上全部
	// 可见内容（可能含密码、私信）读走并回传给协助端。标成只读会让宿主在无用户确认下
	// 自动放行、反复截屏，隐私代价远大于"少弹一次确认"。
	// 也不写 destructiveHint：规范缺省就是 true，宿主会要求确认，这正是想要的；
	// 显式写 true 只是把缺省重复一遍，写 false 反而会让宿主放行。
	"screen_capture": {Title: "Capture remote screen"},

	// 破坏性：在远端执行/写入/终止/输入。这些操作可能不可撤销（杀进程、覆盖文件、
	// 在被协助方机器上按键），标出来宿主才会提示用户确认。
	"exec":         {Title: "Run command on remote", DestructiveHint: boolPtr(true), OpenWorldHint: boolPtr(true)},
	"write_file":   {Title: "Write remote file", DestructiveHint: boolPtr(true)},
	"process_kill": {Title: "Kill remote process", DestructiveHint: boolPtr(true)},
	"input":        {Title: "Inject remote input", DestructiveHint: boolPtr(true)},
	"pty_open":     {Title: "Open remote terminal", DestructiveHint: boolPtr(true), OpenWorldHint: boolPtr(true)},
	"pty_write":    {Title: "Write to remote terminal", DestructiveHint: boolPtr(true), OpenWorldHint: boolPtr(true)},
	"upload_file":  {Title: "Upload file to remote", DestructiveHint: boolPtr(true)},

	// 幂等/状态无关：重复调用结果一致，且不改远端状态。
	"pty_resize": {Title: "Resize remote terminal", IdempotentHint: boolPtr(true)},
	"pty_close":  {Title: "Close remote terminal", DestructiveHint: boolPtr(true), IdempotentHint: boolPtr(true)},

	// connect 与 download_file 只给出标题，不声明提示位：
	//   - connect 改变的是本地 tunnel 状态，没有对应的远端副作用位；
	//   - download_file 只在本机写文件（远端只读），标 destructive 会让宿主去确认
	//     一件对远端无害的事。
	"connect":       {Title: "Connect to remote share"},
	"download_file": {Title: "Download file from remote"},
}

// receiptNote 返回按工具类型追加的"回执语义"尾注。
//
// 背景：工具返回的 applied/ok/exit_code 描述的是**注入与传输是否成功**，不是
// **目标程序是否已经响应**。模型看到 ok 就当"界面已变"，于是跳过 screen_capture
// 复核、直接宣称"已点击登录"。这类误判在桌面操作里代价最大，所以统一在描述末尾
// 说清楚，并按工具类型给出具体的复核手段（工具描述是模型唯一稳定能看到的文档）。
func receiptNote(name string) string {
	switch name {
	case "input":
		return "\n\nReceipt: applied counts events the share injected successfully — it does NOT mean the remote application reacted. Verify with screen_capture before claiming a click/keystroke took effect. Keys held across calls (key_down now, key_up later) are released automatically when the session ends."
	case "exec":
		return "\n\nReceipt: exit_code/error describe the remote process itself, not what it changed on disk or in the network. Re-read state (read_file/list_dir/stat) when the outcome matters."
	case "write_file", "upload_file":
		return "\n\nReceipt: success means the bytes were written, not that the target application reloaded them. Verify with read_file/stat when it matters."
	case "process_kill":
		return "\n\nReceipt: ok means the signal was delivered; the process may refuse to die (protected/hung). Confirm with process_list."
	case "screen_capture":
		return "\n\nReceipt: the returned frame is a point-in-time sample; it may lag the remote desktop by up to one frame interval."
	case "focus_window":
		return "\n\nReceipt: ok means the focus request was accepted by the window manager, not that the window actually came to the foreground (foreground locks / other apps may override it). Confirm with list_windows (focused flag) or screen_capture."
	case "pty_open", "pty_write":
		return "\n\nReceipt: bytes written to the terminal are not proof the remote program acted on them. Read the streamed output."
	}
	return ""
}

// AllSchemas 返回 MCP 暴露的全部工具 schema：
//   - connect：本地处理（启动隧道）
//   - 12 个透传工具：exec / read_file / write_file / list_dir / stat / glob / grep / process_list
//     / process_kill / tail_log / screen_capture / input（后两者需 share 端 --enable-desktop）
//     由 share 端实现，host 端 bridge 透传
//   - 2 个 host 端复合工具：upload_file / download_file
//     循环调用 read_file / write_file 协议，share 端零改动
//
// 返回值是逐次构建的副本：每次 tools/list 都重新拼描述、挂注解，调用方可以自由改
// 结果（测试就是这么做的），不会影响内部状态，也不会在并发请求间共享可变数据。
func AllSchemas() []Schema {
	out := baseSchemas()
	for i := range out {
		out[i].Annotations = cloneAnnotations(toolAnnotations[out[i].Name])
		out[i].Description += receiptNote(out[i].Name)
	}
	return out
}

// baseSchemas 是全部工具的静态定义；注解与回执语义文案由 AllSchemas 统一附加，
// 免得每个工具的长描述里再混进格式说明。
func baseSchemas() []Schema {
	return []Schema{
		{Name: "connect", Description: "Pair with a remote share by providing the assist code. Must be called first before any other tool.", InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"code":{"type":"string","description":"Assist code from the share side, e.g. 'ABCD-EFGHJKMN' or 'ABCDEFGHJKMN'. Not required when no_auth=true."},"server":{"type":"string","description":"Relay address to connect to, as host:port (e.g. '203.0.113.10:8443'). Do NOT include a URL scheme: 'http://host:port' is rejected. Pass this whenever the share side names a relay address — public relay or LAN alike; omit it only when the share side gave just a code: this server then uses the relay it was started with, or, if it was started without one, finds the relay that issued the code from its signed relay list (falling back to the built-in default relay). Port defaults to 8443 when omitted."},"no_auth":{"type":"boolean","description":"Connect without code when share was started with --no-auth (trusted LAN only)."},"min_proto":{"type":"string","enum":["1","2"],"description":"Lowest tool protocol version to accept for this connection only; overrides the --min-proto startup flag without restarting this MCP server. Omit it normally. Pass \"1\" ONLY after connect failed because the share is an old 0.0.x version AND the user has explicitly agreed: v1 compatibility mode disables AAD binding, sealed-args enforcement and anti-replay (trusted networks only). It is a floor, not a forced version: a 1.0.0+ share still negotiates v2."}}}`)},
		{Name: "exec", Description: "Run a command via argv (NO shell) on the remote. argv[0] must be a real executable — shell builtins and shell syntax do NOT work: 'pwd'/'ls'/'cd'/'dir', pipes, redirects, globs, env-var expansion all fail with error set and exit_code -1. For those, invoke a shell explicitly: argv=[\"powershell\",\"-NoProfile\",\"-Command\",\"...\"] on Windows or argv=[\"sh\",\"-c\",\"...\"] on Unix. If a command fails to start, the 'error' field says why (executable not found, permission denied, ...). Output is capped at 32 KiB per stream by default, keeping the head AND tail with the middle elided (errors and stack traces are usually at the end), flagged with stdout_truncated/stderr_truncated; raise max_output_bytes for the full output. Set detach=true for long-running tasks (builds, servers): the call returns at once with {detached:true,pid,log_path}, timeout_ms is ignored, the process keeps running after the call (kill it with process_kill) and its stdout/stderr go to log_path (read it with tail_log or read_file).", InputSchema: json.RawMessage(`{"type":"object","required":["argv"],"properties":{"argv":{"type":"array","items":{"type":"string"}},"cwd":{"type":"string"},"timeout_ms":{"type":"integer"},"max_output_bytes":{"type":"integer","description":"Max bytes per stream (stdout/stderr). Default 32768. Raise this to get the full output of a command whose middle matters."},"detach":{"type":"boolean","description":"Start in background and return {detached:true,pid,log_path} immediately. Output goes to log_path; process is not killed on timeout or disconnect."}}}`)},
		{Name: "read_file", Description: "Read a remote file. Returns 64 KiB per call by default. bytes_len and eof always describe exactly what was returned — never a truncated view — so you can read a whole file by looping: offset += bytes_len until eof=true. Set length for a larger chunk (max 1 MiB per call). Set as_text only when an application needs to decode a non-UTF-8 text file locally; it returns this chunk as bytes_b64 instead of classifying it as text or binary.", InputSchema: json.RawMessage(`{"type":"object","required":["path"],"properties":{"path":{"type":"string"},"offset":{"type":"integer","description":"Byte offset to start reading from. To continue a read, pass the previous offset plus the previous bytes_len."},"length":{"type":"integer","description":"Bytes to read this call. Default 65536, max 1048576."},"as_text":{"type":"boolean","description":"Return the chunk as bytes_b64 for local text decoding, including non-UTF-8 encodings."}}}`)},
		{Name: "write_file", Description: "Write/overwrite a remote file. Set create=true to allow creating a new file. Set append=true to append; default truncates.", InputSchema: json.RawMessage(`{"type":"object","required":["path","content"],"properties":{"path":{"type":"string"},"content":{"type":"string","contentEncoding":"base64"},"create":{"type":"boolean","description":"Create file if it does not exist. Default false."},"append":{"type":"boolean","description":"Append instead of truncate. Default false."}}}`)},
		{Name: "list_dir", Description: "List a remote directory. Capped at 200 entries by default; set max_entries to raise.", InputSchema: json.RawMessage(`{"type":"object","required":["path"],"properties":{"path":{"type":"string"},"recursive":{"type":"boolean"},"glob":{"type":"string"},"max_entries":{"type":"integer","description":"Max entries to return. Default 200."}}}`)},
		{Name: "stat", Description: "Stat a remote path.", InputSchema: json.RawMessage(`{"type":"object","required":["path"],"properties":{"path":{"type":"string"}}}`)},
		{Name: "glob", Description: "Glob remote files.", InputSchema: json.RawMessage(`{"type":"object","required":["pattern"],"properties":{"pattern":{"type":"string"},"root":{"type":"string"}}}`)},
		{Name: "grep", Description: "Regex search remote files. Lines capped at 500 chars; max 1000 matches.", InputSchema: json.RawMessage(`{"type":"object","required":["pattern"],"properties":{"pattern":{"type":"string"},"root":{"type":"string"},"glob":{"type":"string"},"ignore_case":{"type":"boolean"},"max_matches":{"type":"integer","description":"Max matches. Default 1000."}}}`)},
		{Name: "process_list", Description: "List remote processes. Capped at 50 by default; set max_count to raise. Set stats=true to also sample per-process CPU% (of total machine capacity, 100 = all cores), memory bytes and NVIDIA GPU memory per process; this adds ~1s and requires a recent share binary (older ones return no cpu/mem fields and omit the stats flag). The result carries self_pid: the share's own PID — killing it drops the connection.", InputSchema: json.RawMessage(`{"type":"object","properties":{"filter":{"type":"string","description":"Substring match on name/cmdline (applied server-side)."},"max_count":{"type":"integer","description":"Max processes to return. Default 50."},"stats":{"type":"boolean","description":"Sample CPU%/memory per process (and NVIDIA GPU memory). Adds ~1s; unsupported on old shares."}}}`)},
		{Name: "process_kill", Description: "Terminate a remote process by PID. Sends taskkill on Windows, kill on POSIX; success is best-effort and the raw tool output is returned either way (access denied, protected process, or already-exited targets will report ok=false). Default is forceful (taskkill /F / SIGKILL); set force=false for a polite close request (WM_CLOSE / SIGTERM), which often fails on windowless or hung processes. Killing the share's own process (see process_list self_pid) drops the connection.", InputSchema: json.RawMessage(`{"type":"object","required":["pid"],"properties":{"pid":{"type":"integer"},"force":{"type":"boolean","description":"Default true: taskkill /F or SIGKILL. false sends WM_CLOSE / SIGTERM instead."}}}`)},
		{Name: "tail_log", Description: "Read the last N lines of a remote log file (default 100). Content is returned in the 'lines' field, capped at 64 KiB keeping the NEWEST content (lines_truncated flags this); ask for fewer lines if you hit the cap.", InputSchema: json.RawMessage(`{"type":"object","required":["path"],"properties":{"path":{"type":"string"},"lines":{"type":"integer"}}}`)},
		{Name: "screen_capture", Description: "Capture the remote screen as a JPEG (base64 in 'data'). Requires the share side to run with --enable-desktop (off by default), in a logged-in unlocked interactive graphical session (Windows / Linux X11 / macOS). Returns width/height of the returned image and screen_width/screen_height of the real screen; max_width (default 1280) downsizes, quality 1-100 (default 80). Also returns seq and proc_ms (server-side processing time); pass the last seq as 'since' to skip unchanged frames. display selects a monitor (0 = primary). For full-resolution reading of a small area pass region (normalized x/y/w/h within the chosen display, 0..1) or window (an id from list_windows) instead of capturing the whole screen and zooming; the response echoes the applied region — pass that same region to input so its coordinates are relative to the cropped picture. When the desktop is locked or has no interactive session the error message carries env=locked|headless so you can fall back to exec instead of retrying.", InputSchema: json.RawMessage(`{"type":"object","properties":{"display":{"type":"integer","description":"Monitor index, 0 = primary. Default 0."},"max_width":{"type":"integer","description":"Downscale to at most this width. Default 1280."},"quality":{"type":"integer","description":"JPEG quality 1-100. Default 80."},"region":{"type":"object","description":"Crop to this normalized area (0..1) of the chosen display. Mutually exclusive with window.","required":["x","y","w","h"],"properties":{"x":{"type":"number"},"y":{"type":"number"},"w":{"type":"number"},"h":{"type":"number"}}},"window":{"type":"string","description":"Crop to this top-level window (id from list_windows, same session only). Mutually exclusive with region."},"since":{"type":"integer","description":"Optional: the 'seq' returned by the previous frame. If the screen and encoding params are unchanged since then, returns a tiny {unchanged:true,seq} without JPEG data."}}}`)},
		{Name: "input", Description: "Inject mouse/keyboard events on the remote (requires --enable-desktop on the share side). Coordinates x,y are NORMALIZED 0..1 relative to the chosen display's top-left, so they stay correct whatever size screen_capture returned; when the capture used a region/window crop, pass the same region here and x/y become relative to that cropped picture. Event types: move, down, up, click, dblclick (button left|right|middle), wheel (dy>0 scrolls down, 120 per notch), key_down/key_up (key = browser KeyboardEvent.key such as Enter, ArrowLeft, F5, Control, a), text (types Unicode text; long, multiline or non-ASCII text is pasted through the system clipboard with the previous clipboard content restored, falling back to per-key input; max 64 KiB per event). Up to 200 events per call, validated as a whole before any is applied. Event type sas sends Ctrl+Alt+Del (Windows only; needs the share to run as a service/LocalSystem and the SoftwareSASGeneration policy to allow it). Event type lock locks the remote session natively (Windows LockWorkStation, macOS Ctrl+Cmd+Q; unsupported on Linux). Elevated/UAC windows cannot be controlled. A Win (Meta) key_down/key_up is injected normally (it opens the Start menu remotely); Control+Alt+Delete alone cannot be synthesized by key events — use the sas event instead.", InputSchema: json.RawMessage(`{"type":"object","required":["events"],"properties":{"display":{"type":"integer"},"region":{"type":"object","description":"Optional: x/y are relative to this normalized area (0..1) of the display. Pass the region echoed by screen_capture.","required":["x","y","w","h"],"properties":{"x":{"type":"number"},"y":{"type":"number"},"w":{"type":"number"},"h":{"type":"number"}}},"events":{"type":"array","items":{"type":"object","required":["type"],"properties":{"type":{"type":"string","enum":["move","down","up","click","dblclick","wheel","key_down","key_up","text","sas","lock"]},"x":{"type":"number"},"y":{"type":"number"},"button":{"type":"string","enum":["left","right","middle"]},"dy":{"type":"integer"},"key":{"type":"string"},"text":{"type":"string"}}}}}}`)},
		{Name: "pty_open", Description: "Open a real interactive terminal (PTY / Windows ConPTY) on the remote and stream its raw output until the session ends. Intended for interactive UIs (the web GUI terminal), pass stream=true to receive output chunks; the call only returns when the shell exits or the session is closed/cancelled (exit_code, reason). The caller chooses the session id and uses it for pty_write / pty_resize / pty_close. Disabled when the share side runs with --allow-exec. Windows needs 10 1809+.", InputSchema: json.RawMessage(`{"type":"object","required":["session"],"properties":{"session":{"type":"string","description":"Caller-chosen session id, 1-64 chars of [A-Za-z0-9_-]."},"shell":{"type":"string","description":"Shell executable. Default: pwsh/powershell/cmd on Windows; $SHELL/bash/sh on Unix (login, interactive)."},"cwd":{"type":"string"},"cols":{"type":"integer","description":"Default 80, 1-1000."},"rows":{"type":"integer","description":"Default 24, 1-1000."},"env":{"type":"object","additionalProperties":{"type":"string"}},"stream":{"type":"boolean","description":"Receive output as stream chunks."}}}`)},
		{Name: "pty_write", Description: "Write raw input bytes (base64) to an open pty session, exactly as typed on a keyboard (Ctrl+C is the byte 0x03). Max 256 KiB per call.", InputSchema: json.RawMessage(`{"type":"object","required":["session","data"],"properties":{"session":{"type":"string"},"data":{"type":"string","contentEncoding":"base64"}}}`)},
		{Name: "pty_resize", Description: "Resize an open pty session (cols/rows 1-1000).", InputSchema: json.RawMessage(`{"type":"object","required":["session","cols","rows"],"properties":{"session":{"type":"string"},"cols":{"type":"integer"},"rows":{"type":"integer"}}}`)},
		{Name: "pty_close", Description: "Close a pty session and kill its whole process tree. Idempotent.", InputSchema: json.RawMessage(`{"type":"object","required":["session"],"properties":{"session":{"type":"string"}}}`)},
		{Name: "list_windows", Description: "List visible top-level windows on the remote desktop (requires --enable-desktop on the share side; Windows and Linux X11 only — Wayland and macOS return window_unsupported). Each entry has id, title, x/y/w/h (physical pixels), minimized and focused flags. Use id with focus_window to bring a window to the foreground, or with screen_capture's window to capture just that window. Title/app matching is not done server-side: filter the returned list yourself. Tool windows, IME candidates and untitled windows are excluded. A result may carry env: \"locked\" or \"headless\" when there is no interactive desktop to enumerate.", InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{}}`)},
		{Name: "focus_window", Description: "Bring a remote window to the foreground (requires --enable-desktop; Windows and Linux X11 only). The id MUST come from a list_windows call in the same session — ids are platform handles and are not stable across restarts. NOTE: this CHANGES what is on screen (switches the active window), even though it writes no data. On Windows, elevated/UAC or foreground-locked windows may refuse the switch and return an error.", InputSchema: json.RawMessage(`{"type":"object","required":["id"],"properties":{"id":{"type":"string","description":"Window id from list_windows (same session)."}}}`)},
		{Name: "upload_file", Description: "Push a local file to the remote machine in 512 KiB chunks, auto-retry. For binary blobs > a few KiB. Resume with offset=<bytes> on failure.", InputSchema: json.RawMessage(`{"type":"object","required":["local_path","remote_path"],"properties":{"local_path":{"type":"string","description":"Absolute path on the help-side (local) machine."},"remote_path":{"type":"string","description":"Absolute path on the remote share-side machine."},"offset":{"type":"integer","description":"Resume byte offset. Default 0."}}}`)},
		{Name: "download_file", Description: "Pull a remote file to the local machine in 512 KiB chunks, auto-retry. For crash dumps, log archives, etc. Resume with offset=<bytes> on failure.", InputSchema: json.RawMessage(`{"type":"object","required":["remote_path","local_path"],"properties":{"remote_path":{"type":"string","description":"Absolute path on the remote share-side machine."},"local_path":{"type":"string","description":"Absolute path on the help-side (local) machine."},"offset":{"type":"integer","description":"Resume byte offset. Default 0."}}}`)},
	}
}
