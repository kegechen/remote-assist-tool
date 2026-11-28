package relayext

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
)

// fullPeerView / fullSessionView 每个字段都非零，供 goldenCases 里的 sessions_response 使用。
func fullPeerView(side string) PeerView {
	return PeerView{
		ConnID:            "c-" + side,
		ClientID:          "client-" + side,
		Host:              "user@" + side + "-host linux amd64",
		Version:           "v1.3.1",
		Addr:              "192.0.2.10:50001",
		PublicAddr:        "192.0.2.10:40001",
		PrivateAddr:       "192.0.2.105:40001",
		NAT:               "cone",
		STUNServer:        "stun.example.test:3478",
		STUNMs:            21,
		ConnectedAt:       1732770000,
		PublicAddrGuessed: true,
	}
}

func fullSessionView() SessionView {
	help := fullPeerView("help")
	return SessionView{
		SessionID:        "s-1",
		Code:             "Q6ABCDEFJB",
		ShareIP:          "192.0.2.10",
		ShareHost:        "user@share-host linux amd64",
		ShareVersion:     "v1.3.1",
		ShareNAT:         "cone",
		HelpOnline:       true,
		HelpIP:           "198.51.100.20",
		HelpHost:         "user@help-host windows amd64",
		HelpVersion:      "v1.3.0",
		CreatedAt:        1732770000,
		ExpiresAt:        1732771800,
		Share:            fullPeerView("share"),
		Help:             &help,
		HelpReconnecting: true,
		SameNetwork:      true,
		ConnMode:         ConnModeP2P,
		P2PSince:         1732770050,
		P2PPath:          P2PPathDirect,
		RelayBytes:       RelayBytesView{Up: 33, Down: 64, TCPUp: 30, TCPDown: 60, UDPUp: 3, UDPDown: 4},
		SampledAtMS:      1732770100123,
	}
}

const sampledAt = int64(1732770100123)

// shareOnlyView：share 在线、还没有协助端加入。
func shareOnlyView() SessionView {
	return SessionView{
		SessionID:    "s-share-only",
		Code:         "Q6ABCDEFJB",
		ShareIP:      "192.0.2.10",
		ShareHost:    "user@share-host linux amd64",
		ShareVersion: "v1.3.1",
		CreatedAt:    1732770000,
		ExpiresAt:    1732771800,
		Share: PeerView{
			ConnID:      "c-share",
			ClientID:    "client-1",
			Host:        "user@share-host linux amd64",
			Version:     "v1.3.1",
			Addr:        "192.0.2.10:50001",
			ConnectedAt: 1732770000,
		},
		ConnMode:    ConnModeWaiting,
		SampledAtMS: sampledAt,
	}
}

// sharedHelpSessions：两条都有协助端的会话。第一条已打通 P2P（同网、有中转字节、路径已知），
// 第二条的协助端刚断开、处于防抖窗口内（还没换成新协助端，Help 仍在）。
func sharedHelpSessions() []SessionView {
	return []SessionView{
		{
			SessionID:    "s-p2p",
			Code:         "Q6ABCDEFJB",
			ShareIP:      "203.0.113.7",
			ShareHost:    "user@share-host linux amd64",
			ShareVersion: "v1.3.1",
			ShareNAT:     "cone",
			HelpOnline:   true,
			HelpIP:       "203.0.113.7",
			HelpHost:     "user@help-host windows amd64",
			HelpVersion:  "v1.3.1",
			CreatedAt:    1732770000,
			ExpiresAt:    1732771800,
			Share: PeerView{
				ConnID: "c-share-1", ClientID: "client-1", Host: "user@share-host linux amd64", Version: "v1.3.1",
				Addr: "203.0.113.7:50001", PublicAddr: "203.0.113.7:40001", PrivateAddr: "192.0.2.105:40001", NAT: "cone",
				STUNServer: "stun.example.test:3478", STUNMs: 21, ConnectedAt: 1732770000,
			},
			Help: &PeerView{
				ConnID: "c-help-1", Host: "user@help-host windows amd64", Version: "v1.3.1",
				Addr: "203.0.113.7:50002", PublicAddr: "203.0.113.7:40002", PrivateAddr: "192.0.2.109:40002", NAT: "symmetric",
				ConnectedAt: 1732770030, PublicAddrGuessed: true,
			},
			SameNetwork: true,
			ConnMode:    ConnModeP2P,
			P2PSince:    1732770050,
			P2PPath:     P2PPathUDPRelay,
			RelayBytes:  RelayBytesView{Up: 1500, Down: 300, TCPUp: 1000, TCPDown: 200, UDPUp: 500, UDPDown: 100},
			SampledAtMS: sampledAt,
		},
		{
			SessionID:    "s-reconnecting",
			Code:         "Q6ZYXWVUJB",
			ShareIP:      "192.0.2.10",
			ShareVersion: "v1.2.0",
			HelpIP:       "198.51.100.20",
			HelpVersion:  "v1.3.1",
			CreatedAt:    1732770060,
			ExpiresAt:    1732771860,
			Share:        PeerView{ConnID: "c-share-2", Version: "v1.2.0", Addr: "192.0.2.10:50003", ConnectedAt: 1732770060},
			Help:         &PeerView{ConnID: "c-help-2", Version: "v1.3.1", Addr: "198.51.100.20:50004", ConnectedAt: 1732770070},

			HelpReconnecting: true,
			ConnMode:         ConnModeWaiting,
			RelayBytes:       RelayBytesView{Up: 10, Down: 20, TCPUp: 10, TCPDown: 20},
			SampledAtMS:      sampledAt,
		},
	}
}

// awayHelpOnlyView：share 暂时掉线、协助端还连着的会话，只有会话本身与协助端一侧的字段；
// share 一侧的非 omitempty 字段照样输出空值。share 掉线前报的 P2P 租约未过期：连接方式
// 仍为 p2p，起始时间是租约记录的直连建立时刻。
func awayHelpOnlyView() SessionView {
	return SessionView{
		SessionID:   "s-away",
		Code:        "Q6ABCDEFJB",
		HelpOnline:  true,
		HelpIP:      "198.51.100.20",
		HelpHost:    "user@help-host windows amd64",
		HelpVersion: "v1.3.1",
		CreatedAt:   1732770000,
		ExpiresAt:   1732771800,
		Help: &PeerView{
			ConnID: "c-help-3", Host: "user@help-host windows amd64", Version: "v1.3.1",
			Addr: "198.51.100.20:50005", ConnectedAt: 1732770030,
		},
		ConnMode:    ConnModeP2P,
		P2PSince:    1732770050,
		SampledAtMS: sampledAt,
	}
}

// sessionScenarios 是 GET /v1/sessions 的几种典型响应，各对应 testdata 下一份手写金样。
func sessionScenarios() map[string]SessionsResponse {
	return map[string]SessionsResponse{
		"sessions_share_only": {SampledAtMS: sampledAt, Sessions: []SessionView{shareOnlyView()}},
		"sessions_share_help": {SampledAtMS: sampledAt, Sessions: sharedHelpSessions()},
		"sessions_away":       {SampledAtMS: sampledAt, Sessions: []SessionView{}, Away: []SessionView{awayHelpOnlyView()}},
	}
}

func sortedScenarioNames() []string {
	var names []string
	for name := range sessionScenarios() {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// TestSessionsScenarioGolden 典型响应的序列化结果与金样按 JSON 语义一致；金样严格解码（不认识的
// 字段报错）回来后与原值相等。
func TestSessionsScenarioGolden(t *testing.T) {
	scenarios := sessionScenarios()
	for _, name := range sortedScenarioNames() {
		v := scenarios[name]
		t.Run(name, func(t *testing.T) {
			got, err := json.MarshalIndent(v, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, '\n')
			path := filepath.Join("testdata", name+".golden.json")
			if *updateGolden {
				if err := os.WriteFile(path, got, 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("读金样: %v", err)
			}
			if !sameJSON(t, got, want) {
				t.Errorf("%s 与金样不一致\n--- 现在 ---\n%s\n--- 金样 ---\n%s", name, got, want)
			}
			var back SessionsResponse
			dec := json.NewDecoder(bytes.NewReader(want))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&back); err != nil {
				t.Fatalf("严格解码金样: %v", err)
			}
			if !reflect.DeepEqual(back, v) {
				t.Errorf("金样解码后与原值不同\n得到 %+v\n期望 %+v", back, v)
			}
		})
	}
}

func jsonKeys(t *testing.T, v any) map[string]json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func assertKeys(t *testing.T, what string, m map[string]json.RawMessage, present, absent []string) {
	t.Helper()
	for _, k := range present {
		if _, ok := m[k]; !ok {
			t.Errorf("%s 缺少字段 %q", what, k)
		}
	}
	for _, k := range absent {
		if v, ok := m[k]; ok {
			t.Errorf("%s 不应输出字段 %q（得到 %s）", what, k, v)
		}
	}
}

// TestSessionViewOmitEmpty 固定哪些字段为空时省略、哪些总是输出。
func TestSessionViewOmitEmpty(t *testing.T) {
	// 只有 share：协助端相关字段、P2P 字段、可选的身份串都省略；连接方式、中转字节、采样时刻总在。
	view := jsonKeys(t, SessionView{SessionID: "s", ConnMode: ConnModeWaiting})
	assertKeys(t, "SessionView", view,
		[]string{"session_id", "code", "share_ip", "share_version", "help_online", "created_at", "expires_at",
			"share", "conn_mode", "relay_bytes", "sampled_at_ms"},
		[]string{"share_host", "share_nat", "help_ip", "help_host", "help_version", "help", "help_reconnecting",
			"same_network", "p2p_since", "p2p_path",
			// relay 不填的字段不在类型里，外部工具需要时自行嵌入扩展。
			"share_city", "help_city", "alias", "pinned", "device_key"})
	if string(view["relay_bytes"]) != `{"up":0,"down":0,"tcp_up":0,"tcp_down":0,"udp_up":0,"udp_down":0}` {
		t.Errorf("relay_bytes 零值 = %s", view["relay_bytes"])
	}

	peer := jsonKeys(t, PeerView{})
	assertKeys(t, "PeerView", peer,
		[]string{"conn_id", "connected_at"},
		[]string{"client_id", "host", "version", "addr", "public_addr", "private_addr", "nat", "stun_server",
			"stun_ms", "public_addr_guessed"})

	// 不带 away：没有 away 字段；sessions 为空数组时输出 []（不是 null）。
	resp := jsonKeys(t, SessionsResponse{SampledAtMS: 1, Sessions: []SessionView{}})
	assertKeys(t, "SessionsResponse", resp, []string{"sampled_at_ms", "sessions"}, []string{"away"})
	if string(resp["sessions"]) != "[]" {
		t.Errorf("空 sessions = %s，应为 []", resp["sessions"])
	}
	withAway := jsonKeys(t, SessionsResponse{Sessions: []SessionView{}, Away: []SessionView{{SessionID: "a"}}})
	assertKeys(t, "SessionsResponse（带 away）", withAway, []string{"away"}, nil)
}

// TestSessionViewEmbedding 外部工具可以嵌入 SessionView 再加自己的字段，输出仍是平铺的一层对象。
func TestSessionViewEmbedding(t *testing.T) {
	type extended struct {
		SessionView
		Note string `json:"note,omitempty"`
	}
	m := jsonKeys(t, extended{SessionView: SessionView{SessionID: "s-1", ConnMode: ConnModeRelay}, Note: "x"})
	if string(m["session_id"]) != `"s-1"` || string(m["conn_mode"]) != `"relay"` || string(m["note"]) != `"x"` {
		t.Fatalf("嵌入后输出 = %v", m)
	}
}

// TestSessionsWireConstants 固定会话快照里的协议字面量。
func TestSessionsWireConstants(t *testing.T) {
	for _, p := range [][2]string{
		{ConnModeWaiting, "waiting"}, {ConnModeRelay, "relay"}, {ConnModeP2P, "p2p"},
		{P2PPathDirect, "direct"}, {P2PPathUDPRelay, "udp_relay"},
	} {
		if p[0] != p[1] {
			t.Errorf("常量 %q 应为 %q", p[0], p[1])
		}
	}
}
