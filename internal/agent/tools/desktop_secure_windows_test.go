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
