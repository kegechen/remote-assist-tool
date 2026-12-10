package tools

import (
	"testing"
	"time"
)

// P2P 保留期的看门狗靠这个时间戳判断"协助端是否还在操作"。
// 它必须在每次成功注入后被推进，且在注入失败时不动（失败说明没真正落到目标机）。

func TestLastInputActivityAdvances(t *testing.T) {
	f := &stateFake{}
	installStateFake(t, f)
	ops := f.ops()

	lastInputNanos.Store(0)
	if !LastInputActivity().IsZero() {
		t.Fatal("从未注入时应返回零值")
	}

	if err := injectKey(ops, "a", false); err != nil {
		t.Fatal(err)
	}
	first := LastInputActivity()
	if first.IsZero() {
		t.Fatal("成功注入后应记录时间")
	}
	if time.Since(first) > time.Second {
		t.Fatalf("记录的时间不合理: %v", first)
	}

	// 再注入一次，时间必须前进（不能只写一次）。
	time.Sleep(2 * time.Millisecond)
	if err := injectMouse(ops, "move", 1, 1, "", 0); err != nil {
		t.Fatal(err)
	}
	if !LastInputActivity().After(first) {
		t.Fatal("第二次注入后时间未前进")
	}
}

func TestLastInputActivityNotAdvancedOnFailure(t *testing.T) {
	f := &stateFake{fail: map[string]error{"key a down": errBoom}}
	installStateFake(t, f)
	ops := f.ops()

	lastInputNanos.Store(0)
	if err := injectKey(ops, "a", false); err == nil {
		t.Fatal("预期注入失败")
	}
	if !LastInputActivity().IsZero() {
		t.Fatal("注入失败不应记录活动时间（看门狗会因此误判协助端仍在操作）")
	}
}

var errBoom = &boomError{}

type boomError struct{}

func (*boomError) Error() string { return "boom" }
