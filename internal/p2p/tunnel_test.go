package p2p

import (
	"bytes"
	"compress/flate"
	"context"
	"crypto/rand"
	"encoding/binary"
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

// TestTunnelRecvBufFullDoesNotAckDroppedPacket 验证乱序缓冲（recvBuf）满时，
// 被丢弃的超前数据包绝不会收到 ACK：发送端保留该包继续重传，待缺失包补齐后整条流恢复，不会永久死锁。
func TestTunnelRecvBufFullDoesNotAckDroppedPacket(t *testing.T) {
	peerConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer peerConn.Close()
	recvConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	tun := NewUDPTunnel(recvConn, peerConn.LocalAddr().(*net.UDPAddr))
	defer tun.Close()

	// 预先把 recvBuf 填满（seq = 1..maxRecvBuf），保留 seq = 0 缺失。
	tun.recvMu.Lock()
	for seq := uint32(1); seq <= maxRecvBuf; seq++ {
		tun.recvBuf[seq] = []byte{'x'}
	}
	tun.recvMu.Unlock()

	// 发送超出乱序缓冲容量的包 seq = maxRecvBuf + 1：应被丢弃且不发 ACK。
	overflowSeq := uint32(maxRecvBuf + 1)
	mkData := func(seq uint32, b byte) []byte {
		p := make([]byte, 7)
		p[0] = pktTypeData
		binary.BigEndian.PutUint32(p[1:5], seq)
		p[5] = rawFlag
		p[6] = b
		return p
	}
	if _, err := peerConn.WriteToUDP(mkData(overflowSeq, 'Z'), recvConn.LocalAddr().(*net.UDPAddr)); err != nil {
		t.Fatal(err)
	}

	ackBuf := make([]byte, 32)
	_ = peerConn.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	for {
		n, _, rerr := peerConn.ReadFromUDP(ackBuf)
		if rerr != nil {
			break
		}
		if n >= 5 && ackBuf[0] == pktTypeAck && binary.BigEndian.Uint32(ackBuf[1:5]) == overflowSeq {
			t.Fatalf("recvBuf 已满丢弃 seq=%d 后不应回 ACK（否则发送端不再重传导致死锁）", overflowSeq)
		}
	}

	// 异步持续读出 recvCh，避免交付 1025 个包时阻塞 recvLoop。
	gotCh := make(chan int, 1)
	go func() {
		buf := make([]byte, 4096)
		total := 0
		for total < maxRecvBuf+2 {
			n, rerr := tun.Read(buf)
			if rerr != nil {
				break
			}
			total += n
		}
		gotCh <- total
	}()

	// 补发缺失的 seq = 0，随后重发 overflowSeq：两条都应被接收并交付。
	if _, err := peerConn.WriteToUDP(mkData(0, 'A'), recvConn.LocalAddr().(*net.UDPAddr)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	if _, err := peerConn.WriteToUDP(mkData(overflowSeq, 'Z'), recvConn.LocalAddr().(*net.UDPAddr)); err != nil {
		t.Fatal(err)
	}

	select {
	case total := <-gotCh:
		if total != maxRecvBuf+2 {
			t.Fatalf("期望交付 %d 字节，实际 %d", maxRecvBuf+2, total)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("补齐缺失包并重发后流未恢复（发生死锁）")
	}
}

// TestTunnelSendSpanBlocksBeforeOverflow 验证发送端在 seq=0 迟迟未 ACK、后续包均已 ACK 的场景下，
// 窗口跨度（seq - sendBase）达到 maxSendSpan 时必须阻塞等待，防止撑爆旧版对端的 maxRecvBuf。
func TestTunnelSendSpanBlocksBeforeOverflow(t *testing.T) {
	peerConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer peerConn.Close()
	sendConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	tun := NewUDPTunnel(sendConn, peerConn.LocalAddr().(*net.UDPAddr))
	defer tun.Close()

	// 对端模拟：故意丢弃 seq=0（不回 ACK），对 seq>=1 全部立刻回 ACK。
	ackZero := make(chan struct{})
	stopPeer := make(chan struct{})
	go func() {
		buf := make([]byte, 2048)
		sendAck := func(seq uint32) {
			var p [5]byte
			p[0] = pktTypeAck
			binary.BigEndian.PutUint32(p[1:5], seq)
			_, _ = peerConn.WriteToUDP(p[:], sendConn.LocalAddr().(*net.UDPAddr))
		}
		for {
			select {
			case <-stopPeer:
				return
			case <-ackZero:
				sendAck(0)
				ackZero = nil
			default:
			}
			_ = peerConn.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
			n, _, rerr := peerConn.ReadFromUDP(buf)
			if rerr != nil || n < 5 || buf[0] != pktTypeData {
				continue
			}
			seq := binary.BigEndian.Uint32(buf[1:5])
			if seq > 0 {
				sendAck(seq)
			}
		}
	}()
	defer close(stopPeer)

	// 发送超过 maxSendSpan 个包的数据（每包 1394 字节）。
	payload := make([]byte, (maxSendSpan+10)*(maxPacketSize-6))
	done := make(chan error, 1)
	go func() {
		_, werr := tun.Write(payload)
		done <- werr
	}()

	// seq=0 未被 ACK 前，Write 必须卡在窗口跨度上限，不得提前写完。
	select {
	case werr := <-done:
		t.Fatalf("seq=0 未 ACK 时 Write 不应越过 maxSendSpan 完成: err=%v", werr)
	case <-time.After(200 * time.Millisecond):
	}

	tun.sendWinMu.Lock()
	span := uint32(tun.sendNext - tun.sendBase)
	tun.sendWinMu.Unlock()
	if span > maxSendSpan {
		t.Fatalf("发送窗口跨度 %d 超过上限 %d", span, maxSendSpan)
	}

	// 放行 seq=0 的 ACK 后，Write 应迅速完成。
	close(ackZero)
	select {
	case werr := <-done:
		if werr != nil {
			t.Fatalf("放行 seq=0 后 Write 失败: %v", werr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("放行 seq=0 的 ACK 后 Write 未恢复")
	}
}

// TestDecompressRejectsBomb 回归：高压缩比 DEFLATE 炸弹必须被上限拦截，防止单包解压 OOM。
func TestDecompressRejectsBomb(t *testing.T) {
	var raw bytes.Buffer
	w, err := flate.NewWriter(&raw, flate.BestCompression)
	if err != nil {
		t.Fatal(err)
	}
	// 写入 256 KiB 全零：压缩后仅数百字节，远超单包明文上限 maxPacketSize-6 (1394B)。
	if _, err := w.Write(make([]byte, 256*1024)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	pkt := append([]byte{compressFlag}, raw.Bytes()...)
	if len(pkt) >= maxPacketSize {
		t.Fatalf("预期高压缩包远小于 MTU，实际 %d", len(pkt))
	}
	if out, err := decompressData(pkt); err == nil {
		t.Fatalf("应拒绝超过单包明文上限的压缩炸弹，却解压出 %d 字节", len(out))
	}
}

// TestTunnelReadDoesNotTruncateOversizedBuffer 回归：Read 遇到大于 64KiB 的单块数据时不得截断。
func TestTunnelReadDoesNotTruncateOversizedBuffer(t *testing.T) {
	t1, t2 := createTunnelPair(t)
	defer t1.Close()
	defer t2.Close()

	big := bytes.Repeat([]byte("Z"), 80*1024)
	t2.enqueueReadyForTest(big)
	got := make([]byte, 0, len(big))
	buf := make([]byte, 4096)
	for len(got) < len(big) {
		n, err := t2.Read(buf)
		if err != nil {
			t.Fatalf("Read failed at %d: %v", len(got), err)
		}
		got = append(got, buf[:n]...)
	}
	if !bytes.Equal(got, big) {
		t.Fatalf("Read 截断或损坏数据: got=%d want=%d", len(got), len(big))
	}
}

// TestTunnelSlowReaderDoesNotBlockDatagrams 回归：可靠流接收队列满载（无人调用 Read）时，
// recvLoop 不得阻塞，不可靠数据报与 Stats() 必须持续可用，避免全双工死锁。
func TestTunnelSlowReaderDoesNotBlockDatagrams(t *testing.T) {
	t1, t2 := createTunnelPair(t)
	defer t1.Close()
	defer t2.Close()

	// 先把 t2 的 readyBuf 填满到 recvChanSize。
	t2.recvMu.Lock()
	for t2.readyCount < recvChanSize {
		t2.pushReadyLocked([]byte("fill"))
	}
	t2.recvMu.Unlock()

	// 异步向 t1 写有序可靠数据（触发 t2 满载拒收），紧接着发数据报。
	go func() { _, _ = t1.Write([]byte("backpressured-data")) }()
	time.Sleep(30 * time.Millisecond)

	wantDG := []byte("dgram-under-backpressure")
	if err := t1.SendDatagram(wantDG); err != nil {
		t.Fatalf("SendDatagram failed: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	gotDG, err := t2.ReceiveDatagram(ctx)
	if err != nil {
		t.Fatalf("满载时 recvLoop 不得阻塞数据报接收: %v", err)
	}
	if !bytes.Equal(gotDG, wantDG) {
		t.Fatalf("收到数据报不符: got=%q want=%q", gotDG, wantDG)
	}
}
