package androidshare

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/adblocal"
	"github.com/remote-assist/tool/internal/agent"
	"github.com/remote-assist/tool/internal/agent/tools"
	"github.com/remote-assist/tool/internal/proto"
)

type captureSink struct {
	mu     sync.Mutex
	chunks []struct {
		name string
		data []byte
	}
}

func (s *captureSink) Send(stream string, data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := append([]byte(nil), data...)
	s.chunks = append(s.chunks, struct {
		name string
		data []byte
	}{name: stream, data: cp})
	return nil
}

func (s *captureSink) joined(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	for _, c := range s.chunks {
		if c.name == name {
			b.Write(c.data)
		}
	}
	return b.String()
}

type failingInputCallbacks struct {
	events []string
}

func (f *failingInputCallbacks) OnEvent(name, data string) { f.events = append(f.events, name) }
func (f *failingInputCallbacks) OnDesktopStreamControl(bool, int, int, int, string) {}
func (f *failingInputCallbacks) OnRequestKeyframe()                                 {}
func (f *failingInputCallbacks) OnScreenCapture(int, int) (*ScreenCaptureFrame, error) {
	return nil, errors.New("no screen")
}
func (f *failingInputCallbacks) OnDesktopInput(string, int, int) (int, error) {
	return 0, errors.New("accessibility disabled")
}

// startFakeADBDServer 启动一个最小 TLS 1.3 mock adbd，用于端到端验证 Host 工具自动走 ADB 提权链路。
func startFakeADBDServer(t *testing.T) (int, *[]string, *sync.Mutex, func()) {
	t.Helper()
	srvKey, err := adblocal.LoadOrCreateKey("", "mock-adbd")
	if err != nil {
		t.Fatalf("load server key: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	var cmdMu sync.Mutex
	var executed []string

	writeMsg := func(w io.Writer, cmd, a0, a1 uint32, data []byte) error {
		var hdr [24]byte
		binary.LittleEndian.PutUint32(hdr[0:4], cmd)
		binary.LittleEndian.PutUint32(hdr[4:8], a0)
		binary.LittleEndian.PutUint32(hdr[8:12], a1)
		binary.LittleEndian.PutUint32(hdr[12:16], uint32(len(data)))
		var sum uint32
		for _, b := range data {
			sum += uint32(b)
		}
		binary.LittleEndian.PutUint32(hdr[16:20], sum)
		binary.LittleEndian.PutUint32(hdr[20:24], cmd^0xffffffff)
		if _, err := w.Write(hdr[:]); err != nil {
			return err
		}
		if len(data) > 0 {
			_, err := w.Write(data)
			return err
		}
		return nil
	}
	readMsg := func(r io.Reader) (uint32, uint32, uint32, []byte, error) {
		var hdr [24]byte
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return 0, 0, 0, nil, err
		}
		cmd := binary.LittleEndian.Uint32(hdr[0:4])
		a0 := binary.LittleEndian.Uint32(hdr[4:8])
		a1 := binary.LittleEndian.Uint32(hdr[8:12])
		n := binary.LittleEndian.Uint32(hdr[12:16])
		var data []byte
		if n > 0 {
			data = make([]byte, n)
			if _, err := io.ReadFull(r, data); err != nil {
				return 0, 0, 0, nil, err
			}
		}
		return cmd, a0, a1, data, nil
	}
	v2Pkt := func(id byte, payload []byte) []byte {
		out := make([]byte, 5+len(payload))
		out[0] = id
		binary.LittleEndian.PutUint32(out[1:5], uint32(len(payload)))
		copy(out[5:], payload)
		return out
	}

	const (
		cmdCNXN = 0x4e584e43
		cmdSTLS = 0x534c5453
		cmdOPEN = 0x4e45504f
		cmdOKAY = 0x59414b4f
		cmdWRTE = 0x45545257
		cmdCLSE = 0x45534c43
	)

	go func() {
		rawConn, err := ln.Accept()
		if err != nil {
			return
		}
		defer rawConn.Close()
		var conn net.Conn = rawConn
		cmd, _, _, _, err := readMsg(conn)
		if err != nil || cmd != cmdCNXN {
			return
		}
		_ = writeMsg(conn, cmdSTLS, 0x01000000, 0, nil)
		cmd, _, _, _, err = readMsg(conn)
		if err != nil || cmd != cmdSTLS {
			return
		}
		tc := tls.Server(conn, &tls.Config{
			MinVersion:   tls.VersionTLS13,
			MaxVersion:   tls.VersionTLS13,
			Certificates: []tls.Certificate{srvKey.TLSCert},
			ClientAuth:   tls.RequireAnyClientCert,
		})
		if err := tc.Handshake(); err != nil {
			return
		}
		conn = tc
		_ = writeMsg(conn, cmdCNXN, 0x01000001, 1024*1024, []byte("device::features=shell_v2\x00"))

		var wMu sync.Mutex
		send := func(c, a0, a1 uint32, d []byte) {
			wMu.Lock()
			defer wMu.Unlock()
			_ = writeMsg(conn, c, a0, a1, d)
		}
		var nextRID uint32 = 10
		ptyMap := map[uint32]uint32{}

		for {
			c, a0, a1, d, err := readMsg(conn)
			if err != nil {
				return
			}
			switch c {
			case cmdOPEN:
				nextRID++
				rid := nextRID
				lid := a0
				dest := strings.TrimRight(string(d), "\x00")
				send(cmdOKAY, rid, lid, nil)
				if strings.HasPrefix(dest, "shell,v2,raw:") {
					cmdStr := strings.TrimPrefix(dest, "shell,v2,raw:")
					cmdMu.Lock()
					executed = append(executed, cmdStr)
					cmdMu.Unlock()
					go func(rid, lid uint32, cs string) {
						var buf bytes.Buffer
						switch {
						case strings.Contains(cs, "ps -A"):
							buf.Write(v2Pkt(1, []byte("PID USER RSS ARGS\n1 root 4096 /system/bin/init\n2000 shell 2048 /system/bin/adbd\n")))
						default:
							buf.Write(v2Pkt(1, []byte("uid=2000(shell) cmd="+cs+"\n")))
						}
						buf.Write(v2Pkt(3, []byte{0}))
						send(cmdWRTE, rid, lid, buf.Bytes())
						send(cmdCLSE, rid, lid, nil)
					}(rid, lid, cmdStr)
				} else if strings.HasPrefix(dest, "shell,v2,TERM=") {
					ptyMap[rid] = lid
					send(cmdWRTE, rid, lid, v2Pkt(1, []byte("uid=2000-pty$ ")))
				}
			case cmdWRTE:
				rid := a1
				if lid, ok := ptyMap[rid]; ok {
					send(cmdOKAY, rid, lid, nil)
					if len(d) >= 5 {
						id := d[0]
						n := binary.LittleEndian.Uint32(d[1:5])
						payload := d[5 : 5+n]
						if id == 5 {
							send(cmdWRTE, rid, lid, v2Pkt(1, append([]byte("SZ="), payload...)))
						} else if id == 0 {
							if strings.Contains(string(payload), "exit") {
								send(cmdWRTE, rid, lid, v2Pkt(3, []byte{0}))
								send(cmdCLSE, rid, lid, nil)
							} else {
								send(cmdWRTE, rid, lid, v2Pkt(1, append([]byte("IN="), payload...)))
							}
						}
					}
				} else {
					send(cmdOKAY, a1, a0, nil)
				}
			case cmdCLSE:
				delete(ptyMap, a1)
			}
		}
	}()

	return ln.Addr().(*net.TCPAddr).Port, &executed, &cmdMu, func() { _ = ln.Close() }
}

func TestHostADBElevatedExecPTYProcessAndInputFallback(t *testing.T) {
	port, executed, cmdMu, cleanup := startFakeADBDServer(t)
	defer cleanup()

	var statusEvents []ADBStatus
	var evMu sync.Mutex
	adbMgr := NewADBManager(t.TempDir(), func(st ADBStatus) {
		evMu.Lock()
		statusEvents = append(statusEvents, st)
		evMu.Unlock()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	st, err := adbMgr.Connect(ctx, "127.0.0.1", port)
	if err != nil {
		t.Fatalf("adbMgr.Connect: %v", err)
	}
	if !st.Connected || !st.ShellV2 {
		t.Fatalf("unexpected status: %+v", st)
	}
	defer adbMgr.Disconnect()

	cb := &failingInputCallbacks{}
	h := NewHost(Config{
		DataDir:  t.TempDir(),
		FileRoot: t.TempDir(),
		Policy: Policy{
			ScreenEnabled:  true,
			ControlEnabled: true,
			ExecEnabled:    true,
			AllowPTY:       true,
		},
		ADB: adbMgr,
	}, cb, nil)
	reg := h.buildRegistry()

	dispatch := func(tool string, raw json.RawMessage, sink agent.StreamSink) proto.ToolResp {
		return reg.Dispatch(ctx, &proto.ToolReq{ID: 1, Tool: tool, ArgsJSON: raw}, sink)
	}

	// 1. exec 通过 ADB uid=2000 执行
	rawExec, _ := json.Marshal(tools.ExecArgs{Argv: []string{"id"}})
	respExec := dispatch("exec", rawExec, nil)
	if !respExec.OK {
		t.Fatalf("exec via ADB failed: %s %s", respExec.ErrorCode, respExec.ErrorMsg)
	}
	var execRes tools.ExecResult
	if err := json.Unmarshal(respExec.ResultJSON, &execRes); err != nil {
		t.Fatalf("unmarshal execRes: %v", err)
	}
	if execRes.ExitCode != 0 || !strings.Contains(string(execRes.Stdout), "uid=2000(shell)") {
		t.Fatalf("unexpected ADB exec result: %+v out=%q", execRes, string(execRes.Stdout))
	}

	// 2. process_list 通过 ADB 枚举系统进程
	respPS := dispatch("process_list", json.RawMessage(`{"filter":"adbd"}`), nil)
	if !respPS.OK {
		t.Fatalf("process_list via ADB failed: %s %s", respPS.ErrorCode, respPS.ErrorMsg)
	}
	var psRes tools.ProcessListResult
	_ = json.Unmarshal(respPS.ResultJSON, &psRes)
	if len(psRes.Procs) != 1 || psRes.Procs[0].PID != 2000 || psRes.Procs[0].MemBytes != 2048*1024 {
		t.Fatalf("unexpected ADB process_list: %+v", psRes)
	}

	// 3. pty_open / pty_write / pty_resize 通过 ADB shell,v2 真 PTY 运行
	sink := &captureSink{}
	ptyDone := make(chan proto.ToolResp, 1)
	go func() {
		ptyDone <- dispatch("pty_open", json.RawMessage(`{"session":"s1","cols":100,"rows":30}`), sink)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(sink.joined("stdout"), "uid=2000-pty$") {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !strings.Contains(sink.joined("stdout"), "uid=2000-pty$") {
		t.Fatalf("pty banner missing: %q", sink.joined("stdout"))
	}
	if r := dispatch("pty_resize", json.RawMessage(`{"session":"s1","cols":120,"rows":40}`), nil); !r.OK {
		t.Fatalf("pty_resize: %s %s", r.ErrorCode, r.ErrorMsg)
	}
	wReq, _ := json.Marshal(map[string]any{"session": "s1", "data": []byte("hello\n")})
	if r := dispatch("pty_write", wReq, nil); !r.OK {
		t.Fatalf("pty_write: %s %s", r.ErrorCode, r.ErrorMsg)
	}
	exitReq, _ := json.Marshal(map[string]any{"session": "s1", "data": []byte("exit\n")})
	if r := dispatch("pty_write", exitReq, nil); !r.OK {
		t.Fatalf("pty_write exit: %s %s", r.ErrorCode, r.ErrorMsg)
	}
	select {
	case r := <-ptyDone:
		if !r.OK {
			t.Fatalf("pty_open returned error: %s %s", r.ErrorCode, r.ErrorMsg)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("pty_open did not exit cleanly")
	}
	allOut := sink.joined("stdout")
	if !strings.Contains(allOut, "IN=hello") || !strings.Contains(allOut, "SZ=40x120") {
		t.Fatalf("missing ADB PTY interactions in output: %q", allOut)
	}

	// 4. 无障碍未开启时，input 自动兜底走 ADB input tap/keyevent
	inArgs, _ := json.Marshal(tools.InputArgs{
		Events: []tools.InputEvent{
			{Type: "click", X: 0.5, Y: 0.5, Button: "left"},
			{Type: "key", Key: "Escape"},
		},
	})
	respIn := dispatch("input", inArgs, nil)
	if !respIn.OK {
		t.Fatalf("input fallback via ADB failed: %s %s", respIn.ErrorCode, respIn.ErrorMsg)
	}
	var inRes tools.InputResult
	_ = json.Unmarshal(respIn.ResultJSON, &inRes)
	if inRes.Applied != 2 {
		t.Fatalf("expected 2 applied events, got %+v", inRes)
	}
	cmdMu.Lock()
	foundInput := false
	for _, c := range *executed {
		if strings.Contains(c, "input tap 540 1200") && strings.Contains(c, "input keyevent 4") {
			foundInput = true
		}
	}
	cmdMu.Unlock()
	if !foundInput {
		t.Fatalf("expected ADB input commands, got %v", *executed)
	}

	// 4.5 跨批次 down / up 拖拽应保持按下状态并生成 input swipe
	downArgs, _ := json.Marshal(tools.InputArgs{
		Events: []tools.InputEvent{{Type: "down", X: 0.2, Y: 0.2, Button: "left"}},
	})
	if r := dispatch("input", downArgs, nil); !r.OK {
		t.Fatalf("cross-batch down failed: %s %s", r.ErrorCode, r.ErrorMsg)
	}
	upArgs, _ := json.Marshal(tools.InputArgs{
		Events: []tools.InputEvent{{Type: "up", X: 0.8, Y: 0.6, Button: "left"}},
	})
	if r := dispatch("input", upArgs, nil); !r.OK {
		t.Fatalf("cross-batch up failed: %s %s", r.ErrorCode, r.ErrorMsg)
	}
	cmdMu.Lock()
	foundSwipe := false
	for _, c := range *executed {
		if strings.Contains(c, "input swipe 216 480 864 1440") {
			foundSwipe = true
		}
	}
	cmdMu.Unlock()
	if !foundSwipe {
		t.Fatalf("expected cross-batch ADB swipe command, got %v", *executed)
	}

	// 5. 关闭 ExecEnabled 后即使 ADB 已连接也必须被策略拦截
	h.SetPolicy(Policy{ScreenEnabled: true, ControlEnabled: false, ExecEnabled: false, AllowPTY: false})
	if r := dispatch("exec", rawExec, nil); r.OK {
		t.Fatalf("expected exec to be denied when ExecEnabled=false")
	}
	if r := dispatch("process_list", json.RawMessage(`{}`), nil); r.OK {
		t.Fatalf("expected process_list to be denied when ExecEnabled=false")
	}
	if r := dispatch("pty_open", json.RawMessage(`{"session":"s2"}`), sink); r.OK {
		t.Fatalf("expected pty_open to be denied when ExecEnabled=false")
	}
}

func TestShellQuoteAndBuildADBShellCommand(t *testing.T) {
	got := buildADBShellCommand(
		[]string{"echo", "hello 'world'"},
		"/storage/emulated/0",
		map[string]string{"FOO": "a b", "BAD-KEY": "drop"},
		"",
	)
	if !strings.Contains(got, `cd '/storage/emulated/0' && FOO='a b' 'echo' 'hello '\''world'\'''`) {
		t.Fatalf("unexpected shell command: %s", got)
	}
	if strings.Contains(got, "BAD-KEY") {
		t.Fatalf("invalid env key should be ignored: %s", got)
	}
	gotFallback := buildADBShellCommand([]string{"id"}, "", nil, "/storage/emulated/0")
	if !strings.Contains(gotFallback, `cd '/storage/emulated/0' 2>/dev/null; 'id'`) {
		t.Fatalf("unexpected fallback cwd command: %s", gotFallback)
	}
}

var _ agent.StreamSink = (*captureSink)(nil)
