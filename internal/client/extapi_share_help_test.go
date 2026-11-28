package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/relay"
	"github.com/remote-assist/tool/internal/relay/extapi"
	"github.com/remote-assist/tool/pkg/relayext"
)

// 扩展接口开启时，用真实的 share / help 逻辑走一遍（进程内的明文 relay，不走原始帧）：
//   - 外部工具经 relayext SDK 读到的会话事件、连接结果事件与会话快照，与两端实际经历的一致；
//   - 暂停加入期间协助端 connect 得到 ErrJoinUnavailable，恢复后同一个协助端重试成功；
//   - relay 关停时外部工具读到 relay_stopping；关停后两个端口都不再监听，本用例起的 goroutine
//     全部退出，事件目录的进程锁已释放（同一状态目录能重新打开并沿用原日志）。
func TestExtAPIWithRealShareAndHelp(t *testing.T) {
	before := goroutineSnapshot()
	stubClipboard(t)
	stateDir := t.TempDir()
	r := startExtRelay(t, stateDir, filepath.Join(stateDir, extapi.DefaultKeyFileName))

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c, err := relayext.New("http://"+r.apiAddr, r.keyFile)
	if err != nil {
		t.Fatal(err)
	}
	info, err := c.Info(ctx)
	if err != nil {
		t.Fatalf("info: %v", err)
	}
	for _, capName := range []string{relayext.CapSessions, relayext.CapEvents, relayext.CapJoinsPause} {
		if !containsString(info.Capabilities, capName) {
			t.Fatalf("能力 %v 缺少 %s", info.Capabilities, capName)
		}
	}
	page, err := c.Events(ctx, "", 0, 0, 0)
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	if len(page.Events) == 0 || page.Events[0].Type != relayext.EventRelayStarted {
		t.Fatalf("第一页事件 = %+v，应以 relay_started 开头", page.Events)
	}
	w := &extEventWatch{t: t, c: c, logID: page.LogID, cursor: page.Head}

	// 被协助端：真实的 share 主循环注册拿码（不走 P2P，工具流量全部经 relay 中转）。
	code, stopShare := startRealShare(t, r.addr)

	created := w.session(relayext.SessionKindCreated, "")
	sid := created.Session.SessionID
	if sid == "" {
		t.Fatalf("created 事件没有会话 ID：%+v", created)
	}
	view := w.snapshot(ctx, sid)
	if view.Code != code || view.HelpOnline || view.Help != nil || view.ConnMode != relayext.ConnModeWaiting {
		t.Fatalf("注册后的会话快照 = %+v，应带协助码 %q、尚无协助端", view, code)
	}

	// 暂停加入：协助端 connect 得到 ErrJoinUnavailable，relay 记下一条 joins_paused 的失败连接。
	st, err := c.JoinsPause(ctx, relayext.JoinsPauseRequest{Message: "maintenance", TTLSec: 60, Gen: 1})
	if err != nil || !st.Paused {
		t.Fatalf("pause = %+v, %v", st, err)
	}
	help := NewHelpMCPBootstrap(&Config{ServerAddr: r.addr, Transport: "tcp", P2PMode: "disabled"})
	connectArgs, _ := json.Marshal(map[string]string{"code": code})
	// 错误文本原样是「服务暂时不可用，请稍后重试」，不带 join failed 前缀。
	if _, err := connectHelp(help, connectArgs); !errors.Is(err, ErrJoinUnavailable) || err.Error() != ErrJoinUnavailable.Error() {
		t.Fatalf("暂停期间 connect：err = %v，应原样为 ErrJoinUnavailable（%q）", err, ErrJoinUnavailable.Error())
	}
	w.conn(relayext.ConnOutcomeFailed, "joins_paused")
	if view := w.snapshot(ctx, sid); view.HelpOnline || view.Help != nil {
		t.Fatalf("暂停期间协助端不应加入：%+v", view)
	}

	// 恢复：同一个协助端重试成功，会话事件依次是 joined、activated。
	if st, err = c.JoinsResume(ctx, 2); err != nil || st.Paused {
		t.Fatalf("resume = %+v, %v", st, err)
	}
	if _, err := connectHelp(help, connectArgs); err != nil {
		t.Fatalf("恢复后 connect：%v", err)
	}
	t.Cleanup(func() { teardownHelp(help) })
	w.session(relayext.SessionKindJoined, sid)
	w.session(relayext.SessionKindActivated, sid)

	// 工具调用经 relay 中转：会话快照里协助端在线、连接方式为中转，两个方向的中转字节都增长。
	base := w.snapshot(ctx, sid).RelayBytes
	statArgs, _ := json.Marshal(map[string]string{"path": t.TempDir()})
	callCtx, callCancel := context.WithTimeout(ctx, 10*time.Second)
	_, err = help.CallTool(callCtx, "stat", statArgs)
	callCancel()
	if err != nil {
		t.Fatalf("工具调用：%v", err)
	}
	waitUntil(t, 5*time.Second, "会话快照里的中转字节随工具调用增长", func() bool {
		v := w.snapshot(ctx, sid)
		return v.HelpOnline && v.Help != nil && v.ConnMode == relayext.ConnModeRelay &&
			v.RelayBytes.Up > base.Up && v.RelayBytes.Down > base.Down
	})

	// 两端断开：协助端那条连接的结果是 activated，被协助端那条是 registered。
	teardownHelp(help)
	w.conn(relayext.ConnOutcomeActivated, "")
	stopShare()
	w.conn(relayext.ConnOutcomeRegistered, "")

	// 关停：外部工具读到 relay_stopping 并确认，relay 随即正常结束。
	stopped := make(chan error, 1)
	go func() { stopped <- r.stop() }()
	last := w.next("relay_stopping", func(ev relayext.Event) bool { return ev.Type == relayext.EventRelayStopping })
	if _, err := c.Ack(ctx, w.logID, last.Seq); err != nil {
		t.Fatalf("ack relay_stopping: %v", err)
	}
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatalf("relay 应正常结束：%v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("relay 关停后 30 秒内没有结束")
	}

	// 关停之后：两个端口都不再监听；事件目录的进程锁已释放——同一状态目录能重新打开，
	// 而且沿用原日志（锁还被占着的话只能退化为纯内存、换新的 log_id）。
	assertRefused(t, r.apiAddr)
	assertRefused(t, r.addr)
	reopened, err := extapi.Open(ctx, extapi.Config{StateDir: stateDir, BufferBytes: 1 << 20})
	if err != nil {
		t.Fatalf("重新打开事件日志：%v", err)
	}
	reInfo := reopened.Info()
	reopened.Close()
	if reInfo.SpillState != relayext.SpillOK || reInfo.LogID != w.logID {
		t.Fatalf("重新打开的事件日志：spill_state=%s log_id=%s，应为 %s 并沿用 %s", reInfo.SpillState, reInfo.LogID, relayext.SpillOK, w.logID)
	}

	// 被协助端的工具执行器（agent.Daemon.RunLoop）按设计随进程存活（ShareMode 没有关停入口），
	// 不属于 relay 与扩展接口，不计入残留。
	waitNoNewGoroutines(t, before, 15*time.Second, "internal/agent.(*Daemon).RunLoop(")
}

// 对照：relay 运行期间事件目录的进程锁确实被占着，同一状态目录再打开只能退化为纯内存、
// 换新的 log_id。这保证上面「关停后能沿用原日志」的检查不是空检查。
func TestExtAPIEventLockHeldWhileRunning(t *testing.T) {
	stateDir := t.TempDir()
	r := startExtRelay(t, stateDir, filepath.Join(stateDir, extapi.DefaultKeyFileName))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := relayext.New("http://"+r.apiAddr, r.keyFile)
	if err != nil {
		t.Fatal(err)
	}
	info, err := c.Info(ctx)
	if err != nil {
		t.Fatalf("info: %v", err)
	}
	second, err := extapi.Open(ctx, extapi.Config{StateDir: stateDir, BufferBytes: 1 << 20})
	if err != nil {
		t.Fatalf("再次打开事件日志：%v", err)
	}
	got := second.Info()
	second.Close()
	if got.SpillState != relayext.SpillLocked || got.LogID == info.Events.LogID {
		t.Fatalf("relay 运行期间再次打开：spill_state=%s log_id=%s，应为 %s 且不沿用 %s", got.SpillState, got.LogID, relayext.SpillLocked, info.Events.LogID)
	}
}

// 扩展接口开启、没有状态目录（密钥文件显式指定，与 --ext-key-file 而不给 --state-dir 相同）：
// 真实的 share / help 照常，外部工具照样读到事件与会话快照（事件只在内存里、不落盘）；relay
// 停下后，除了密钥文件没有写过任何文件。
func TestExtAPIWithoutStateDirWritesOnlyKeyFile(t *testing.T) {
	stubClipboard(t)
	keyDir := t.TempDir()
	r := startExtRelay(t, "", filepath.Join(keyDir, "ext.key"))
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	c, err := relayext.New("http://"+r.apiAddr, r.keyFile)
	if err != nil {
		t.Fatal(err)
	}
	info, err := c.Info(ctx)
	if err != nil || info.Events.SpillBytes != 0 || info.Events.SpillState != relayext.SpillOK {
		t.Fatalf("info.events = %+v, %v，应为只用内存的事件日志", info.Events, err)
	}
	w := &extEventWatch{t: t, c: c, logID: info.Events.LogID}

	code, stopShare := startRealShare(t, r.addr)
	sid := w.session(relayext.SessionKindCreated, "").Session.SessionID
	help := NewHelpMCPBootstrap(&Config{ServerAddr: r.addr, Transport: "tcp", P2PMode: "disabled"})
	connectArgs, _ := json.Marshal(map[string]string{"code": code})
	if _, err := connectHelp(help, connectArgs); err != nil {
		t.Fatalf("connect：%v", err)
	}
	t.Cleanup(func() { teardownHelp(help) })
	w.session(relayext.SessionKindActivated, sid)
	statArgs, _ := json.Marshal(map[string]string{"path": t.TempDir()})
	callCtx, callCancel := context.WithTimeout(ctx, 10*time.Second)
	_, err = help.CallTool(callCtx, "stat", statArgs)
	callCancel()
	if err != nil {
		t.Fatalf("工具调用：%v", err)
	}
	// relay 先转发、再计数：协助端收到响应时上行计数可能还没加上，所以要等。
	waitUntil(t, 5*time.Second, "工具调用后会话快照里的两个方向的中转字节", func() bool {
		v := w.snapshot(ctx, sid)
		return v.HelpOnline && v.RelayBytes.Up > 0 && v.RelayBytes.Down > 0
	})

	teardownHelp(help)
	stopShare()
	if err := r.stop(); err != nil {
		t.Fatalf("relay 应正常结束：%v", err)
	}
	assertRefused(t, r.apiAddr)
	entries, err := os.ReadDir(keyDir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if len(names) != 1 || names[0] != "ext.key" {
		t.Fatalf("密钥目录里应只有密钥文件：%v", names)
	}
}

// extRelay 是进程内开启了扩展接口的明文 relay。
type extRelay struct {
	addr    string // relay 的 TCP 地址
	apiAddr string // 扩展接口地址
	keyFile string
	cancel  context.CancelFunc
	done    chan error
	stopped bool
	err     error
}

// startExtRelay 按 cmd/relay 的装配方式（extapi.Install，事件缓冲与落盘取默认值）在随机 loopback
// 端口起 relay，等扩展接口开始监听后返回。stateDir 为空时与没有 --state-dir 一样：事件只在内存里、
// 不落盘。测试结束时若还没停就停掉。
func startExtRelay(t *testing.T, stateDir, keyFile string) *extRelay {
	t.Helper()
	r := &extRelay{
		addr:    freePort(t),
		apiAddr: freePort(t),
		keyFile: keyFile,
		done:    make(chan error, 1),
	}
	spill := int64(extapi.DefaultSpillMB << 20)
	if stateDir == "" {
		spill = 0
	}
	srv, err := relay.NewServer(&relay.Config{
		ListenAddr:            r.addr,
		CodeTTL:               time.Minute,
		CodeLength:            10,
		StateDir:              stateDir,
		DisableSourceIPLimits: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	h, err := extapi.Install(srv, extapi.HostConfig{
		Listen:  r.apiAddr,
		KeyFile: r.keyFile,
		Events: extapi.Config{
			StateDir:    stateDir,
			BufferBytes: extapi.DefaultBufferMB << 20,
			SpillBytes:  spill,
		},
		ListenInfo: relayext.ListenInfo{TCP: r.addr, Plain: true},
	})
	if err != nil {
		t.Fatalf("extapi.Install: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	ready := make(chan struct{})
	go func() { r.done <- srv.StartWithContextReady(ctx, func() { close(ready) }) }()
	select {
	case <-ready:
	case err := <-r.done:
		cancel()
		t.Fatalf("relay 启动失败：%v", err)
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("relay 启动超时")
	}
	t.Cleanup(func() { _ = r.stop() })
	waitUntil(t, 10*time.Second, "扩展接口开始监听", func() bool { return h.Addr() != nil })
	return r
}

// stop 停下 relay 并等它结束，返回 StartWithContextReady 的结果。可重复调用。
func (r *extRelay) stop() error {
	if r.stopped {
		return r.err
	}
	r.stopped = true
	r.cancel()
	select {
	case r.err = <-r.done:
	case <-time.After(30 * time.Second):
		r.err = errors.New("relay 30 秒内没有结束")
	}
	return r.err
}

// startRealShare 跑一个真实的被协助端（share 主循环，P2P 关闭），返回协助码与停止函数；停止函数
// 可重复调用，测试结束时若还没停就停掉。
func startRealShare(t *testing.T, relayAddr string) (string, func()) {
	t.Helper()
	codeFile := filepath.Join(t.TempDir(), "code.json")
	share := newTestShare(relayAddr, codeFile)
	share.client.config.P2PMode = "disabled"
	loop := &surviveEnv{t: t, share: share}
	loop.startShareLoop()
	stopped := false
	stop := func() {
		if !stopped {
			stopped = true
			loop.stopLoop()
		}
	}
	t.Cleanup(stop)
	return waitForCodeFile(t, codeFile), stop
}

// teardownHelp 拆掉协助端当前的会话（没有会话时什么也不做）。
func teardownHelp(b *HelpMCPBootstrap) {
	if l := activeLink(b); l != nil {
		l.teardown(errors.New("test done"))
	}
}

// connectHelp 让协助端 connect 一次（10 秒为限）。
func connectHelp(b *HelpMCPBootstrap, args json.RawMessage) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return b.doConnect(ctx, args)
}

// extEventWatch 经 SDK 顺序读事件流（长轮询），按条件等下一条匹配的事件。
type extEventWatch struct {
	t      *testing.T
	c      *relayext.Client
	logID  string
	cursor uint64
}

// next 从游标往后读，返回第一条满足 match 的事件；15 秒内没等到则失败。
func (w *extEventWatch) next(what string, match func(relayext.Event) bool) relayext.Event {
	w.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		page, err := w.c.Events(ctx, w.logID, w.cursor, 0, 2*time.Second)
		cancel()
		if err != nil {
			w.t.Fatalf("读事件（after %d）：%v", w.cursor, err)
		}
		for _, ev := range page.Events {
			w.cursor = ev.Seq
			if match(ev) {
				return ev
			}
		}
	}
	w.t.Fatalf("15 秒内没有等到事件：%s（cursor=%d）", what, w.cursor)
	return relayext.Event{}
}

// session 等下一条指定 kind 的会话事件；sid 非空时还要求是这个会话。
func (w *extEventWatch) session(kind, sid string) relayext.SessionEventData {
	w.t.Helper()
	var data relayext.SessionEventData
	w.next("会话事件 "+kind, func(ev relayext.Event) bool {
		if ev.Type != relayext.EventSession {
			return false
		}
		var d relayext.SessionEventData
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			w.t.Fatalf("会话事件解码：%v（%s）", err, ev.Data)
		}
		if d.Kind != kind || (sid != "" && d.Session.SessionID != sid) {
			return false
		}
		data = d
		return true
	})
	return data
}

// conn 等下一条指定结果的 loopback 连接结果事件。
func (w *extEventWatch) conn(outcome, detail string) {
	w.t.Helper()
	w.next(fmt.Sprintf("连接结果 %s/%s", outcome, detail), func(ev relayext.Event) bool {
		if ev.Type != relayext.EventConn {
			return false
		}
		var d relayext.ConnEventData
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			w.t.Fatalf("连接结果事件解码：%v（%s）", err, ev.Data)
		}
		return d.IP == "127.0.0.1" && d.Outcome == outcome && d.Detail == detail
	})
}

// snapshot 读会话快照，要求在线列表里恰好只有会话 sid。
func (w *extEventWatch) snapshot(ctx context.Context, sid string) relayext.SessionView {
	w.t.Helper()
	resp, _, err := w.c.Sessions(ctx, false)
	if err != nil {
		w.t.Fatalf("会话快照：%v", err)
	}
	if len(resp.Sessions) != 1 || resp.Sessions[0].SessionID != sid {
		w.t.Fatalf("会话快照 = %+v，应只有会话 %s", resp.Sessions, sid)
	}
	return resp.Sessions[0]
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// assertRefused 要求 addr 上已经没有 TCP 监听。
func assertRefused(t *testing.T, addr string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err == nil {
		conn.Close()
		t.Fatalf("%s 仍在监听", addr)
	}
}

// goroutineSnapshot 返回当前所有 goroutine：编号 → 调用栈。
func goroutineSnapshot() map[int]string {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	out := make(map[int]string)
	for _, g := range strings.Split(string(buf), "\n\n") {
		var id int
		if _, err := fmt.Sscanf(g, "goroutine %d ", &id); err == nil {
			out[id] = g
		}
	}
	return out
}

// waitNoNewGoroutines 等 before 之后新起的 goroutine 全部退出（最多 budget），超时则列出残留的调用栈。
// 调用栈第一帧含 ignore 中任一片段的 goroutine 不计入。
func waitNoNewGoroutines(t *testing.T, before map[int]string, budget time.Duration, ignore ...string) {
	t.Helper()
	deadline := time.Now().Add(budget)
	for {
		var leaked []string
		for id, stack := range goroutineSnapshot() {
			if _, ok := before[id]; !ok && !topFrameMatches(stack, ignore) {
				leaked = append(leaked, stack)
			}
		}
		if len(leaked) == 0 {
			return
		}
		if time.Now().After(deadline) {
			sort.Strings(leaked)
			t.Fatalf("%v 后仍有 %d 个本用例起的 goroutine 没有退出：\n\n%s", budget, len(leaked), strings.Join(leaked, "\n\n"))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// topFrameMatches 报告调用栈的第一帧（goroutine 当前所在的函数）是否含 frags 中任一片段。
func topFrameMatches(stack string, frags []string) bool {
	lines := strings.SplitN(stack, "\n", 3)
	if len(lines) < 2 {
		return false
	}
	for _, f := range frags {
		if strings.Contains(lines[1], f) {
			return true
		}
	}
	return false
}
