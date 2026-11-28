package relayext

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

var updateGolden = flag.Bool("update", false, "按当前类型重写 testdata 下的 JSON 金样（改线上格式时才用，提交前逐项核对差异）")

// goldenCase 是一个线上类型的金样：full 的每个字段（含嵌套）都非零，固定字段名；
// zero 是零值，固定 omitempty 与 null 的取舍。
type goldenCase struct {
	name string
	full any
	zero any
}

func ptr[T any](v T) *T { return &v }

const (
	sampleBoot  = "0123456789abcdef0123456789abcdef"
	sampleLogID = "9f2c4e6a8b0d1f3e5a7c9e1b3d5f7a9c"
)

// dirtestStyleFP 是 64 位小写 hex，形状与 crypto.CertFingerprint 的输出一致。
const dirtestStyleFP = "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90"

// goldenCases 列出所有线上类型。金样只验序列化，取值不必彼此自洽（如 tls 与 plain 同为 true）。
func goldenCases() []goldenCase {
	return []goldenCase{
		{"info", Info{
			API:          1,
			RelayVersion: "v1.3.1-196-gabcdef0",
			BootID:       sampleBoot,
			StartedAtMs:  1732770000000,
			Capabilities: []string{CapStatus, CapSessions, CapCertificates, CapBlocklist, CapBlocklistManage, CapJoinsPause, CapEvents},
			Listen:       ListenInfo{TCP: ":8443", TLS: true, QUIC: ":8443", STUN: ":3478", Plain: true},
			NodeMode:     true,
			Events: EventLogInfo{
				LogID: sampleLogID, First: 57, Head: 1203, Acked: 1190,
				MemBytes: 120000, SpillBytes: 4096, SpillState: SpillDegraded,
				Dropped:   DropCounts{Session: 1, Conn: 2, Traffic: 3},
				LateDrops: DroppedData{Counts: DropCounts{Session: 4, Conn: 5, Traffic: 6}, FromTsMs: 1732770001000, ToTsMs: 1732770002000},
			},
		}, Info{}},
		{"status", Status{
			TsMs: 1732770060000, Conns: 12, Sessions: 5, Goroutines: 180,
			GoHeap: 52428800, RSS: ptr(uint64(104857600)), UptimeSec: 3600, JoinsPaused: true,
		}, Status{}},
		{"joins_state", JoinsState{Paused: true, Message: "maintenance, retry later", RemainingSec: 170, MaxGen: 1732770000000}, JoinsState{}},
		{"joins_pause_request", JoinsPauseRequest{Message: "maintenance", TTLSec: 180, Gen: 1732770000001}, JoinsPauseRequest{}},
		{"joins_resume_request", JoinsResumeRequest{Gen: 1732770000002}, JoinsResumeRequest{}},
		{"blocklist_action_request", BlocklistActionRequest{
			IP: "192.0.2.10", DurationSeconds: 3600, Permanent: true, Note: "manual",
			AlsoAllow: true, AllowDurationSeconds: 600, AllowPermanent: true, Unban: true, Actor: "admin",
		}, BlocklistActionRequest{}},
		{"blocklist_action_response", BlocklistActionResponse{
			OK: true, Warning: "already banned", Entry: json.RawMessage(`{"ip":"192.0.2.10","status":"banned"}`),
		}, BlocklistActionResponse{}},
		{"error_response", ErrorResponse{Error: MsgBlocklistDisabled, Code: CodeBlocklistDisabled}, ErrorResponse{}},
		{"stale_gen_response", StaleGenResponse{
			ErrorResponse: ErrorResponse{Error: "stale gen", Code: CodeStaleGen}, MaxGen: 1732770000005,
		}, StaleGenResponse{}},
		{"log_reset_response", LogResetResponse{
			ErrorResponse: ErrorResponse{Error: "log reset", Code: CodeLogReset}, LogID: sampleLogID, First: 1, Head: 42,
		}, LogResetResponse{}},
		{"event", Event{
			Seq: 1203, TsMs: 1732770000500, Boot: sampleBoot, Type: EventConn,
			Data: json.RawMessage(`{"ip":"192.0.2.10","outcome":"rejected","detail":"blocked"}`),
		}, Event{}},
		{"relay_started", RelayStartedData{
			Version: "v1.3.1-196-gabcdef0", StartedAtMs: 1732770000000, PrevClean: ptr(true), LogContinued: true,
		}, RelayStartedData{}},
		{"session_event", SessionEventData{
			Kind: SessionKindActivated,
			Session: SessionRecord{
				SessionID: "s-1", CodeFP: "a1b2c3d4", CreatedTS: 1732770000, ClosedTS: ptr(int64(1732773600)), CloseReason: "expired",
				ShareConnID: "c-share", HelpConnID: "c-help", Revision: 7,
				ShareIP: "192.0.2.10", ShareClientID: "client-1", ShareHost: "share-host", ShareVersion: "v1.3.1", ShareNAT: "full_cone",
				HelpIP: "198.51.100.20", HelpHost: "help-host", HelpVersion: "v1.3.1", HelpNAT: "symmetric",
				ShareSTUN: "stun.example.test:3478", HelpSTUN: "stun.example.test:3479", JoinCount: 2,
				Bytes: &TrafficBytes{TCPUp: 1, TCPDown: 2, UDPUp: 3, UDPDown: 4},
			},
			Span: &SpanRecord{
				SessionID: "s-1", ActiveTS: 1732770100, DeactiveTS: ptr(int64(1732770200)), DeactiveReason: "help_gone",
				P2PTS: ptr(int64(1732770150)), P2PPath: "direct", ShareConnID: "c-share", HelpConnID: "c-help",
			},
		}, SessionEventData{}},
		{"conn_event", ConnEventData{IP: "192.0.2.10", Outcome: ConnOutcomeRejected, Detail: "device_blocked"}, ConnEventData{}},
		{"traffic_event", TrafficEventData{
			Minute:   1732770000,
			Total:    TrafficBytes{TCPUp: 10, TCPDown: 20, UDPUp: 30, UDPDown: 40},
			Sessions: []SessionTraffic{{SessionID: "s-1", Bytes: TrafficBytes{TCPUp: 1, TCPDown: 2, UDPUp: 3, UDPDown: 4}}},
		}, TrafficEventData{}},
		{"dropped_event", DroppedData{Counts: DropCounts{Session: 1, Conn: 2, Traffic: 3}, FromTsMs: 1732770001000, ToTsMs: 1732770002000}, DroppedData{}},
		{"relay_stopping", RelayStoppingData{AtMs: 1732773600000}, RelayStoppingData{}},
		{"events_page", EventsPage{
			LogID: sampleLogID, BootID: sampleBoot, First: 57, Head: 1203,
			Events: []Event{{Seq: 58, TsMs: 1732770000500, Boot: sampleBoot, Type: EventRelayStopping, Data: json.RawMessage(`{"at_ms":1732770000500}`)}},
			Gap: &Gap{
				From: 50, To: 56, Counts: DropCounts{Session: 1, Conn: 2, Traffic: 3},
				FromTsMs: 1732770001000, ToTsMs: 1732770002000, Partial: true,
			},
		}, EventsPage{}},
		{"ack_request", AckRequest{LogID: sampleLogID, Seq: 1190}, AckRequest{}},
		{"sessions_response", SessionsResponse{
			SampledAtMS: 1732770100123,
			Sessions:    []SessionView{fullSessionView()},
			Away:        []SessionView{fullSessionView()},
		}, SessionsResponse{}},
		{"certificates", Certificates{
			TLS: CertificateState{
				Available: true, Reason: CertReasonBadFormat, Fingerprint: dirtestStyleFP,
				SANs:     []string{"DNS:relay.example.test", "IP:192.0.2.1"},
				NotAfter: "2027-01-02T03:04:05Z", Expired: true, ExpiringSoon: true,
			},
			Node: NodeCertificateState{
				CertificateState: CertificateState{
					Available: true, Reason: CertReasonNodeUnknown, Fingerprint: dirtestStyleFP,
					SANs:     []string{"DNS:relay.example.test"},
					NotAfter: "2027-01-02T03:04:05Z", Expired: true, ExpiringSoon: true,
				},
				Prefix: "A", Serial: 7,
			},
		}, Certificates{}},
	}
}

// TestCertificatesUnavailableShape 固定「读不到证书」时的线上形状：只带 available=false 与固定
// 原因，证书细节全部省略（外部工具据此区分「没有证书」与「证书细节为空」）。
func TestCertificatesUnavailableShape(t *testing.T) {
	got, err := json.Marshal(Certificates{
		TLS:  CertificateState{Reason: CertReasonUnreadable},
		Node: NodeCertificateState{CertificateState: CertificateState{Reason: CertReasonNoNodeMode}},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"tls":{"available":false,"reason":"certificate file unreadable","expired":false,"expiring_soon":false},"node":{"available":false,"reason":"node mode not enabled","expired":false,"expiring_soon":false}}`
	if !sameJSON(t, got, []byte(want)) {
		t.Fatalf("不可用状态的线上形状不对\n得到 %s\n期望 %s", got, want)
	}
}

// TestWireGolden 把每个线上类型的 full / zero 序列化结果与 testdata 下的金样按 JSON 语义比较：
// 字段名、omitempty、指针为空时输出 null 还是省略，任何一项变了都会失败。
func TestWireGolden(t *testing.T) {
	for _, c := range goldenCases() {
		t.Run(c.name, func(t *testing.T) {
			assertAllFieldsSet(t, c.name, reflect.ValueOf(c.full))
			got, err := json.MarshalIndent(map[string]any{"full": c.full, "zero": c.zero}, "", "  ")
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			got = append(got, '\n')
			path := filepath.Join("testdata", c.name+".golden.json")
			if *updateGolden {
				if err := os.WriteFile(path, got, 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("读金样: %v（新增类型时用 -update 生成并逐字段核对）", err)
			}
			if !sameJSON(t, got, want) {
				t.Errorf("%s 的序列化结果与金样不一致\n--- 现在 ---\n%s\n--- 金样 ---\n%s", c.name, got, want)
			}
		})
	}
}

// TestWireGoldenDecode 金样 full 严格解码（不认识的字段报错）回来后与原值相等：标签两个方向都对。
func TestWireGoldenDecode(t *testing.T) {
	for _, c := range goldenCases() {
		t.Run(c.name, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", c.name+".golden.json"))
			if err != nil {
				t.Fatal(err)
			}
			var file struct {
				Full json.RawMessage `json:"full"`
				Zero json.RawMessage `json:"zero"`
			}
			if err := json.Unmarshal(raw, &file); err != nil {
				t.Fatal(err)
			}
			dst := reflect.New(reflect.TypeOf(c.full))
			dec := json.NewDecoder(bytes.NewReader(file.Full))
			dec.DisallowUnknownFields()
			if err := dec.Decode(dst.Interface()); err != nil {
				t.Fatalf("严格解码 full: %v", err)
			}
			// json.RawMessage 会原样保留金样里的空白，所以重新编码后按 JSON 语义比较。
			got, err := json.Marshal(dst.Elem().Interface())
			if err != nil {
				t.Fatal(err)
			}
			want, err := json.Marshal(c.full)
			if err != nil {
				t.Fatal(err)
			}
			if !sameJSON(t, got, want) {
				t.Errorf("解码再编码后与原值不同\n得到 %s\n期望 %s", got, want)
			}
		})
	}
}

// assertAllFieldsSet 要求 full 样本的每个导出字段都非零：新加字段而忘了补样本与金样时直接失败。
func assertAllFieldsSet(t *testing.T, path string, v reflect.Value) {
	t.Helper()
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			t.Errorf("%s 为 nil", path)
			return
		}
		assertAllFieldsSet(t, path, v.Elem())
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			f := v.Type().Field(i)
			if !f.IsExported() {
				continue
			}
			assertAllFieldsSet(t, path+"."+f.Name, v.Field(i))
		}
	case reflect.Slice:
		if v.Len() == 0 {
			t.Errorf("%s 为空", path)
			return
		}
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return // json.RawMessage
		}
		for i := 0; i < v.Len(); i++ {
			assertAllFieldsSet(t, fmt.Sprintf("%s[%d]", path, i), v.Index(i))
		}
	default:
		if v.IsZero() {
			t.Errorf("%s 为零值", path)
		}
	}
}

func sameJSON(t *testing.T, a, b []byte) bool {
	t.Helper()
	decode := func(data []byte) any {
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err != nil {
			t.Fatalf("解析 JSON: %v\n%s", err, data)
		}
		return v
	}
	return reflect.DeepEqual(decode(a), decode(b))
}

// TestWireConstants 固定协议里的字面量：能力名、错误码、事件类型等改了就是线上格式变化。
func TestWireConstants(t *testing.T) {
	// 用切片逐项比较（不用 map：不同类别里有同值常量，如会话 kind 与连接结果都有 "joined"）。
	pairs := [][2]string{
		{CapStatus, "status"}, {CapSessions, "sessions"}, {CapCertificates, "certificates"}, {CapBlocklist, "blocklist"},
		{CapBlocklistManage, "blocklist.manage"}, {CapJoinsPause, "joins.pause"}, {CapEvents, "events"},
		{CodeUnauthorized, "unauthorized"}, {CodeBootMismatch, "boot_mismatch"}, {CodeForbidden, "forbidden"},
		{CodeNotFound, "not_found"}, {CodeInvalidArgument, "invalid_argument"}, {CodeConflict, "conflict"},
		{CodeStaleGen, "stale_gen"}, {CodeBlocklistDisabled, "blocklist_disabled"}, {CodeRecordsDisabled, "records_disabled"},
		{CodeUnavailable, "unavailable"}, {CodeLogReset, "log_reset"}, {CodeInternal, "internal"},
		{MsgBlocklistDisabled, "blocklist disabled"}, {MsgRecordsDisabled, "blocklist records disabled"},
		{EventRelayStarted, "relay_started"}, {EventSession, "session"}, {EventConn, "conn"},
		{EventTraffic, "traffic"}, {EventDropped, "dropped"}, {EventRelayStopping, "relay_stopping"},
		{SessionKindCreated, "created"}, {SessionKindShareReady, "share_ready"}, {SessionKindReused, "reused"},
		{SessionKindJoined, "joined"}, {SessionKindActivated, "activated"}, {SessionKindDeactivated, "deactivated"},
		{SessionKindP2P, "p2p"}, {SessionKindAddr, "addr"}, {SessionKindClosed, "closed"},
		{ConnOutcomeScanned, "scanned"}, {ConnOutcomeFailed, "failed"}, {ConnOutcomeRegistered, "registered"},
		{ConnOutcomeJoined, "joined"}, {ConnOutcomeActivated, "activated"}, {ConnOutcomeRejected, "rejected"},
		{SpillOK, "ok"}, {SpillDegraded, "degraded"}, {SpillMetaError, "meta_error"}, {SpillLocked, "locked"},
		{PathInfo, "/v1/info"}, {PathStatus, "/v1/status"}, {PathSessions, "/v1/sessions"}, {PathCertificates, "/v1/certificates"},
		{PathBlocklist, "/v1/blocklist"}, {PathBlocklistDetail, "/v1/blocklist/detail"}, {PathBlocklistRecords, "/v1/blocklist/records"},
		{PathBlocklistBan, "/v1/blocklist/ban"}, {PathBlocklistUnban, "/v1/blocklist/unban"},
		{PathBlocklistAllow, "/v1/blocklist/allow"}, {PathBlocklistDisallow, "/v1/blocklist/disallow"},
		{PathJoins, "/v1/joins"}, {PathJoinsPause, "/v1/joins/pause"}, {PathJoinsResume, "/v1/joins/resume"},
		{PathEvents, "/v1/events"}, {PathEventsAck, "/v1/events/ack"},
		{CertReasonNoTLS, "TLS not enabled"}, {CertReasonNotSet, "no TLS certificate configured"},
		{CertReasonUnreadable, "certificate file unreadable"}, {CertReasonBadFormat, "certificate format invalid"},
		{CertReasonNoNodeMode, "node mode not enabled"}, {CertReasonNodeUnknown, "local certificate not in the node list"},
	}
	for _, p := range pairs {
		if p[0] != p[1] {
			t.Errorf("常量 %q 应为 %q", p[0], p[1])
		}
	}
	if APIVersion != 1 {
		t.Errorf("APIVersion = %d，应为 1", APIVersion)
	}
	if MaxJoinsGen != 1<<53-1 {
		t.Errorf("MaxJoinsGen = %d，应为 2^53-1", MaxJoinsGen)
	}
	for _, p := range []string{PathInfo, PathStatus, PathSessions, PathEvents} {
		if !strings.HasPrefix(p, "/v1/") {
			t.Errorf("路径 %s 不在 /v1/ 下", p)
		}
	}
}

func TestStaleGenError(t *testing.T) {
	var err error = &StaleGenError{MaxGen: 42}
	if !errors.Is(err, ErrStaleGen) {
		t.Fatal("errors.Is(*StaleGenError, ErrStaleGen) 应为真")
	}
	if errors.Is(err, ErrBootChanged) {
		t.Fatal("StaleGenError 不应等同 ErrBootChanged")
	}
	wrapped := fmt.Errorf("pause: %w", err)
	if !errors.Is(wrapped, ErrStaleGen) {
		t.Fatal("包装后 errors.Is 仍应为真")
	}
	var sg *StaleGenError
	if !errors.As(wrapped, &sg) || sg.MaxGen != 42 {
		t.Fatalf("errors.As 应取回 MaxGen=42，得到 %+v", sg)
	}
	if !strings.Contains(err.Error(), "42") {
		t.Errorf("错误文本应带 max_gen：%q", err.Error())
	}
	if errors.Is(ErrBootChanged, ErrStaleGen) || errors.Is(ErrStaleGen, ErrBootChanged) {
		t.Fatal("ErrBootChanged 与 ErrStaleGen 必须互不相等")
	}
}
