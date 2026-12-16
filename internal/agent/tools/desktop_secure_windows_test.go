//go:build windows

package tools

import "testing"

func TestWinDeskLanePinsSingleOSThread(t *testing.T) {
	lane := &winDeskLane{}
	var firstTID uintptr
	for i := 0; i < 16; i++ {
		var tid uintptr
		lane.do(func() {
			tid, _, _ = pGetCurrentThreadId.Call()
		})
		if tid == 0 {
			t.Fatal("GetCurrentThreadId returned 0")
		}
		if firstTID == 0 {
			firstTID = tid
		} else if tid != firstTID {
			t.Fatalf("lane drifted across OS threads: want %d, got %d (iter %d)", firstTID, tid, i)
		}
	}
}

func TestWinDeskSyncInputDesktopSameNoSwitch(t *testing.T) {
	if got := desktopName(0); got != "" {
		t.Fatalf("desktopName(0) = %q, want empty", got)
	}
	lane := &winDeskLane{}
	var curName string
	lane.do(func() {
		tid, _, _ := pGetCurrentThreadId.Call()
		hCur, _, _ := pGetThreadDesktop.Call(tid)
		curName = desktopName(hCur)
	})
	if curName == "" {
		t.Skip("headless session without interactive desktop name")
	}
	st := winDeskState{curName: curName}
	if switched := syncInputDesktop(&st); switched {
		if st.hDesk != 0 {
			pCloseDesktop.Call(st.hDesk)
		}
		t.Fatalf("expected no switch when already on %q", curName)
	}
	if st.hDesk != 0 {
		pCloseDesktop.Call(st.hDesk)
		t.Fatal("expected hDesk to remain 0 when no switch occurred")
	}
}

// TestWinDeskLaneRespawnOnBusy 验证 SetThreadDesktop 返回 ERROR_BUSY 时：
// 1. 立即执行 onEnter 清理并切换到全新 OS 线程完成当前任务（不丢任务、不死锁）；
// 2. 冷却窗内再次返回 busy 不无限重建，仍顺利执行任务；
// 3. 在非 lane 线程上调用 resyncOnLane 安全返回 false。
func TestWinDeskLaneRespawnOnBusy(t *testing.T) {
	calls := 0
	enters := 0
	forceSwitch := false
	lane := &winDeskLane{
		onEnter: func() { enters++ },
		syncFn: func(*winDeskState) (bool, bool) {
			if forceSwitch {
				forceSwitch = false
				return true, false
			}
			calls++
			// 第 2 次任务首次进入触发 busy，重建后第 3 次成功；第 4 次在冷却内再次 busy 不应死循环。
			if calls == 2 || calls == 4 {
				return false, true
			}
			return false, false
		},
	}
	t.Cleanup(func() {
		if lane.reqCh != nil {
			close(lane.reqCh)
		}
	})

	var tid1, tid2, tid3 uintptr
	lane.do(func() { tid1, _, _ = pGetCurrentThreadId.Call() })
	lane.do(func() { tid2, _, _ = pGetCurrentThreadId.Call() })
	var resynced bool
	lane.do(func() {
		tid3, _, _ = pGetCurrentThreadId.Call()
		forceSwitch = true
		resynced = lane.resyncOnLane()
	})

	if tid1 == 0 || tid2 == 0 || tid3 == 0 {
		t.Fatalf("unexpected zero tid: %d %d %d", tid1, tid2, tid3)
	}
	if tid2 == tid1 {
		t.Fatalf("expected respawn to allocate a fresh OS thread after ERROR_BUSY, both got tid=%d", tid1)
	}
	if tid3 != tid2 {
		t.Fatalf("cooldown should prevent immediate second respawn: tid2=%d tid3=%d", tid2, tid3)
	}
	if !resynced {
		t.Fatal("expected resyncOnLane inside lane worker to return true when desktop switched")
	}
	if enters != 2 {
		t.Fatalf("expected onEnter called twice (respawn + resync switch), got %d", enters)
	}
	if lane.resyncOnLane() {
		t.Fatal("calling resyncOnLane from a non-lane goroutine must return false")
	}
}
