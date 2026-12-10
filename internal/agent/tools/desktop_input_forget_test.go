package tools

import "testing"

// 批次中途失败时的释放语义：held.release 走 injectKey/injectMouse，抬起成功会顺手清账，
// 抬起失败则留在账上等会话收尾的 ReleaseAllInputs 兜底重试。
//
// 关键：绝不能"预先抹账再释放"。那样一旦释放失败，账本已经干净了，
// ReleaseAllInputs 视为无事可做，被按住的键就永久留在了被协助方的机器上。

func TestBatchFailureSuccessReleaseClearsLedger(t *testing.T) {
	f := &stateFake{}
	installStateFake(t, f)
	ops := f.ops()

	if err := injectKey(ops, "Control", false); err != nil {
		t.Fatal(err)
	}
	held := heldInputs{keys: []string{"Control"}}
	held.release(ops)

	// 成功抬起后账本应当为空，且收尾不会重复注入第二次 up。
	if n := HeldInputCount(); n != 0 {
		t.Fatalf("抬起成功后账本应清空，实际残留 %d", n)
	}
	f.reset()
	if n := ReleaseAllInputs(); n != 0 {
		t.Fatalf("不应重复释放，实际释放 %d", n)
	}
	if got := f.snapshot(); len(got) != 0 {
		t.Fatalf("不应有任何注入，实际 %v", got)
	}
}

// 抬起失败时按键必须留在账上，交给后续 ReleaseAllInputs 重试。
func TestBatchFailureFailedReleaseKeepsLedgerForRetry(t *testing.T) {
	f := &stateFake{failOnce: map[string]error{"key Control up": errBoom}}
	installStateFake(t, f)
	ops := f.ops()

	if err := injectKey(ops, "Control", false); err != nil {
		t.Fatal(err)
	}
	held := heldInputs{keys: []string{"Control"}}
	held.release(ops)

	inputState.mu.Lock()
	_, stillHeld := inputState.mods["Control"]
	inputState.mu.Unlock()
	if !stillHeld {
		t.Fatal("本批抬起失败后，Ctrl 必须留在账上等收尾重试")
	}

	// 收尾重试成功（failOnce 已消耗），账本清空。
	if n := ReleaseAllInputs(); n != 1 {
		t.Fatalf("收尾应重试抬起 1 项，实际 %d", n)
	}
	if n := HeldInputCount(); n != 0 {
		t.Fatalf("重试成功后账本应清空，实际残留 %d", n)
	}
}

// release 只抬本批记下的键，不能误伤别的批次仍在按着的键。
func TestBatchReleaseOnlyTouchesBatch(t *testing.T) {
	f := &stateFake{}
	installStateFake(t, f)
	ops := f.ops()

	// 别的批次按着 Shift（跨批次保持）。
	if err := injectKey(ops, "Shift", false); err != nil {
		t.Fatal(err)
	}
	// 本批按下 a。
	if err := injectKey(ops, "a", false); err != nil {
		t.Fatal(err)
	}
	h := heldInputs{keys: []string{"a"}}
	h.release(ops)

	f.reset()
	if n := ReleaseAllInputs(); n != 1 {
		t.Fatalf("应只释放仍在按的 Shift，实际释放 %d", n)
	}
	got := f.snapshot()
	if len(got) != 1 || got[0] != "key Shift up" {
		t.Fatalf("释放序列不符: %v", got)
	}
}

// 收尾抬键时某项失败，必须写回账本，留给下一次收尾重试；不能"失败就丢"。
func TestReleaseFailureKeepsItemForRetry(t *testing.T) {
	// 首次 ReleaseAllInputs 时 Ctrl-up 失败；账本必须仍记着 Ctrl。
	f := &stateFake{failOnce: map[string]error{"key Control up": errBoom}}
	installStateFake(t, f)
	ops := f.ops()
	if err := injectKey(ops, "Control", false); err != nil {
		t.Fatal(err)
	}
	if n := ReleaseAllInputs(); n != 0 {
		t.Fatalf("本次释放失败，n 应为 0，实际 %d", n)
	}
	if n := HeldInputCount(); n != 1 {
		t.Fatalf("释放失败的项必须留在账上，实际 %d 项", n)
	}
	// 再试一次（failOnce 已消耗），这次能抬起。
	if n := ReleaseAllInputs(); n != 1 {
		t.Fatalf("重试应抬起 1 项，实际 %d", n)
	}
	if n := HeldInputCount(); n != 0 {
		t.Fatalf("重试成功后账本应清空，实际残留 %d", n)
	}
}

// 鼠标键同理：抬起失败要回账。
func TestReleaseButtonFailureKeepsItemForRetry(t *testing.T) {
	f := &stateFake{failOnce: map[string]error{"mouse up left": errBoom}}
	installStateFake(t, f)
	ops := f.ops()
	if err := injectMouse(ops, "down", 10, 20, "left", 0); err != nil {
		t.Fatal(err)
	}
	if n := ReleaseAllInputs(); n != 0 {
		t.Fatalf("本次释放失败，n 应为 0，实际 %d", n)
	}
	if n := HeldInputCount(); n != 1 {
		t.Fatalf("释放失败的鼠标键必须留在账上，实际 %d 项", n)
	}
	if n := ReleaseAllInputs(); n != 1 {
		t.Fatalf("重试应抬起 1 项，实际 %d", n)
	}
}

// 按下与抬起用不同写法时（ControlLeft 按下、账本归一为 Control），释放仍要能抬起并清账。
func TestBatchReleaseHandlesAliases(t *testing.T) {
	f := &stateFake{}
	installStateFake(t, f)
	ops := f.ops()

	if err := injectKey(ops, "ControlLeft", false); err != nil {
		t.Fatal(err)
	}
	h := heldInputs{keys: []string{"ControlLeft"}}
	h.release(ops)
	if n := ReleaseAllInputs(); n != 0 {
		t.Fatalf("别名释放后账本应已清空，实际仍释放 %d 项", n)
	}
}
