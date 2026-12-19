package p2p

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"
)

func recvDgram(t *testing.T, tun *UDPTunnel, wait time.Duration) ([]byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	return tun.ReceiveDatagram(ctx)
}

// 数据报点对点往返：标准分片尺寸（1028B）与极小载荷都可送达；与可靠 Write/Read 互不干扰。
func TestTunnelDatagramRoundtripAndInterleave(t *testing.T) {
	t1, t2 := createTunnelPair(t)
	defer t1.Close()
	defer t2.Close()

	big := bytes.Repeat([]byte{0xAB}, 1028)
	if err := t1.SendDatagram(big); err != nil {
		t.Fatalf("SendDatagram: %v", err)
	}
	got, err := recvDgram(t, t2, 2*time.Second)
	if err != nil {
		t.Fatalf("ReceiveDatagram: %v", err)
	}
	if !bytes.Equal(got, big) {
		t.Fatalf("收到 %d 字节，内容不符", len(got))
	}

	// 极小数据报（整包仅 3 字节，小于旧的 n<5 阈值）也必须送达。
	small := []byte{1, 2}
	if err := t1.SendDatagram(small); err != nil {
		t.Fatal(err)
	}
	if got, err := recvDgram(t, t2, 2*time.Second); err != nil || !bytes.Equal(got, small) {
		t.Fatalf("小数据报: got=%v err=%v", got, err)
	}

	// 可靠流与数据报交错：可靠消息照常按序送达、不被数据报污染。
	if _, err := t1.Write([]byte("reliable-payload")); err != nil {
		t.Fatal(err)
	}
	if err := t1.SendDatagram([]byte("dgram-amid")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, err := t2.Read(buf)
	if err != nil || string(buf[:n]) != "reliable-payload" {
		t.Fatalf("可靠读: %q err=%v", buf[:n], err)
	}
	if got, err := recvDgram(t, t2, 2*time.Second); err != nil || string(got) != "dgram-amid" {
		t.Fatalf("交错数据报: %q err=%v", got, err)
	}
}

func TestTunnelDatagramLimitsAndClosed(t *testing.T) {
	t1, t2 := createTunnelPair(t)
	defer t1.Close()
	defer t2.Close()

	if err := t1.SendDatagram(nil); err == nil {
		t.Fatal("空数据报应报错")
	}
	if err := t1.SendDatagram(make([]byte, maxPacketSize)); err == nil {
		t.Fatal("超过单包上限应报错")
	}
	// 消费端不读时发送不阻塞（投递端丢旧不丢新，不能卡住 recvLoop 的 ACK 处理）。
	for i := 0; i < 400; i++ {
		if err := t1.SendDatagram([]byte{byte(i), byte(i >> 8)}); err != nil {
			t.Fatalf("第 %d 条: %v", i, err)
		}
	}
	// 至少还能读到数据且是最新一批之一（丢了也不阻塞）。
	got, err := recvDgram(t, t2, 2*time.Second)
	if err != nil || len(got) != 2 {
		t.Fatalf("大量数据报后仍应可读: len=%d err=%v", len(got), err)
	}

	t1.Close()
	if err := t1.SendDatagram([]byte("x")); !errors.Is(err, io.EOF) {
		t.Fatalf("关闭后 SendDatagram 应返回 EOF，得到 %v", err)
	}

	// 关闭后的 ReceiveDatagram 会报错（用新的一对静默隧道测，不受上面积压数据报影响）。
	c1, c2 := createTunnelPair(t)
	defer c1.Close()
	defer c2.Close()
	c2.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := c1.ReceiveDatagram(ctx); err == nil {
		t.Fatal("隧道关闭后 ReceiveDatagram 应报错")
	}
}
