package p2p

import (
	"bytes"
	"crypto/rand"
	"net"
	"testing"
	"time"
)

func createTunnelPair(t *testing.T) (*UDPTunnel, *UDPTunnel) {
	t.Helper()

	addr1, err := net.ResolveUDPAddr("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr2, err := net.ResolveUDPAddr("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	conn1, err := net.ListenUDP("udp", addr1)
	if err != nil {
		t.Fatal(err)
	}
	conn2, err := net.ListenUDP("udp", addr2)
	if err != nil {
		t.Fatal(err)
	}

	resolvedAddr1 := conn1.LocalAddr().(*net.UDPAddr)
	resolvedAddr2 := conn2.LocalAddr().(*net.UDPAddr)

	tunnel1 := NewUDPTunnel(conn1, resolvedAddr2)
	tunnel2 := NewUDPTunnel(conn2, resolvedAddr1)

	return tunnel1, tunnel2
}

func TestTunnelBasicRoundtrip(t *testing.T) {
	t1, t2 := createTunnelPair(t)
	defer t1.Close()
	defer t2.Close()

	msg := []byte("hello world")

	// Write from t1, read from t2
	n, err := t1.Write(msg)
	if err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	if n != len(msg) {
		t.Fatalf("Write returned %d, want %d", n, len(msg))
	}

	buf := make([]byte, 1024)
	n, err = t2.Read(buf)
	if err != nil {
		t.Fatalf("Read failed: %v", err)
	}
	if !bytes.Equal(buf[:n], msg) {
		t.Fatalf("got %q, want %q", buf[:n], msg)
	}
}

func TestTunnelMultipleMessages(t *testing.T) {
	t1, t2 := createTunnelPair(t)
	defer t1.Close()
	defer t2.Close()

	messages := []string{"msg1", "msg2", "msg3", "msg4", "msg5"}

	for _, msg := range messages {
		if _, err := t1.Write([]byte(msg)); err != nil {
			t.Fatalf("Write failed: %v", err)
		}
	}

	// Small delay to let packets arrive
	time.Sleep(50 * time.Millisecond)

	for _, expected := range messages {
		buf := make([]byte, 1024)
		n, err := t2.Read(buf)
		if err != nil {
			t.Fatalf("Read failed: %v", err)
		}
		if string(buf[:n]) != expected {
			t.Fatalf("got %q, want %q", buf[:n], expected)
		}
	}
}

func TestTunnelLargeData(t *testing.T) {
	t1, t2 := createTunnelPair(t)
	defer t1.Close()
	defer t2.Close()

	// Send data larger than maxPacketSize to test chunking
	data := make([]byte, 4096)
	for i := range data {
		data[i] = byte(i % 256)
	}

	n, err := t1.Write(data)
	if err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	if n != len(data) {
		t.Fatalf("Write returned %d, want %d", n, len(data))
	}

	// Read all data (may come in multiple reads due to chunking)
	var received []byte
	buf := make([]byte, 2048)
	for len(received) < len(data) {
		n, err := t2.Read(buf)
		if err != nil {
			t.Fatalf("Read failed after %d bytes: %v", len(received), err)
		}
		received = append(received, buf[:n]...)
	}

	if !bytes.Equal(received, data) {
		t.Fatalf("data mismatch: got %d bytes, want %d bytes", len(received), len(data))
	}
}

func TestTunnelBidirectional(t *testing.T) {
	t1, t2 := createTunnelPair(t)
	defer t1.Close()
	defer t2.Close()

	msg1 := []byte("from tunnel 1")
	msg2 := []byte("from tunnel 2")

	// Send in both directions simultaneously
	errCh := make(chan error, 2)
	go func() {
		_, err := t1.Write(msg1)
		errCh <- err
	}()
	go func() {
		_, err := t2.Write(msg2)
		errCh <- err
	}()

	for i := 0; i < 2; i++ {
		if err := <-errCh; err != nil {
			t.Fatalf("Write failed: %v", err)
		}
	}

	// Read from both sides
	buf := make([]byte, 1024)

	n, err := t2.Read(buf)
	if err != nil {
		t.Fatalf("Read from t2 failed: %v", err)
	}
	if !bytes.Equal(buf[:n], msg1) {
		t.Fatalf("t2 got %q, want %q", buf[:n], msg1)
	}

	n, err = t1.Read(buf)
	if err != nil {
		t.Fatalf("Read from t1 failed: %v", err)
	}
	if !bytes.Equal(buf[:n], msg2) {
		t.Fatalf("t1 got %q, want %q", buf[:n], msg2)
	}
}

func TestTunnelCloseUnblocksRead(t *testing.T) {
	t1, t2 := createTunnelPair(t)
	defer t2.Close()

	done := make(chan struct{})
	go func() {
		buf := make([]byte, 1024)
		_, err := t1.Read(buf)
		if err == nil {
			t.Error("expected error from Read after Close")
		}
		close(done)
	}()

	time.Sleep(50 * time.Millisecond)
	t1.Close()

	select {
	case <-done:
		// success
	case <-time.After(2 * time.Second):
		t.Fatal("Read did not unblock after Close")
	}
}

// 一端 Close 必须让对端立刻知道：否则对端只能等 peerTimeout（60s，按 30s 读超时
// 轮询，实际 60–90s），这段时间里它发出去的工具请求全部石沉大海。
func TestTunnelCloseNotifiesPeer(t *testing.T) {
	t1, t2 := createTunnelPair(t)
	defer t2.Close()

	readErr := make(chan error, 1)
	go func() {
		buf := make([]byte, 1024)
		_, err := t2.Read(buf)
		readErr <- err
	}()

	time.Sleep(50 * time.Millisecond)
	t1.Close()

	select {
	case err := <-readErr:
		if err == nil {
			t.Fatal("对端关闭后 Read 应返回错误")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("对端 Close 后本端 2s 内没有感知（关闭通知没有生效，只能等 peerTimeout）")
	}
	if !t2.Closed() {
		t.Fatal("收到关闭通知后隧道应标记为已关闭")
	}
}

// 关闭通知与数据包同样只认对端地址：第三方往本端口打一个关闭包不能拆掉隧道。
func TestTunnelIgnoresCloseFromStranger(t *testing.T) {
	t1, t2 := createTunnelPair(t)
	defer t1.Close()
	defer t2.Close()

	stranger, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer stranger.Close()
	pkt := []byte{pktTypeClose, 0, 0, 0, 0}
	for i := 0; i < closeNotifyCopies; i++ {
		if _, err := stranger.WriteToUDP(pkt, t2.conn.LocalAddr().(*net.UDPAddr)); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(200 * time.Millisecond)
	if t2.Closed() {
		t.Fatal("非对端地址发来的关闭包不应拆掉隧道")
	}

	msg := []byte("still alive")
	if _, err := t1.Write(msg); err != nil {
		t.Fatalf("Write failed: %v", err)
	}
	buf := make([]byte, 64)
	n, err := t2.Read(buf)
	if err != nil || !bytes.Equal(buf[:n], msg) {
		t.Fatalf("隧道应仍可用: n=%d err=%v", n, err)
	}
}

// TestTunnelAdaptiveCompression 验证高熵加密数据自动跳过 DEFLATE、小包不消耗跳过窗口、
// 切回低熵可压缩数据后复探自动恢复压缩，且所有数据包保持 100% 线格式兼容。
func TestTunnelAdaptiveCompression(t *testing.T) {
	var tun UDPTunnel

	// 1. 连续发送 4 个高熵大包，应触发 64 包跳过窗口。
	highEntropy := make([]byte, 1024)
	if _, err := rand.Read(highEntropy); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < incompressibleStreakLimit; i++ {
		pkt := tun.buildDataPacket(uint32(i), highEntropy)
		if pkt[5] != rawFlag {
			t.Fatalf("高熵包 %d 应走 rawFlag，实际 %d", i, pkt[5])
		}
		got, err := decompressData(pkt[5:])
		if err != nil || !bytes.Equal(got, highEntropy) {
			t.Fatalf("高熵包 %d 解压不匹配: err=%v", i, err)
		}
	}
	if tun.rawSkipRemain != incompressibleSkipPackets {
		t.Fatalf("期望进入跳过窗口 %d，实际 %d", incompressibleSkipPackets, tun.rawSkipRemain)
	}

	// 2. 小包（< compressThreshold）直通且不消耗跳过窗口。
	small := []byte("mouse-move-tiny")
	pktSmall := tun.buildDataPacket(100, small)
	if pktSmall[5] != rawFlag || tun.rawSkipRemain != incompressibleSkipPackets {
		t.Fatalf("小包不应消耗 rawSkipRemain: remain=%d", tun.rawSkipRemain)
	}

	// 3. 跳过窗口内发低熵大包也应直通，直到跳过 64 个大包耗尽。
	lowEntropy := bytes.Repeat([]byte("A"), 1024)
	for i := 0; i < incompressibleSkipPackets; i++ {
		pkt := tun.buildDataPacket(uint32(200+i), lowEntropy)
		if pkt[5] != rawFlag {
			t.Fatalf("跳过窗口内第 %d 包应直通 rawFlag，实际 %d", i, pkt[5])
		}
	}
	if tun.rawSkipRemain != 0 {
		t.Fatalf("64 包后 rawSkipRemain 应归零，实际 %d", tun.rawSkipRemain)
	}

	// 4. 窗口耗尽后下一包抽样复探：若是高熵应立刻只探 1 包重新进入 64 包跳过；若是低熵应立刻恢复压缩。
	pktProbeHigh := tun.buildDataPacket(300, highEntropy)
	if pktProbeHigh[5] != rawFlag || tun.rawSkipRemain != incompressibleSkipPackets {
		t.Fatalf("高熵复探后应仅 1 包即重新进入 %d 跳过窗口，实际 remain=%d", incompressibleSkipPackets, tun.rawSkipRemain)
	}
	// 清空跳过计数模拟再过 64 包后遇到低熵流
	tun.rawSkipRemain = 0
	pktProbeLow := tun.buildDataPacket(301, lowEntropy)
	if pktProbeLow[5] != compressFlag {
		t.Fatalf("低熵复探应立即恢复 compressFlag，实际 %d", pktProbeLow[5])
	}
	if tun.incompressibleStreak != 0 || tun.rawSkipRemain != 0 {
		t.Fatalf("恢复可压缩后应清零 streak/skip，实际 streak=%d skip=%d", tun.incompressibleStreak, tun.rawSkipRemain)
	}
	got, err := decompressData(pktProbeLow[5:])
	if err != nil || !bytes.Equal(got, lowEntropy) {
		t.Fatalf("低熵包解压不匹配: err=%v", err)
	}
}
