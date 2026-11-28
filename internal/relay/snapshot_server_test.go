package relay

import (
	"bufio"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/proto"
)

// 会话快照的 Server 层用例：注册、加入、地址通告走 handleMessage，与线上收到的帧一致。

type snapServerPair struct {
	srv         *Server
	share, help *ClientConn
	shareConn   *reuseProtocolConn
	helpConn    *reuseProtocolConn
	code        string
}

func newSnapServerPair(t *testing.T, helpAddr string) *snapServerPair {
	t.Helper()
	srv, err := NewServer(&Config{CodeTTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	p := &snapServerPair{srv: srv, shareConn: &reuseProtocolConn{remoteAddr: "203.0.113.7:50001"}}
	p.share = &ClientConn{ID: "c-share", Conn: p.shareConn}
	m, _ := proto.NewMessage(proto.MsgRegisterRequest, &proto.RegisterRequest{Version: "v1.3.1", SupportsUpdateNotice: true})
	srv.handleMessage(p.share, m)
	frames := p.shareConn.messages(t)
	var reg proto.RegisterResponse
	if len(frames) == 0 || frames[0].Type != proto.MsgRegisterResponse || proto.DecodePayload(&frames[0], &reg) != nil {
		t.Fatalf("注册响应缺失: %v", frames)
	}
	p.code = reg.Code
	p.helpConn = &reuseProtocolConn{remoteAddr: helpAddr}
	p.help = &ClientConn{ID: "c-help", Conn: p.helpConn}
	m, _ = proto.NewMessage(proto.MsgJoinRequest, &proto.JoinRequest{Code: reg.Code, Version: "v1.3.1", SupportsUpdateNotice: true})
	srv.handleMessage(p.help, m)
	if p.help.Type != connStateHelp {
		t.Fatalf("协助端加入失败: %v", p.helpConn.messages(t))
	}
	return p
}

func (p *snapServerPair) advertise(c *ClientConn, advert proto.PeerAddrAdvertise) {
	m, _ := proto.NewMessage(proto.MsgPeerAddrAdvertise, &advert)
	p.srv.handleMessage(c, m)
}

func lastPeerAddrReady(t *testing.T, conn *reuseProtocolConn) proto.PeerAddrReady {
	t.Helper()
	frames := conn.messages(t)
	for i := len(frames) - 1; i >= 0; i-- {
		if frames[i].Type == proto.MsgPeerAddrReady {
			var ready proto.PeerAddrReady
			if err := proto.DecodePayload(&frames[i], &ready); err != nil {
				t.Fatal(err)
			}
			return ready
		}
	}
	t.Fatalf("没有收到 peer_addr_ready: %v", frames)
	return proto.PeerAddrReady{}
}

// 客户端上报的 STUN 来源是不可信输入：只保留合法的 host:port（与下发列表同一规则），去空白、
// 转小写、限长；来源不合法时耗时一并丢弃；耗时截到 [0, 60s]。
func TestSanitizeSTUNSource(t *testing.T) {
	for in, want := range map[string]string{
		"stun.example.test:3478":          "stun.example.test:3478",
		"203.0.113.5:3478":                "203.0.113.5:3478",
		" stun.example.test:3478 ":        "stun.example.test:3478",
		"STUN.Example.TEST:3478":          "stun.example.test:3478",
		"[2001:db8::1]:3478":              "",
		"127.0.0.1:3478":                  "",
		"":                                "",
		"no-port":                         "",
		"<img src=x>:1":                   "",
		"a b:3478":                        "",
		"host:0":                          "",
		"host:99999":                      "",
		strings.Repeat("a", 59) + ":3478": strings.Repeat("a", 59) + ":3478",
		strings.Repeat("a", 60) + ":3478": "",
		strings.Repeat("a", 59) + ".example:3478":   "",
		"stun.example.test:3478\nstun.example.test": "",
	} {
		if got := sanitizeSTUNSource(in); got != want {
			t.Errorf("sanitizeSTUNSource(%q) = %q，期望 %q", in, got, want)
		}
	}
	for in, want := range map[int64]int64{-5: 0, 0: 0, 21: 21, 60000: 60000, 60001: 60000, 999999: 60000} {
		if got := clampSTUNMs(in); got != want {
			t.Errorf("clampSTUNMs(%d) = %d，期望 %d", in, got, want)
		}
	}
}

// 两端的地址通告（含 STUN 来源与耗时）进入快照；不合法的 STUN 来源按未上报处理。
// 公网地址为空时 relay 用连接来源 IP 加内网端口补一个地址，快照标为推测值；
// 发给对端的 peer_addr_ready 内容不变。
func TestServerSnapshotPeerAddrAdvertise(t *testing.T) {
	p := newSnapServerPair(t, "198.51.100.20:50002")

	p.advertise(p.share, proto.PeerAddrAdvertise{
		PublicAddr: "203.0.113.7:40001", PrivateAddr: "192.0.2.105:40001", NATType: "cone",
		STUNServer: " STUN.Example.TEST:3478 ", STUNMs: 21,
	})
	p.advertise(p.help, proto.PeerAddrAdvertise{PrivateAddr: "192.0.2.109:54982", NATType: "symmetric", STUNServer: "<bad>", STUNMs: 999999})

	views := p.srv.SessionsSnapshot()
	if len(views) != 1 || views[0].Help == nil {
		t.Fatalf("快照 = %+v", views)
	}
	v := views[0]
	if v.Share.STUNServer != "stun.example.test:3478" || v.Share.STUNMs != 21 || v.Share.PublicAddrGuessed {
		t.Errorf("share: stun=%q ms=%d guessed=%v", v.Share.STUNServer, v.Share.STUNMs, v.Share.PublicAddrGuessed)
	}
	if v.Share.PublicAddr != "203.0.113.7:40001" || v.Share.PrivateAddr != "192.0.2.105:40001" || v.ShareNAT != "cone" {
		t.Errorf("share 地址通告 = %+v nat=%q", v.Share, v.ShareNAT)
	}
	if v.Help.STUNServer != "" || v.Help.STUNMs != 0 {
		t.Errorf("help 的不合法 STUN 来源应丢弃，得到 %q %d", v.Help.STUNServer, v.Help.STUNMs)
	}
	if v.Help.PublicAddr != "198.51.100.20:54982" || !v.Help.PublicAddrGuessed || v.Help.NAT != "symmetric" {
		t.Errorf("help 推测地址: public=%q guessed=%v nat=%q", v.Help.PublicAddr, v.Help.PublicAddrGuessed, v.Help.NAT)
	}
	if v.Share.Addr != "203.0.113.7:50001" || v.Help.Addr != "198.51.100.20:50002" || v.ShareIP != "203.0.113.7" || v.HelpIP != "198.51.100.20" {
		t.Errorf("来源地址: share=%q/%q help=%q/%q", v.Share.Addr, v.ShareIP, v.Help.Addr, v.HelpIP)
	}

	ready := lastPeerAddrReady(t, p.shareConn)
	wantReady := proto.PeerAddrReady{PeerPublicAddr: "198.51.100.20:54982", PeerPrivateAddr: "192.0.2.109:54982", IsShare: false, PeerNATType: "symmetric"}
	if ready != wantReady {
		t.Errorf("share 收到的 peer_addr_ready = %+v，期望 %+v", ready, wantReady)
	}

	// 同一协助端之后拿到了 STUN 结果：推测标志清掉。
	p.advertise(p.help, proto.PeerAddrAdvertise{
		PublicAddr: "198.51.100.20:61000", PrivateAddr: "192.0.2.109:54982", NATType: "cone",
		STUNServer: "stun.example.test:3479", STUNMs: 70000,
	})
	v = p.srv.SessionsSnapshot()[0]
	if v.Help.PublicAddrGuessed || v.Help.STUNServer != "stun.example.test:3479" || v.Help.STUNMs != 60000 {
		t.Errorf("再次通告后 help = %+v", *v.Help)
	}
}

// 换协助端：新协助端还没通告时，不能沿用上一位的地址、STUN 来源与推测标志。
func TestServerSnapshotNewHelpClearsAdvertise(t *testing.T) {
	p := newSnapServerPair(t, "198.51.100.20:50002")
	p.advertise(p.help, proto.PeerAddrAdvertise{PrivateAddr: "192.0.2.109:54982", STUNServer: "stun.example.test:3478", STUNMs: 150})
	if v := p.srv.SessionsSnapshot(); len(v) != 1 || v[0].Help == nil || !v[0].Help.PublicAddrGuessed || v[0].Help.STUNServer == "" {
		t.Fatalf("前置：help 通告未记录: %+v", v)
	}

	if p.srv.sessions.DisconnectClient(p.help.ID) == nil {
		t.Fatal("DisconnectClient(help)")
	}
	help2 := &ClientConn{ID: "c-help-2", Conn: &reuseProtocolConn{remoteAddr: "198.51.100.21:50003"}}
	m, _ := proto.NewMessage(proto.MsgJoinRequest, &proto.JoinRequest{Code: p.code, Version: "v1.3.1", SupportsUpdateNotice: true})
	p.srv.handleMessage(help2, m)

	v := p.srv.SessionsSnapshot()
	if len(v) != 1 || v[0].Help == nil || v[0].Help.ConnID != "c-help-2" {
		t.Fatalf("快照 = %+v", v)
	}
	if h := v[0].Help; h.PublicAddr != "" || h.PrivateAddr != "" || h.NAT != "" || h.STUNServer != "" || h.STUNMs != 0 || h.PublicAddrGuessed {
		t.Fatalf("新协助端继承了上一位的通告: %+v", *h)
	}
}

// share 复用会话（同 ClientID 重连）：两端的地址通告、STUN 来源与推测标志都清空。
func TestServerSnapshotShareReuseClearsAdvertise(t *testing.T) {
	srv, err := NewServer(&Config{CodeTTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	share := &ClientConn{ID: "c-share", ClientID: "client-1", Conn: &addrConn{addr: "203.0.113.7:50001"}}
	session, err := srv.sessions.CreateSession("SNAPREUSE", share, time.Minute, "client-1", "203.0.113.7", 10, 100)
	if err != nil {
		t.Fatal(err)
	}
	help := &ClientConn{ID: "c-help", Conn: &addrConn{addr: "198.51.100.20:50002"}}
	snapPair(t, srv.sessions, "SNAPREUSE", session.ID, share.ID, help)
	srv.sessions.UpdatePeerAddr(share.ID, "", "192.0.2.105:40001", "cone", "stun.example.test:3478", 21, true)
	srv.sessions.UpdatePeerAddr(help.ID, "", "192.0.2.109:40002", "cone", "stun.example.test:3478", 22, true)

	share2 := &ClientConn{ID: "c-share-2", ClientID: "client-1", Conn: &addrConn{addr: "203.0.113.8:50003"}}
	if _, ok := srv.sessions.ReuseSessionByClientID("client-1", share2); !ok {
		t.Fatal("ReuseSessionByClientID 应成功")
	}
	v := srv.SessionsSnapshot()
	if len(v) != 1 {
		t.Fatalf("快照 = %+v", v)
	}
	if s := v[0].Share; s.ConnID != "c-share-2" || s.STUNServer != "" || s.STUNMs != 0 || s.PublicAddrGuessed || s.PrivateAddr != "" || v[0].ShareNAT != "" {
		t.Fatalf("复用后 share 沿用了上一代的通告: %+v nat=%q", s, v[0].ShareNAT)
	}
}

// Server 的公开入口与 SessionManager 一致；share 掉线、协助端仍在的会话只出现在 away。
func TestServerSessionsWithShareAway(t *testing.T) {
	p := newSnapServerPair(t, "198.51.100.20:50002")
	views, away := p.srv.SessionsWithShareAway()
	if len(views) != 1 || len(away) != 0 {
		t.Fatalf("share 在线时: sessions=%d away=%d", len(views), len(away))
	}
	p.srv.sessions.DisconnectClient(p.share.ID)
	views, away = p.srv.SessionsWithShareAway()
	if len(views) != 0 || len(away) != 1 || away[0].Help == nil || away[0].Help.ConnID != "c-help" {
		t.Fatalf("share 掉线后: sessions=%+v away=%+v", views, away)
	}
	if got := p.srv.SessionsSnapshot(); len(got) != 0 {
		t.Fatalf("SessionsSnapshot 不应含 share 掉线的会话: %+v", got)
	}
}

// 连接接入时刻在 relay 接受连接时记下，经真实 TCP 注册后出现在快照里。
func TestServerSnapshotConnectedAt(t *testing.T) {
	srv, addr := startBlocklistRelay(t, &Config{})
	before := time.Now().Unix()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	m, _ := proto.NewMessage(proto.MsgRegisterRequest, &proto.RegisterRequest{Version: "v1.3.1", SupportsUpdateNotice: true})
	line, _ := json.Marshal(m)
	if _, err := c.Write(append(line, '\n')); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil {
		t.Fatalf("读注册响应: %v", err)
	}
	var msg proto.Message
	if err := json.Unmarshal(resp, &msg); err != nil || msg.Type != proto.MsgRegisterResponse {
		t.Fatalf("注册响应 = %s (%v)", resp, err)
	}
	after := time.Now().Unix()

	v := onlyView(t, srv.SessionsSnapshot())
	if v.Share.ConnectedAt < before || v.Share.ConnectedAt > after {
		t.Fatalf("ConnectedAt = %d，应在 [%d, %d] 内", v.Share.ConnectedAt, before, after)
	}
	if v.Share.Addr != c.LocalAddr().String() || v.ShareIP != "127.0.0.1" || v.ShareVersion != "v1.3.1" {
		t.Fatalf("快照里的 share = %+v ip=%q", v.Share, v.ShareIP)
	}
}
