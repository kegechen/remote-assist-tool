package client

import (
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/p2p"
	"github.com/remote-assist/tool/internal/proto"
)

// share 经心跳与注册向 relay 上报 P2P 直连隧道是否存活，relay 据此维护带到期时间的 P2P
// 租约，供会话快照显示连接方式。heartbeatStatusFunc 为 nil 的客户端（协助端、其他入口）
// 心跳与注册都不带该字段，线上行为与旧版一致。

// 没有隧道 / 隧道存活 / 隧道已关闭三种状态。
func TestHasLiveP2PTunnel(t *testing.T) {
	s := &ShareMode{client: NewClient(&Config{P2PMode: "disabled"})}
	if s.hasLiveP2PTunnel() {
		t.Fatal("没有隧道时应为 false")
	}

	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	tunnel := p2p.NewUDPTunnel(conn, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 9})
	defer tunnel.Close()
	s.p2pMu.Lock()
	s.p2pTunnel = tunnel
	s.p2pMu.Unlock()
	if !s.hasLiveP2PTunnel() {
		t.Fatal("有存活隧道时应为 true")
	}

	tunnel.Close()
	if s.hasLiveP2PTunnel() {
		t.Fatal("隧道已关闭时应为 false")
	}
}

// 心跳载荷：未设置（nil）时不含 p2p_alive；设置后恒含字段——false 也必须显式发出，
// relay 靠「字段存在」区分「明确断开」与「无上报能力（旧客户端）」。
func TestSendHeartbeatP2PAliveField(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   func() bool
		wantFrag string
	}{
		{"未设置（nil）", nil, ""},
		{"返回 false", func() bool { return false }, `"p2p_alive":false`},
		{"返回 true", func() bool { return true }, `"p2p_alive":true`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var payloads []string
			r := startScriptRelay(t, func(m *proto.Message) *proto.Message {
				if m.Type == proto.MsgHeartbeat {
					mu.Lock()
					payloads = append(payloads, string(m.Payload))
					mu.Unlock()
				}
				return nil
			})
			c := NewClient(&Config{ServerAddr: r.addr})
			defer c.Close()
			c.heartbeatStatusFunc = tc.status
			if err := c.Connect(); err != nil {
				t.Fatal(err)
			}
			if err := c.SendHeartbeat(); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(2 * time.Second)
			for {
				mu.Lock()
				n := len(payloads)
				mu.Unlock()
				if n > 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("没有等到 relay 收到的心跳")
				}
				time.Sleep(5 * time.Millisecond)
			}
			mu.Lock()
			payload := payloads[len(payloads)-1]
			mu.Unlock()
			if !strings.Contains(payload, `"timestamp"`) {
				t.Fatalf("心跳载荷缺 timestamp: %s", payload)
			}
			if tc.wantFrag == "" {
				if strings.Contains(payload, "p2p_alive") {
					t.Fatalf("未设置状态时不应含 p2p_alive: %s", payload)
				}
			} else if !strings.Contains(payload, tc.wantFrag) {
				t.Fatalf("应含 %s: %s", tc.wantFrag, payload)
			}
		})
	}
}

// 注册请求带上当前隧道存活状态：存活为 true、已断为显式 false（不得省略字段）。
func TestShareRegisterCarriesP2PAlive(t *testing.T) {
	for _, tc := range []struct {
		name     string
		live     bool
		wantFrag string
	}{
		{"隧道存活", true, `"p2p_alive":true`},
		{"隧道已断", false, `"p2p_alive":false`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var payloads []string
			r := startScriptRelay(t, func(m *proto.Message) *proto.Message {
				switch m.Type {
				case proto.MsgRegisterRequest:
					mu.Lock()
					payloads = append(payloads, string(m.Payload))
					mu.Unlock()
					return newMsg(proto.MsgRegisterResponse, &proto.RegisterResponse{Code: "REGALIVE01", CodeSticky: true})
				case proto.MsgHeartbeat:
					return newMsg(proto.MsgHeartbeat, &proto.Heartbeat{Timestamp: time.Now().Unix()})
				}
				return nil
			})
			s, _, _ := plainShare(t, r.addr)
			// 注册读的是真实隧道状态：存活用例装一条活隧道，已断用例不装。
			if tc.live {
				conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
				if err != nil {
					t.Fatal(err)
				}
				tunnel := p2p.NewUDPTunnel(conn, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 9})
				s.p2pMu.Lock()
				s.p2pTunnel = tunnel
				s.p2pMu.Unlock()
				t.Cleanup(func() { tunnel.Close() })
			}
			if err := s.client.Connect(); err != nil {
				t.Fatal(err)
			}
			if err := within5s(t, "register", s.register); err != nil {
				t.Fatalf("注册应成功: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(payloads) != 1 {
				t.Fatalf("应收到 1 条注册请求，得到 %d", len(payloads))
			}
			if !strings.Contains(payloads[0], tc.wantFrag) {
				t.Fatalf("应含 %s: %s", tc.wantFrag, payloads[0])
			}
		})
	}
}
