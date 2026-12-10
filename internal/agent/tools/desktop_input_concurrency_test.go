package tools

import (
	"image"
	"sync"
	"testing"
)

// 注入与"统一抬起"并发进行时，账本不能残留、注入不能死锁。
// ReleaseAllInputs 会抢 inputSem；正常注入路径也抢它——两者只能串行，
// 且 inputState.mu 永远在 inputSem 之内获取（释放路径与记账路径一致）。
func TestConcurrentInjectAndRelease(t *testing.T) {
	f := &stateFake{}
	installStateFake(t, f)
	ops := f.ops()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				// 成对按下/抬起，避免账本无限增长。
				if err := injectKey(ops, "a", false); err != nil {
					t.Errorf("key down: %v", err)
					return
				}
				if err := injectKey(ops, "a", true); err != nil {
					t.Errorf("key up: %v", err)
					return
				}
				_ = injectMouse(ops, "move", i, j, "", 0)
			}
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 100; j++ {
			if n := ReleaseAllInputs(); n < 0 {
				t.Errorf("released=%d", n)
			}
		}
	}()
	wg.Wait()

	// 结束时账本应为空（最后的释放把它们清掉了，ups 也配对）。
	if n := HeldInputCount(); n != 0 {
		t.Fatalf("仍有 %d 项未释放", n)
	}
	if err := ReleaseAllInputs(); err != 0 {
		t.Fatalf("末次释放应无事可做，实际 %d", err)
	}
}

// click 在 apply 内部 down+up：并发时账本必须成对归零，不能越积越多。
func TestConcurrentClicksLeaveNoResidue(t *testing.T) {
	f := &stateFake{}
	installStateFake(t, f)
	ops := f.ops()
	tool := &InputTool{enabled: true, ops: ops}
	rect := image.Rect(0, 0, 10, 10)

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 30; j++ {
				if err := tool.apply(ops, rect, InputEvent{Type: "click", X: 0.5, Y: 0.5}); err != nil {
					t.Errorf("click: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if n := HeldInputCount(); n != 0 {
		t.Fatalf("click 后仍有 %d 项残留", n)
	}
}
