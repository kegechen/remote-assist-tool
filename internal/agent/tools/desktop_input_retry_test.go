package tools

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

// 端到端回归：整条 Run 失败路径上，"本批立刻抬起"失败时，按键必须留在进程账本里，
// 由收尾统一释放兜底。这是本节最核心的保证——否则 Ctrl 会永久按在被协助方的机器上。
//
// 旧实现先 forgetTrackedInputs 再 held.release：ledger 先被抹干净，release 失败后
// 收尾找不到它，按键就永远抬不起来了。

func TestRunFailureKeepsUnreleasedHeldForSessionEnd(t *testing.T) {
	f := &stateFake{failOnce: map[string]error{"key Control up": errors.New("boom")}}
	installStateFake(t, f)
	ops := f.ops()
	// "wheel" 的 down 用于让批次在中途失败（helper 只把它当普通 mouse kind）。
	f.failOnce["mouse wheel "] = errors.New("boom")
	tool := &InputTool{enabled: true, ops: ops}

	_, err := tool.Run(context.Background(), json.RawMessage(
		`{"events":[{"type":"key_down","key":"Control"},{"type":"wheel","x":0.5,"y":0.5,"dy":120}]}`), nil)
	if err == nil {
		t.Fatal("wheel 失败应报错")
	}

	// 本批的 Ctrl 抬起失败，账本必须仍记着它。
	inputState.mu.Lock()
	_, held := inputState.mods["Control"]
	inputState.mu.Unlock()
	if !held {
		t.Fatal("本批抬起失败后，Ctrl 必须留在账上等会话收尾重试")
	}

	// 会话收尾兜底能把它抬起来。
	if n := ReleaseAllInputs(); n != 1 {
		t.Fatalf("收尾应补抬 1 项，实际 %d", n)
	}
	if n := HeldInputCount(); n != 0 {
		t.Fatalf("补抬后账本应清空，实际残留 %d", n)
	}
}

// 本批抬起成功时，账本同步清空，收尾不会重复注入。
func TestRunFailureSuccessfulReleaseLeavesLedgerClean(t *testing.T) {
	f := &stateFake{failOnce: map[string]error{"mouse wheel ": errors.New("boom")}}
	installStateFake(t, f)
	ops := f.ops()
	tool := &InputTool{enabled: true, ops: ops}

	if _, err := tool.Run(context.Background(), json.RawMessage(
		`{"events":[{"type":"key_down","key":"Shift"},{"type":"wheel","x":0.5,"y":0.5,"dy":120}]}`), nil); err == nil {
		t.Fatal("wheel 失败应报错")
	}
	if n := HeldInputCount(); n != 0 {
		t.Fatalf("抬起成功后账本应清空，实际残留 %d", n)
	}
	if n := ReleaseAllInputs(); n != 0 {
		t.Fatalf("不应重复释放，实际 %d", n)
	}
}
