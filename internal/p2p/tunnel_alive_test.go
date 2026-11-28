package p2p

import (
	"testing"
	"time"
)

// IsAlive 供 share 端经心跳向 relay 上报隧道存活状态（relay 侧的 P2P 租约），只用于让
// 会话快照显示连接方式，隧道去留不看它。判据：未关闭，且距最近一次收到对端数据不超过
// peerTimeout（保活包每 10s 一个，60s 没有任何包即认为对端不可达）。

func TestUDPTunnelIsAlive(t *testing.T) {
	t1, t2 := createTunnelPair(t)
	defer t1.Close()
	defer t2.Close()

	if !t2.IsAlive() {
		t.Fatal("新建隧道应判定为存活")
	}

	// 距最近收到数据超过 peerTimeout：判死（不等待真实超时，直接改最近收包时刻）。
	t2.lastRecvMu.Lock()
	t2.lastRecvTime = time.Now().Add(-peerTimeout - time.Second)
	t2.lastRecvMu.Unlock()
	if t2.IsAlive() {
		t.Fatal("超过 peerTimeout 没收到对端数据应判死")
	}

	// 对端来了数据之后 recvLoop 刷新最近收包时刻：恢复存活。
	if _, err := t1.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if t2.IsAlive() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("收到对端数据后应恢复存活")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestUDPTunnelIsAliveAfterClose(t *testing.T) {
	t1, t2 := createTunnelPair(t)
	defer t1.Close()
	t2.Close()
	if t2.IsAlive() {
		t.Fatal("已关闭的隧道应判死")
	}
}
