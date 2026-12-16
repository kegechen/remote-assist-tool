package tools

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"io"
	"sync"
	"testing"
	"time"
)

// TestFrameCacheCloseDeletesFromGlobalMap 验证短生命周期桌面流退出调用 close() 后，
// 会从全局 frameCaches 注销，不会无限累积泄漏指针。
func TestFrameCacheCloseDeletesFromGlobalMap(t *testing.T) {
	fc := newFrameCache()
	if _, ok := frameCaches.Load(fc); !ok {
		t.Fatal("newFrameCache 应已登记到全局 frameCaches")
	}
	fc.close()
	if _, ok := frameCaches.Load(fc); ok {
		t.Fatal("close() 后应从全局 frameCaches 注销")
	}
	// 重复 close 与全局空闲回收并发安全
	fc.close()
	releaseAllFrameCaches()
}

// blockingWriteCloser 模拟已写满的 ffmpeg stdin 管道：Write 一直阻塞直到 Close 被调用。
type blockingWriteCloser struct {
	enterOnce sync.Once
	entered   chan struct{}
	once      sync.Once
	closed    chan struct{}
}

func newBlockingWriteCloser() *blockingWriteCloser {
	return &blockingWriteCloser{
		entered: make(chan struct{}),
		closed:  make(chan struct{}),
	}
}

func (b *blockingWriteCloser) Write(p []byte) (int, error) {
	b.enterOnce.Do(func() { close(b.entered) })
	<-b.closed
	return 0, io.ErrClosedPipe
}

func (b *blockingWriteCloser) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

// TestFFmpegEncoderInterruptUnblocksWrite 验证当 Encode 阻塞在 writeRGBA 时，
// 并发调用 Interrupt/Close 不会和 e.mu 死锁，且能立刻唤醒退出。
func TestFFmpegEncoderInterruptUnblocksWrite(t *testing.T) {
	bw := newBlockingWriteCloser()
	enc := &ffmpegVideoEncoder{
		family:  "h264",
		name:    "libx264",
		w:       16,
		h:       16,
		stdin:   bw,
		frameCh: make(chan []byte, 16),
		errCh:   make(chan error, 1),
		closeCh: make(chan struct{}),
	}

	done := make(chan error, 1)
	go func() {
		_, _, err := enc.Encode(image.NewRGBA(image.Rect(0, 0, 16, 16)), false)
		done <- err
	}()

	// 精确等待 Encode 进入 Write 阻塞后再触发 Close，避免脆弱 sleep 竞态。
	select {
	case <-bw.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("Encode 未进入 Write")
	}

	closedDone := make(chan struct{})
	go func() {
		enc.Close()
		close(closedDone)
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("被 Interrupt 打断的 Encode 应返回错误")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Encode 未被 Close/Interrupt 唤醒（发生死锁）")
	}
	select {
	case <-closedDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Close() 阻塞未返回")
	}
}

// TestReadMP4BoxesCloseUnblocksFullFrameCh 验证 readMP4Boxes 在 frameCh 写满时
// 绝不静默丢旧帧，且在 closeCh 关闭后能立即退出而不泄漏 goroutine。
func TestReadMP4BoxesCloseUnblocksFullFrameCh(t *testing.T) {
	// 构造 20 个合法 Annex-B mdat box（超过容量 16），验证前 16 帧全部保留且第 17 帧阻塞后可由 closeCh 退出。
	var stream bytes.Buffer
	for i := 0; i < 20; i++ {
		nal := []byte{0x00, 0x00, 0x00, 0x01, 0x65, byte(i)}
		var hdr [8]byte
		binary.BigEndian.PutUint32(hdr[0:4], uint32(8+len(nal)))
		copy(hdr[4:8], "mdat")
		stream.Write(hdr[:])
		stream.Write(nal)
	}

	enc := &ffmpegVideoEncoder{family: "h264", name: "libx264"}
	frameCh := make(chan []byte, 16)
	errCh := make(chan error, 1)
	closeCh := make(chan struct{})
	exited := make(chan struct{})
	go func() {
		enc.readMP4Boxes(&stream, frameCh, errCh, closeCh)
		close(exited)
	}()

	// 等待填满 16 帧
	deadline := time.Now().Add(2 * time.Second)
	for len(frameCh) < 16 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if len(frameCh) != 16 {
		t.Fatalf("期望 frameCh 保留 16 帧，实际 %d", len(frameCh))
	}
	// 首帧（索引 0，模拟首帧 IDR）必须仍在队首，未被顶掉
	first := <-frameCh
	if len(first) < 6 || first[5] != 0 {
		t.Fatalf("首帧被顶掉，队首为 %v", first)
	}
	// 再把空位补满后关闭 closeCh，读协程应立刻退出
	close(closeCh)
	select {
	case <-exited:
	case <-time.After(2 * time.Second):
		t.Fatal("closeCh 关闭后 readMP4Boxes 未退出")
	}
	// 确认无未消费错误导致阻塞
	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatalf("意外错误: %v", err)
		}
	default:
	}
}
