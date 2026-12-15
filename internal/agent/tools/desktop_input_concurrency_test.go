package tools

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
)

// 注入（走真实 InputTool.Run 持有 inputSem）与"统一抬起"并发进行时，账本不能残留、注入不能死锁。
// ReleaseAllInputs 会抢 inputSem；InputTool.Run 也抢它——两者只能串行，
// 且 inputState.mu 永远在 inputSem 之内获取（释放路径与记账路径一致）。
func TestConcurrentInjectAndRelease(t *testing.T) {
	f := &stateFake{}
	installStateFake(t, f)
	tool := &InputTool{enabled: true, ops: f.ops()}
	args := json.RawMessage(`{"events":[{"type":"key_down","key":"a"},{"type":"key_up","key":"a"},{"type":"move","x":0.5,"y":0.5}]}`)

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				if _, err := tool.Run(context.Background(), args, nil); err != nil {
					t.Errorf("InputTool.Run: %v", err)
					return
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 60; j++ {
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
	if n := ReleaseAllInputs(); n != 0 {
		t.Fatalf("末次释放应无事可做，实际 %d", n)
	}
}

// click 在 Run/apply 内部 down+up：经 InputTool.Run 并发时账本必须成对归零，不能越积越多。
func TestConcurrentClicksLeaveNoResidue(t *testing.T) {
	f := &stateFake{}
	installStateFake(t, f)
	tool := &InputTool{enabled: true, ops: f.ops()}
	args := json.RawMessage(`{"events":[{"type":"click","x":0.5,"y":0.5}]}`)

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if _, err := tool.Run(context.Background(), args, nil); err != nil {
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
