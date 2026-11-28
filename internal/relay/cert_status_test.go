package relay

import (
	"crypto/tls"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/remote-assist/tool/internal/crypto"
	"github.com/remote-assist/tool/internal/directory"
	"github.com/remote-assist/tool/internal/directory/dirtest"
	"github.com/remote-assist/tool/pkg/relayext"
)

// 证书状态的只读展示：不签发、不续期、不改文件。外显原因必须是固定短语，不能带
// 服务器路径。先写这些用例再实现。

func newCertStatusRelay(t *testing.T, certFile, keyFile string, useTLS bool) *Server {
	t.Helper()
	srv, err := NewServer(&Config{
		CodeTTL:     time.Minute,
		CodeLength:  defaultCodeLength,
		UseTLS:      useTLS,
		TLSCertFile: certFile,
		TLSKeyFile:  keyFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	return srv
}

// TestCertificateStatusTLS 正常证书：指纹、SAN、到期时间都对，过期与「即将过期」互斥；
// 调用不修改证书文件。
func TestCertificateStatusTLS(t *testing.T) {
	dir := t.TempDir()
	certFile := filepath.Join(dir, "server.crt")
	keyFile := filepath.Join(dir, "server.key")
	if err := crypto.GenerateSelfSignedCert(certFile, keyFile); err != nil {
		t.Fatal(err)
	}
	pair, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	wantFP := crypto.CertFingerprint(pair.Certificate[0])
	before, err := os.Stat(certFile)
	if err != nil {
		t.Fatal(err)
	}
	srv := newCertStatusRelay(t, certFile, keyFile, true)

	now := time.Now()
	st := srv.CertificateStatus(now).TLS
	if !st.Available || st.Reason != "" {
		t.Fatalf("有证书时应可用：%+v", st)
	}
	if st.Fingerprint != wantFP {
		t.Errorf("指纹 = %s，want %s", st.Fingerprint, wantFP)
	}
	if !strings.Contains(strings.Join(st.SANs, ","), "DNS:localhost") {
		t.Errorf("SAN 应包含 DNS:localhost：%v", st.SANs)
	}
	if st.Expired || st.ExpiringSoon {
		t.Errorf("刚签发的自签证书不该过期或即将过期：%+v", st)
	}
	parsed, err := time.Parse(time.RFC3339, st.NotAfter)
	if err != nil {
		t.Fatalf("NotAfter %q 不是 RFC 3339：%v", st.NotAfter, err)
	}
	if parsed.Before(now) || parsed.Sub(now) > 366*24*time.Hour {
		t.Errorf("到期时间不合理：%s", parsed)
	}
	if soon := srv.CertificateStatus(parsed.Add(-time.Hour)).TLS; !soon.ExpiringSoon || soon.Expired {
		t.Errorf("到期前一小时应即将过期：%+v", soon)
	}
	// 过期优先：过期后不再同时标「即将到期」，否则外部工具会叠两条提示。
	if expired := srv.CertificateStatus(parsed.Add(time.Hour)).TLS; !expired.Expired || expired.ExpiringSoon {
		t.Errorf("到期后一小时应已过期且不算即将到期：%+v", expired)
	}
	after, err := os.Stat(certFile)
	if err != nil {
		t.Fatal(err)
	}
	if !after.ModTime().Equal(before.ModTime()) || after.Size() != before.Size() {
		t.Error("查询证书状态不应改写证书文件")
	}
}

// TestCertificateStatusTLSFailuresHidePaths 读不到 / 配不对时只给固定原因，不带路径。
func TestCertificateStatusTLSFailuresHidePaths(t *testing.T) {
	dir := t.TempDir()
	badCert := filepath.Join(dir, "server.crt")
	if err := os.WriteFile(badCert, []byte("not a pem"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		cert   string
		useTLS bool
		want   string
	}{
		{"未配置", "", true, relayext.CertReasonNotSet},
		{"未启用 TLS", badCert, false, relayext.CertReasonNoTLS},
		{"文件读不到", filepath.Join(dir, "missing.crt"), true, relayext.CertReasonUnreadable},
		{"格式不对", badCert, true, relayext.CertReasonBadFormat},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newCertStatusRelay(t, tc.cert, filepath.Join(dir, "server.key"), tc.useTLS)
			st := srv.CertificateStatus(time.Now()).TLS
			if st.Available || st.Reason != tc.want {
				t.Fatalf("状态 = %+v，want unavailable/%q", st, tc.want)
			}
			if strings.Contains(st.Reason, dir) || strings.Contains(st.Reason, string(filepath.Separator)) {
				t.Errorf("外显原因泄露了路径：%q", st.Reason)
			}
			if st.Fingerprint != "" || len(st.SANs) != 0 || st.NotAfter != "" {
				t.Errorf("读不到证书时不该带证书细节：%+v", st)
			}
		})
	}
}

// newCertStatusNodeServer 用测试根签一份列表放进 state-dir，造出「本机在节点列表里」的 relay。
func newCertStatusNodeServer(t *testing.T, nodeNotAfter time.Time) (*Server, *dirtest.Fixture) {
	t.Helper()
	dir := t.TempDir()
	certFile := filepath.Join(dir, "server.crt")
	keyFile := filepath.Join(dir, "server.key")
	if err := crypto.GenerateSelfSignedCert(certFile, keyFile); err != nil {
		t.Fatal(err)
	}
	pair, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	fp := crypto.CertFingerprint(pair.Certificate[0])

	f := dirtest.New(t)
	nc := f.Cert("A", func(c *directory.NodeCert) {
		c.TLSFPs = []string{fp}
		c.NotAfter = nodeNotAfter.Unix()
	})
	entry := directory.NodeEntry{Cert: f.SignCert(nc), Status: directory.StatusActive, Weight: 100}
	cache := &directory.Cache{}
	if _, _, err := cache.Offer(f.Sign(f.Body(entry)), f.Roots, f.Now); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(cache)
	if err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(dir, "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "directory.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}

	srv, err := NewServer(&Config{
		CodeTTL:        time.Minute,
		CodeLength:     defaultCodeLength,
		UseTLS:         true,
		TLSCertFile:    certFile,
		TLSKeyFile:     keyFile,
		StateDir:       stateDir,
		DirectoryURL:   "https://directory.example.test/v1/directory",
		directoryRoots: &f.Roots,
		directoryNow:   func() time.Time { return f.Now },
	})
	if err != nil {
		t.Fatal(err)
	}
	return srv, f
}

// TestCertificateStatusNode 节点证书的三种状态：长期有效、即将过期（10 天）、已过期。
func TestCertificateStatusNode(t *testing.T) {
	cases := []struct {
		name        string
		delta       time.Duration
		wantSoon    bool
		wantExpired bool
	}{
		{"长期有效", 365 * 24 * time.Hour, false, false},
		{"即将过期", 10 * 24 * time.Hour, true, false},
		{"已经过期", -time.Hour, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, f := newCertStatusNodeServer(t, dirtest.Epoch.Add(tc.delta))
			st := srv.CertificateStatus(f.Now).Node
			if !st.Available || st.Reason != "" {
				t.Fatalf("节点证书应可用：%+v", st)
			}
			if st.Prefix != "A" || st.Serial == 0 {
				t.Errorf("前缀/序号不对：%+v", st)
			}
			parsed, err := time.Parse(time.RFC3339, st.NotAfter)
			if err != nil {
				t.Fatalf("NotAfter %q 不是 RFC 3339：%v", st.NotAfter, err)
			}
			if !parsed.Equal(dirtest.Epoch.Add(tc.delta).UTC().Truncate(time.Second)) {
				t.Errorf("到期时间 = %s", parsed)
			}
			if st.ExpiringSoon != tc.wantSoon || st.Expired != tc.wantExpired {
				t.Errorf("即将过期/已过期 = %v/%v，want %v/%v", st.ExpiringSoon, st.Expired, tc.wantSoon, tc.wantExpired)
			}
			// 节点证书只报列表里的身份，不重复报本机 TLS 指纹。
			if st.Fingerprint != "" || len(st.SANs) != 0 {
				t.Errorf("节点证书不该带 TLS 指纹/SAN：%+v", st)
			}
		})
	}
}

// TestCertificateStatusNodeUnavailable 未开节点模式时给固定原因，不带前缀。
func TestCertificateStatusNodeUnavailable(t *testing.T) {
	srv := newCertStatusRelay(t, "", "", false)
	st := srv.CertificateStatus(time.Now()).Node
	if st.Available || st.Reason != relayext.CertReasonNoNodeMode {
		t.Fatalf("未开节点模式：%+v", st)
	}
	if st.Prefix != "" || st.Serial != 0 {
		t.Errorf("不可用时不应带前缀/序号：%+v", st)
	}
}

// TestNodeCertPrefixTruncates 前缀只取第一个字符：多字符输入不能切出半个 UTF-8 序列。
func TestNodeCertPrefixTruncates(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"A", "A"},
		{"ABC", "A"},
		{"", ""},
		{"中文", "中"},
	} {
		if got := nodeCertPrefix(tc.in); got != tc.want {
			t.Errorf("nodeCertPrefix(%q) = %q，want %q", tc.in, got, tc.want)
		}
	}
}
