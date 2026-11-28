package relay

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/remote-assist/tool/internal/proto"
)

// 中转转发路径的基准：经 handleTunnelData / forwardToPeer 把一帧转给对端，含查找对端、
// 编码与写出（写进丢弃型连接）以及开启时的流量计数。counting=off 与 counting=on 用同一
// 套建会话流程，只差开没开计数。

// benchDiscardConn 丢弃一切写入的连接：基准只量 relay 自己的开销，不量对端收发。
type benchDiscardConn struct{}

func (benchDiscardConn) Read([]byte) (int, error)    { return 0, nil }
func (benchDiscardConn) Write(p []byte) (int, error) { return len(p), nil }
func (benchDiscardConn) Close() error                { return nil }
func (benchDiscardConn) RemoteAddr() string          { return "192.0.2.10:40000" }

// enableBenchCounting 开启流量计数（建会话之前调用）。
func enableBenchCounting(b *testing.B, srv *Server) {
	b.Helper()
	srv.EnableTrafficCounters()
}

// benchForwardPair 建一对已加入的 share/help，返回 Server 与 share 端连接。
func benchForwardPair(b *testing.B, counting bool) (*Server, *ClientConn) {
	b.Helper()
	srv, err := NewServer(&Config{CodeTTL: ttl, CodeLength: 10})
	if err != nil {
		b.Fatal(err)
	}
	if counting {
		enableBenchCounting(b, srv)
	}
	share := &ClientConn{ID: "bench-share", Type: connStateShare, Conn: benchDiscardConn{}}
	help := &ClientConn{ID: "bench-help", Type: connStateHelp, Conn: benchDiscardConn{}}
	if _, err := srv.sessions.CreateSession("BENCHCODE1", share, ttl, "", "192.0.2.10", 100, 1000); err != nil {
		b.Fatal(err)
	}
	if _, err := srv.sessions.JoinSession("BENCHCODE1", help); err != nil {
		b.Fatal(err)
	}
	return srv, share
}

// benchPayload 载荷恰为 n 字节的 JSON 字符串。
func benchPayload(n int) json.RawMessage {
	return json.RawMessage(`"` + strings.Repeat("x", n-2) + `"`)
}

func benchCountingModes(b *testing.B, run func(b *testing.B, counting bool)) {
	b.Run("counting=off", func(b *testing.B) { run(b, false) })
	b.Run("counting=on", func(b *testing.B) { run(b, true) })
}

// BenchmarkForwardTunnelData share 发出的 tunnel_data 经 relay 转给 help。
func BenchmarkForwardTunnelData(b *testing.B) {
	for _, size := range []int{64, 16 << 10} {
		size := size
		name := "size=64"
		if size != 64 {
			name = "size=16KiB"
		}
		b.Run(name, func(b *testing.B) {
			benchCountingModes(b, func(b *testing.B, counting bool) {
				srv, share := benchForwardPair(b, counting)
				payload := benchPayload(size)
				b.SetBytes(int64(size))
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					srv.handleTunnelData(share, payload)
				}
			})
		})
	}
}

// BenchmarkForwardToolFrame share 发出的工具通道帧经 relay 转给 help。
func BenchmarkForwardToolFrame(b *testing.B) {
	benchCountingModes(b, func(b *testing.B, counting bool) {
		srv, share := benchForwardPair(b, counting)
		msg, _ := proto.NewMessage(proto.MsgToolStream, nil)
		msg.Payload = benchPayload(512)
		b.SetBytes(int64(len(msg.Payload)))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			srv.forwardToPeer(share, msg)
		}
	})
}
