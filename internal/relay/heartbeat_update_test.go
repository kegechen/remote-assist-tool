package relay

import (
	"bufio"
	"net"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/proto"
)

type pipeRelayConn struct{ net.Conn }

func (p pipeRelayConn) RemoteAddr() string { return p.Conn.RemoteAddr().String() }

// TestHeartbeatPushesUpdateInfoOnlyOnChange 验证 relay 仅在升级公告发生变化时随心跳附带
// UpdateInfo：未变化时不重复下发，热更新后下一次心跳立即下发，再下一次恢复精简心跳。
func TestHeartbeatPushesUpdateInfoOnlyOnChange(t *testing.T) {
	sha1 := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	sha2 := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	srv, err := NewServer(&Config{
		ListenAddr: "127.0.0.1:0",
		CodeTTL:    time.Minute,
		Update: proto.UpdateInfo{
			LatestVersion: "v1.6.0",
			DownloadURL:   "https://mirror.example/v1.6.0/remote-assist-cli-{os}-{arch}{ext}",
		},
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	client := &ClientConn{
		ID:      "share-1",
		Type:    connStateShare,
		Version: "v1.5.0",
		Conn:    pipeRelayConn{c1},
	}
	client.lastUpdateFingerprint = updateInfoFingerprint(srv.updateInfoFor(client.Version))

	reader := bufio.NewReader(c2)
	sendAndReadHB := func() proto.Heartbeat {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			srv.sendHeartbeat(client)
		}()
		_ = c2.SetReadDeadline(time.Now().Add(3 * time.Second))
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read heartbeat line: %v", err)
		}
		<-done
		msg, err := proto.ParseMessage(line)
		if err != nil {
			t.Fatalf("parse message: %v", err)
		}
		if msg.Type != proto.MsgHeartbeat {
			t.Fatalf("got msg type %s, want %s", msg.Type, proto.MsgHeartbeat)
		}
		var hb proto.Heartbeat
		if err := proto.DecodePayload(msg, &hb); err != nil {
			t.Fatalf("decode heartbeat: %v", err)
		}
		return hb
	}

	// 1. 公告未变化：心跳不带 update_info。
	if hb := sendAndReadHB(); hb.UpdateInfo != nil {
		t.Fatalf("unchanged heartbeat should omit update_info, got %+v", hb.UpdateInfo)
	}

	// 2. relay 更新公告（升级到 v1.8.1 并开启 auto_update）：下一次心跳带新公告。
	srv.updateInfoValue.Store(proto.UpdateInfo{
		LatestVersion: "v1.8.1",
		DownloadURL:   "https://mirror.example/v1.8.1/remote-assist-cli-{os}-{arch}{ext}",
		AutoUpdate:    true,
		SHA256ByPlatform: map[string]string{
			"windows/amd64": sha1,
			"linux/amd64":   sha2,
		},
	})
	hb := sendAndReadHB()
	if hb.UpdateInfo == nil {
		t.Fatalf("changed heartbeat should carry update_info")
	}
	if hb.UpdateInfo.LatestVersion != "v1.8.1" || !hb.UpdateInfo.AutoUpdate || hb.UpdateInfo.SHA256ByPlatform["windows/amd64"] != sha1 {
		t.Fatalf("unexpected heartbeat update_info: %+v", hb.UpdateInfo)
	}

	// 3. 紧接着再发一次心跳：公告没再变，不再重复带。
	if hb := sendAndReadHB(); hb.UpdateInfo != nil {
		t.Fatalf("repeat heartbeat should omit update_info, got %+v", hb.UpdateInfo)
	}
}
