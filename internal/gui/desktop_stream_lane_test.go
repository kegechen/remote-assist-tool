package gui

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// twoLaneClient 模拟多 lane 会话：两帧交替从两个 goroutine（P2P 读循环与 relay
// 读循环）同时交出，且故意让后一帧先到。
type twoLaneClient struct {
	frames [][]byte
}

func (c *twoLaneClient) CallTool(_ context.Context, _ string, _ map[string]any) (json.RawMessage, error) {
	return nil, nil
}

func (c *twoLaneClient) CallToolStream(ctx context.Context, _ string, _ map[string]any, onChunk func(string, []byte)) (json.RawMessage, error) {
	var wg sync.WaitGroup
	// 偶数位帧走「relay 读循环」，奇数位帧走「P2P 读循环」，同时开跑。
	for lane := 0; lane < 2; lane++ {
		wg.Add(1)
		go func(lane int) {
			defer wg.Done()
			for i := lane; i < len(c.frames); i += 2 {
				onChunk("desktop", c.frames[i])
			}
		}(lane)
	}
	wg.Wait()
	return json.RawMessage(`{"frames":0}`), nil
}

// TestDesktopStreamReordersTwoLanes 双路并发交帧时，写给浏览器的顺序必须按帧头
// Seq 还原——H.264 的 P 帧乱序就是花屏，JPEG 的 delta 帧乱序就是叠错位置。
func TestDesktopStreamReordersTwoLanes(t *testing.T) {
	var frames [][]byte
	for i := 0; i < 12; i++ {
		pkt := make([]byte, 36+1)
		copy(pkt, []byte("RATF"))
		pkt[4] = 1
		binary.BigEndian.PutUint64(pkt[8:16], uint64(i))
		pkt[36] = byte(i)
		frames = append(frames, pkt)
	}
	c := &twoLaneClient{frames: frames}

	s := NewServer("tok", "")
	req := httptest.NewRequest(http.MethodPost, "/api/desktop/stream", bytes.NewBufferString(`{}`))
	req.Header.Set("X-Auth-Token", "tok")
	rec := httptest.NewRecorder()
	s.serveDesktopStream(rec, req, c)

	raw, _ := io.ReadAll(rec.Result().Body)
	var got []byte
	for len(raw) >= 4 {
		n := int(binary.BigEndian.Uint32(raw[:4]))
		raw = raw[4:]
		if n > len(raw) {
			t.Fatalf("帧长度 %d 超出剩余 %d 字节", n, len(raw))
		}
		pkt := raw[:n]
		raw = raw[n:]
		seq, _ := frameSeqOf(pkt)
		got = append(got, byte(seq))
	}
	if len(got) != len(frames) {
		t.Fatalf("收到 %d 帧，发出 %d 帧", len(got), len(frames))
	}
	for i := 1; i < len(got); i++ {
		if got[i] != got[i-1]+1 {
			t.Fatalf("写出顺序不是发送顺序: %v", got)
		}
	}
}

// TestDesktopStreamFallsBackToArrivalOrder 只剩一路送帧时，帧会一直带着缺口到达；
// 重排必须自行收手，按到达顺序交付，否则每帧都要多等一个时限。
func TestDesktopStreamFallsBackToArrivalOrder(t *testing.T) {
	old := reorderDelay
	reorderDelay = 1 // 让超时在本测试里立刻发生
	defer func() { reorderDelay = old }()

	var frames [][]byte
	for i := 0; i < 12; i += 2 {
		pkt := make([]byte, 37)
		copy(pkt, []byte("RATF"))
		pkt[4] = 1
		binary.BigEndian.PutUint64(pkt[8:16], uint64(i))
		frames = append(frames, pkt)
	}
	c := &twoLaneClient{frames: frames}

	s := NewServer("tok", "")
	req := httptest.NewRequest(http.MethodPost, "/api/desktop/stream", bytes.NewBufferString(`{}`))
	req.Header.Set("X-Auth-Token", "tok")
	rec := httptest.NewRecorder()
	s.serveDesktopStream(rec, req, c)

	raw, _ := io.ReadAll(rec.Result().Body)
	var got []uint64
	for len(raw) >= 4 {
		n := int(binary.BigEndian.Uint32(raw[:4]))
		raw = raw[4:]
		if n > len(raw) {
			t.Fatalf("帧长度 %d 超出剩余 %d 字节", n, len(raw))
		}
		seq, _ := frameSeqOf(raw[:n])
		got = append(got, seq)
		raw = raw[n:]
	}
	// 收尾的 flush 必须把缓冲里剩下的帧全放出去，一帧都不能留在缓冲里丢掉。
	if len(got) != len(frames) {
		t.Fatalf("收到 %d 帧、发出 %d 帧", len(got), len(frames))
	}
	for i := 1; i < len(got); i++ {
		if got[i] <= got[i-1] {
			t.Fatalf("单路到达即发送顺序，交付顺序不应倒退: %v", got)
		}
	}
}
