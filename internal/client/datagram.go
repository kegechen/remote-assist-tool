package client

import (
	"context"
	"sync"
	"time"
)

// helpDatagramMux 把桌面流数据报的多个来源（relay QUIC 连接 + 可选的 P2P 直连隧道）合成一个
// mcp.DatagramReceiver 给 Bridge：两边各有读循环往同一个 channel 投递，谁先到收谁。
//
// share 侧优先从 P2P 发数据报（少一跳、延迟低），P2P 不可用或发送失败时回落 relay；因此
// help 侧也必须两路同时收。relay 那一路在本连接不支持数据报/断开时 ReceiveDatagram 会报错，
// 这里退避后重试——h.client 重连会换掉底层连接，不需要重建 mux；P2P 由 SetP2P 切换。
type helpDatagramMux struct {
	relay *Client
	out   chan []byte

	mu      sync.Mutex
	p2p     *P2PConn
	p2pStop chan struct{}

	started sync.Once
	ctx     context.Context
	cancel  context.CancelFunc
}

const helpDgramRetryBackoff = 200 * time.Millisecond

func newHelpDatagramMux(relay *Client) *helpDatagramMux {
	ctx, cancel := context.WithCancel(context.Background())
	return &helpDatagramMux{
		relay:  relay,
		out:    make(chan []byte, 128),
		ctx:    ctx,
		cancel: cancel,
	}
}

// ReceiveDatagram 实现 mcp.DatagramReceiver：从合并 channel 取一条数据报。
func (m *helpDatagramMux) ReceiveDatagram(ctx context.Context) ([]byte, error) {
	m.started.Do(func() { go m.relayLoop() })
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-m.ctx.Done():
		return nil, context.Canceled
	case b := <-m.out:
		return b, nil
	}
}

// Close 结束所有读循环（会话销毁时调用）。
func (m *helpDatagramMux) Close() { m.cancel() }

// push 把一条数据报投给上层。消费端跟不上时丢最旧一条保最新（数据报语义，上层有 FEC /
// 关键帧自愈），绝不阻塞读循环。
func (m *helpDatagramMux) push(b []byte) {
	select {
	case m.out <- b:
	default:
		select {
		case <-m.out:
		default:
		}
		select {
		case m.out <- b:
		default:
		}
	}
}

func (m *helpDatagramMux) relayLoop() {
	for {
		if m.ctx.Err() != nil {
			return
		}
		b, err := m.relay.ReceiveDatagram(m.ctx)
		if err != nil {
			// 连接关闭 / 重连换连接 / 本连接不是 QUIC：退避后重试（下一次调用会读当前连接）。
			select {
			case <-m.ctx.Done():
				return
			case <-time.After(helpDgramRetryBackoff):
			}
			continue
		}
		m.push(b)
	}
}

// SetP2P 设置（或清空，传 nil）当前 P2P 工具隧道作为数据报来源。重复设置同一条忽略；
// 换新隧道时旧读循环经 p2pStop 退出。
func (m *helpDatagramMux) SetP2P(pc *P2PConn) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.p2p == pc {
		return
	}
	if m.p2pStop != nil {
		close(m.p2pStop)
		m.p2pStop = nil
	}
	m.p2p = pc
	if pc == nil {
		return
	}
	stop := make(chan struct{})
	m.p2pStop = stop
	go m.p2pLoop(pc, stop)
}

func (m *helpDatagramMux) p2pLoop(pc *P2PConn, stop <-chan struct{}) {
	ctx, cancel := context.WithCancel(m.ctx)
	defer cancel()
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	for {
		b, err := pc.ReceiveDatagram(ctx)
		if err != nil {
			return // 隧道关闭/被切换：relayLoop 兜底，新隧道到来时 SetP2P 会再起
		}
		// 与 SetP2P 串行：detach 关闭 stop 之后，已读出但尚未投递的旧隧道数据报必须丢弃，
		// 不能在 SetP2P(nil) 返回后还从 mux 里冒出来（receive 与 push 之间存在竞态窗口）。
		m.mu.Lock()
		select {
		case <-stop:
			m.mu.Unlock()
			return
		default:
			m.push(b)
			m.mu.Unlock()
		}
	}
}
