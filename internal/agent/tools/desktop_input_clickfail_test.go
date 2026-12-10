package tools

import (
	"errors"
	"image"
	"testing"
)

// click/dblclick 的 down 成功、up 失败时，必须当场补一次 up：
//
//	held.note() 不认 click/dblclick，批次失败的统一收尾看不到这中间的按下态；
//	账本里虽然有 left，但 held.release() 也抬不到它（buttons 是空的）。
// 不补这一下，鼠标左键就会一直按在被协助方的机器上——正是本项要修的故障。

func TestClickUpFailureReleasesButtonImmediately(t *testing.T) {
	// 只让第一次 up 失败：补抬那一下要成功，账本才能清干净。
	f := &stateFake{failOnce: map[string]error{"mouse up left": errors.New("boom")}}
	installStateFake(t, f)
	ops := f.ops()
	tool := &InputTool{enabled: true, ops: ops}
	rect := image.Rect(0, 0, 100, 100)

	err := tool.apply(ops, rect, InputEvent{Type: "click", X: 0.5, Y: 0.5})
	if err == nil {
		t.Fatal("预期 up 失败")
	}

	// 关键断言：补抬成功后账本里不能留下 left。
	if n := HeldInputCount(); n != 0 {
		t.Fatalf("click 失败后仍有 %d 项残留", n)
	}

	// 注入序列里应当看到第二发 up（补抬），而不是只有失败的那一发。
	calls := f.snapshot()
	ups := 0
	for _, c := range calls {
		if c == "mouse up left" {
			ups++
		}
	}
	if ups < 2 {
		t.Fatalf("应在失败后补发一次 up，实际 up 次数 %d（%v）", ups, calls)
	}
}

// 补抬也失败时，按键必须留在账上：平台层可能真的还按着，交给后续
// ReleaseAllInputs 再试，绝不能在账本上假装已经抬起。
func TestClickCompensatingUpFailureKeepsButtonTracked(t *testing.T) {
	f := &stateFake{fail: map[string]error{"mouse up left": errors.New("boom")}}
	installStateFake(t, f)
	ops := f.ops()
	tool := &InputTool{enabled: true, ops: ops}
	rect := image.Rect(0, 0, 100, 100)

	if err := tool.apply(ops, rect, InputEvent{Type: "click", X: 0.5, Y: 0.5}); err == nil {
		t.Fatal("预期 up 失败")
	}
	inputState.mu.Lock()
	_, held := inputState.buttons["left"]
	inputState.mu.Unlock()
	if !held {
		t.Fatal("补抬也失败时，鼠标键应留在账上等后续释放")
	}
	// 后续释放仍然能把这次失败补上（这里让 fake 不再失败）。
	f.mu.Lock()
	f.fail = nil
	f.mu.Unlock()
	if n := ReleaseAllInputs(); n != 1 {
		t.Fatalf("释放=%d, want 1", n)
	}
}

// 成功的 dblclick 不应留下任何按下项。
func TestDblclickSuccessLeavesNoResidue(t *testing.T) {
	f := &stateFake{}
	installStateFake(t, f)
	ops := f.ops()
	tool := &InputTool{enabled: true, ops: ops}
	rect := image.Rect(0, 0, 100, 100)

	if err := tool.apply(ops, rect, InputEvent{Type: "dblclick", X: 0.5, Y: 0.5}); err != nil {
		t.Fatalf("dblclick 应成功: %v", err)
	}
	if n := HeldInputCount(); n != 0 {
		t.Fatalf("成功 dblclick 后残留 %d 项", n)
	}
	// 两次按下两次抬起。
	calls := f.snapshot()
	downs, ups := 0, 0
	for _, c := range calls {
		switch c {
		case "mouse down left":
			downs++
		case "mouse up left":
			ups++
		}
	}
	if downs != 2 || ups != 2 {
		t.Fatalf("dblclick 应为 2 次 down + 2 次 up，实际 %d/%d（%v）", downs, ups, calls)
	}
}
