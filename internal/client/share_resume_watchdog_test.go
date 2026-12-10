package client

import (
	"testing"
	"time"
)

// 保留期内 relay 每闪断一次都会再走一遍 waitAndHandleTunnel 的收尾 defer，
// 而轮次（epoch）没有换代。看门狗必须去重，否则每次闪断都多留一个 goroutine。
func TestResumeInputWatchdogDedup(t *testing.T) {
	s := &ShareMode{}
	s.p2pMu.Lock()
	s.p2pEpoch = 7
	s.p2pAwaitingResume = true
	s.p2pMu.Unlock()

	s.startResumeInputWatchdog()
	s.p2pMu.Lock()
	live := s.p2pInputWatchdogLive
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
	s := &ShareMode{}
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
