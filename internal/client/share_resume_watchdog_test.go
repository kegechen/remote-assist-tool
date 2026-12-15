package client

import (
	"testing"
	"time"
)

func stopWatchdogAfterTest(t *testing.T, s *ShareMode) {
	t.Helper()
	t.Cleanup(func() {
		s.p2pMu.Lock()
		s.p2pAwaitingResume = false
		s.p2pMu.Unlock()
	})
}

// 保留期内 relay 每闪断一次都会再走一遍 waitAndHandleTunnel 的收尾 defer，
// 而轮次（epoch）没有换代。看门狗必须去重，否则每次闪断都多留一个 goroutine。
func TestResumeInputWatchdogDedup(t *testing.T) {
	oldTick := resumeInputWatchdogTick
	resumeInputWatchdogTick = 20 * time.Millisecond
	t.Cleanup(func() { resumeInputWatchdogTick = oldTick })

	s := &ShareMode{}
	stopWatchdogAfterTest(t, s)
	s.p2pMu.Lock()
	s.p2pEpoch = 7
	s.p2pAwaitingResume = false
	s.p2pMu.Unlock()

	// 非保留态不应启动看门狗。
	s.startResumeInputWatchdog()
	s.p2pMu.Lock()
	live := s.p2pInputWatchdogLive
	s.p2pMu.Unlock()
	if live {
		t.Fatal("非保留态不应启动看门狗")
	}

	s.p2pMu.Lock()
	s.p2pAwaitingResume = true
	s.p2pMu.Unlock()

	s.startResumeInputWatchdog()
	s.p2pMu.Lock()
	live = s.p2pInputWatchdogLive
	s.p2pMu.Unlock()
	if !live {
		t.Fatal("启动后应标记为在跑")
	}

	// 同一轮再调：不应重复启动。
	s.startResumeInputWatchdog()
	s.p2pMu.Lock()
	live = s.p2pInputWatchdogLive
	s.p2pMu.Unlock()
	if !live {
		t.Fatal("重复调用不应清掉在跑标志")
	}
}

// 关键回归：同一轮里"保留 → 续会话成功（等待位清空、看门狗退出）→ 再次闪断保留"，
// epoch 不变。看门狗必须能再起一次，否则协助端崩溃后按住的键会一直留着。
func TestResumeInputWatchdogRestartsWithinSameEpoch(t *testing.T) {
	oldTick := resumeInputWatchdogTick
	resumeInputWatchdogTick = 20 * time.Millisecond
	t.Cleanup(func() { resumeInputWatchdogTick = oldTick })

	s := &ShareMode{}
	stopWatchdogAfterTest(t, s)
	s.p2pMu.Lock()
	s.p2pEpoch = 3
	s.p2pAwaitingResume = true
	s.p2pMu.Unlock()

	s.startResumeInputWatchdog()
	// 等 goroutine 发现"已不在等待续会话"后自行退出并清标志。
	s.p2pMu.Lock()
	s.p2pAwaitingResume = false
	s.p2pMu.Unlock()

	deadline := time.Now().Add(5 * time.Second)
	for {
		s.p2pMu.Lock()
		live := s.p2pInputWatchdogLive
		s.p2pMu.Unlock()
		if !live {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("看门狗退出后未清除在跑标志")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// 同一 epoch 再次进入保留期：必须能重新启动。
	s.p2pMu.Lock()
	s.p2pAwaitingResume = true
	s.p2pMu.Unlock()
	s.startResumeInputWatchdog()
	s.p2pMu.Lock()
	live := s.p2pInputWatchdogLive
	s.p2pMu.Unlock()
	if !live {
		t.Fatal("同一轮内再次保留时，看门狗应能重新启动")
	}
}

// 换代（endP2PSession / beginP2PSession）必须主动把"在跑"标志归零：
// 旧看门狗退出时因 epoch 不等不会清它，不清就会让之后的保留期永远起不来看门狗。
func TestResumeInputWatchdogClearedOnEpochChange(t *testing.T) {
	s := &ShareMode{}
	s.p2pMu.Lock()
	s.p2pEpoch = 4
	s.p2pInputWatchdogLive = true
	s.p2pMu.Unlock()

	s.endP2PSession()
	s.p2pMu.Lock()
	live := s.p2pInputWatchdogLive
	s.p2pMu.Unlock()
	if live {
		t.Fatal("endP2PSession 换代后必须清掉看门狗在跑标志")
	}

	s.p2pMu.Lock()
	s.p2pInputWatchdogLive = true
	s.p2pMu.Unlock()
	s.beginP2PSession()
	s.p2pMu.Lock()
	live = s.p2pInputWatchdogLive
	s.p2pMu.Unlock()
	if live {
		t.Fatal("beginP2PSession 换代后必须清掉看门狗在跑标志")
	}
}

// 竞态窗口：旧看门狗判定"不再等待续会话"后、清理标志还没执行时，本轮又进入了保留态。
// 此时新的 startResumeInputWatchdog 看到 live=true 会被挡掉；旧看门狗清标志时必须补起一个，
// 否则本轮再无看门狗，协助端崩溃后按住的键就没人抬。
func TestResumeInputWatchdogRestartsAfterRaceExit(t *testing.T) {
	oldTick := resumeInputWatchdogTick
	resumeInputWatchdogTick = 20 * time.Millisecond
	t.Cleanup(func() { resumeInputWatchdogTick = oldTick })

	s := &ShareMode{}
	stopWatchdogAfterTest(t, s)
	s.p2pMu.Lock()
	s.p2pEpoch = 5
	s.p2pAwaitingResume = true // 已再次进入保留态
	s.p2pInputWatchdogLive = true
	s.p2pMu.Unlock()

	s.clearResumeInputWatchdog(5) // 模拟旧 goroutine 退出
	s.p2pMu.Lock()
	live := s.p2pInputWatchdogLive
	s.p2pMu.Unlock()
	if !live {
		t.Fatal("清理标志时若仍处于保留态，必须补起看门狗，否则本轮保护静默失效")
	}

	// 收尾：让新看门狗下一个 tick 自行退出。
	s.p2pMu.Lock()
	s.p2pAwaitingResume = false
	s.p2pMu.Unlock()
}

// 换代后旧看门狗退出时，不能把新一轮刚设的"在跑"标志清掉。
func TestResumeInputWatchdogClearIgnoresNewEpoch(t *testing.T) {
	s := &ShareMode{}
	s.p2pMu.Lock()
	s.p2pEpoch = 9
	s.p2pInputWatchdogLive = true
	s.p2pMu.Unlock()

	s.clearResumeInputWatchdog(8) // 旧的 epoch
	s.p2pMu.Lock()
	live := s.p2pInputWatchdogLive
	s.p2pMu.Unlock()
	if !live {
		t.Fatal("旧轮次的看门狗不应清掉新轮次的在跑标志")
	}

	s.clearResumeInputWatchdog(9)
	s.p2pMu.Lock()
	live = s.p2pInputWatchdogLive
	s.p2pMu.Unlock()
	if live {
		t.Fatal("本轮的看门狗退出后应清掉标志")
	}
}
