package tools

import (
	"errors"
	"image"
	"sync"
	"testing"
	"time"
)

// stateFake 是专门给进程级跟踪器用的假后端：记录注入顺序，可按调用注入错误。
type stateFake struct {
	mu       sync.Mutex
	calls    []string
	fail     map[string]error // 每次都失败
	failOnce map[string]error // 只失败第一次，用来模拟"补抬那一下成功了"
}

func (f *stateFake) Mouse(kind string, x, y int, button string, delta int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := "mouse " + kind + " " + button
	f.calls = append(f.calls, key)
	if err, ok := f.failOnce[key]; ok {
		delete(f.failOnce, key)
		return err
	}
	return f.fail[key]
}

func (f *stateFake) Key(key string, up bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := "key " + key
	if up {
		k += " up"
	} else {
		k += " down"
	}
	f.calls = append(f.calls, k)
	if err, ok := f.failOnce[k]; ok {
		delete(f.failOnce, k)
		return err
	}
	return f.fail[k]
}

func (f *stateFake) reset() {
	f.mu.Lock()
	f.calls = nil
	f.mu.Unlock()
}

func (f *stateFake) snapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *stateFake) ops() *DesktopOps {
	return &DesktopOps{
		Mouse:  f.Mouse,
		Key:    f.Key,
		Bounds: func(int) (image.Rectangle, error) { return image.Rect(0, 0, 800, 600), nil },
	}
}

// installStateFake 用 override 把 lazyDesktopOps 指向 fake，用例结束还原。
//
// 不走 sharedOps/Once：复制 sync.Once 是未定义行为（go vet 会报），且 Once 已被别的
// 用例消耗时改 sharedOps 会被后者的 cleanup 覆盖。
func installStateFake(t *testing.T, f *stateFake) {
	t.Helper()
	desktopOpsOverride.Store(f.ops())
	resetInputStateForTest()
	t.Cleanup(func() {
		desktopOpsOverride.Store(nil)
		resetInputStateForTest()
	})
}

func TestReleaseAllInputsReleasesHeldKeysAndButtons(t *testing.T) {
	f := &stateFake{}
	installStateFake(t, f)
	ops := f.ops()

	if err := injectKey(ops, "Control", false); err != nil {
		t.Fatalf("key_down: %v", err)
	}
	if err := injectKey(ops, "a", false); err != nil {
		t.Fatalf("key_down: %v", err)
	}
	if err := injectMouse(ops, "down", 10, 20, "left", 0); err != nil {
		t.Fatalf("down: %v", err)
	}
	f.reset()

	if n := ReleaseAllInputs(); n != 3 {
		t.Fatalf("released=%d, want 3", n)
	}
	got := f.snapshot()
	want := []string{"mouse up left", "key a up", "key Control up"}
	if len(got) != len(want) {
		t.Fatalf("calls=%v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("calls=%v, want %v", got, want)
		}
	}
	if n := ReleaseAllInputs(); n != 0 {
		t.Fatalf("second release=%d, want 0", n)
	}
}

// click/dblclick 在 apply 内部 down+up，登记点必须覆盖到：若 up 失败，按下的鼠标键
// 仍要留在账上，由收尾统一抬起。
func TestClickUpFailureLeavesButtonTracked(t *testing.T) {
	f := &stateFake{fail: map[string]error{"mouse up left": errors.New("boom")}}
	installStateFake(t, f)
	ops := f.ops()
	tool := &InputTool{enabled: true, ops: ops}
	rect := image.Rect(0, 0, 100, 100)

	if err := tool.apply(ops, rect, InputEvent{Type: "click", X: 0.5, Y: 0.5}); err == nil {
		t.Fatal("expected error from up")
	}
	inputState.mu.Lock()
	_, held := inputState.buttons["left"]
	inputState.mu.Unlock()
	if !held {
		t.Fatal("mouse button should stay tracked after up failure")
	}
}

func TestClickSuccessDoesNotLeaveButtonTracked(t *testing.T) {
	f := &stateFake{}
	installStateFake(t, f)
	ops := f.ops()
	tool := &InputTool{enabled: true, ops: ops}
	rect := image.Rect(0, 0, 100, 100)

	if err := tool.apply(ops, rect, InputEvent{Type: "dblclick", X: 0.5, Y: 0.5}); err != nil {
		t.Fatalf("dblclick: %v", err)
	}
	inputState.mu.Lock()
	n := len(inputState.buttons)
	inputState.mu.Unlock()
	if n != 0 {
		t.Fatalf("tracked buttons=%d, want 0", n)
	}
}

// 跨批次按住 Shift 再松开：跟踪器必须能正确配对，不能在中间误清。
func TestCrossBatchModifierStillWorks(t *testing.T) {
	f := &stateFake{}
	installStateFake(t, f)
	ops := f.ops()

	if err := injectKey(ops, "Shift", false); err != nil {
		t.Fatal(err)
	}
	if n := ReleaseAllInputs(); n != 1 {
		t.Fatalf("released=%d, want 1", n)
	}
	// 释放后账本已空，后续的 up 不应 panic 也不应留下残余。
	if err := injectKey(ops, "Shift", true); err != nil {
		t.Fatal(err)
	}
	inputState.mu.Lock()
	n := len(inputState.mods)
	inputState.mu.Unlock()
	if n != 0 {
		t.Fatalf("mods=%d, want 0", n)
	}
}

// 按下与抬起用不同写法（Control vs ControlLeft）时不能留下永远抬不掉的残余。
func TestAliasedKeysPairUp(t *testing.T) {
	f := &stateFake{}
	installStateFake(t, f)
	ops := f.ops()

	if err := injectKey(ops, "ControlLeft", false); err != nil {
		t.Fatal(err)
	}
	if err := injectKey(ops, "Control", true); err != nil {
		t.Fatal(err)
	}
	inputState.mu.Lock()
	n := len(inputState.mods)
	inputState.mu.Unlock()
	if n != 0 {
		t.Fatalf("mods=%d, want 0", n)
	}
}

// 空账本时不能去抢注入锁：会话收尾每轮都会调一次 ReleaseAllInputs，若此时恰有注入
// 卡在平台调用上，抢锁会白等满 5 秒（lockInputTimeout），把收尾拖住、延迟重连。
// 这里直接占住 inputSem 再调：空账本必须立刻返回，而不是等锁超时。
func TestReleaseAllInputsEmptyLedgerSkipsLock(t *testing.T) {
	f := &stateFake{}
	installStateFake(t, f)
	resetInputStateForTest()

	inputSem <- struct{}{} // 模拟"别人正握着注入锁"
	defer func() { <-inputSem }()

	done := make(chan int, 1)
	go func() { done <- ReleaseAllInputs() }()
	select {
	case n := <-done:
		if n != 0 {
			t.Fatalf("空账本应释放 0 项，实际 %d", n)
		}
	case <-time.After(time.Second):
		t.Fatal("空账本不应等注入锁：被卡在 lockInputTimeout")
	}
	if got := f.snapshot(); len(got) != 0 {
		t.Fatalf("空账本不应有任何注入，实际 %v", got)
	}
}

// 释放失败不应自我死锁，也不应把账本卡住。
func TestReleaseAllInputsNoDeadlock(t *testing.T) {
	f := &stateFake{fail: map[string]error{"key a up": errors.New("boom")}}
	installStateFake(t, f)
	ops := f.ops()

	if err := injectKey(ops, "a", false); err != nil {
		t.Fatal(err)
	}
	if n := ReleaseAllInputs(); n != 0 {
		t.Fatalf("released=%d, want 0 (up failed)", n)
	}
	if err := injectKey(ops, "b", false); err != nil {
		t.Fatal(err)
	}
	if n := ReleaseAllInputs(); n != 1 {
		t.Fatalf("released=%d, want 1", n)
	}
}

// Shift+a 按下 "a"、抬起时因 Shift 状态差异变成 "A"：大小写折叠必须配对消除，不能卡键。
func TestCanonKeyCaseFoldPairsUp(t *testing.T) {
	f := &stateFake{}
	installStateFake(t, f)
	ops := f.ops()

	if err := injectKey(ops, "a", false); err != nil {
		t.Fatal(err)
	}
	if err := injectKey(ops, "A", true); err != nil {
		t.Fatal(err)
	}
	inputState.mu.Lock()
	n := len(inputState.keys)
	inputState.mu.Unlock()
	if n != 0 {
		t.Fatalf("keys=%d, want 0 after case-folded up", n)
	}
}
