package relay

// 证书状态：只读地汇总本机 TLS 证书与节点证书的展示信息，供扩展接口使用。
// 这里绝不签发、续期、上传、吊销证书；读不到时只给固定原因，不带服务器路径。
// 每次调用按需读取，不缓存、不落盘、不起 goroutine。

import (
	"crypto/tls"
	"crypto/x509"
	"os"
	"time"

	"github.com/remote-assist/tool/internal/crypto"
	"github.com/remote-assist/tool/pkg/relayext"
)

// certExpiringSoon 是「即将过期」的阈值：剩余不超过 30 天。
const certExpiringSoon = 30 * 24 * time.Hour

// CertificateStatus 只读地读取证书信息；读不到时返回固定原因，不泄露文件路径。
// now 由调用方注入，便于单测覆盖过期 / 即将过期；零值取 time.Now。返回的类型就是
// 扩展接口的线上类型，relay 与外部工具共用一份定义。
func (s *Server) CertificateStatus(now time.Time) relayext.Certificates {
	if now.IsZero() {
		now = time.Now()
	}
	return relayext.Certificates{
		TLS:  readTLSCertState(s.config, now),
		Node: readNodeCertState(s, now),
	}
}

// readTLSCertState 读出 relay 实际对外出示的那张 TLS 证书的状态。
func readTLSCertState(cfg *Config, now time.Time) relayext.CertificateState {
	if !cfg.UseTLS {
		return relayext.CertificateState{Reason: relayext.CertReasonNoTLS}
	}
	if cfg.TLSCertFile == "" || cfg.TLSKeyFile == "" {
		return relayext.CertificateState{Reason: relayext.CertReasonNotSet}
	}
	if _, err := os.Stat(cfg.TLSCertFile); err != nil {
		return relayext.CertificateState{Reason: relayext.CertReasonUnreadable}
	}
	pair, err := tls.LoadX509KeyPair(cfg.TLSCertFile, cfg.TLSKeyFile)
	if err != nil || len(pair.Certificate) == 0 {
		return relayext.CertificateState{Reason: relayext.CertReasonBadFormat}
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return relayext.CertificateState{Reason: relayext.CertReasonBadFormat}
	}
	st := relayext.CertificateState{
		Available:   true,
		Fingerprint: crypto.CertFingerprint(pair.Certificate[0]),
		SANs:        certSANs(leaf),
		NotAfter:    leaf.NotAfter.UTC().Format(time.RFC3339),
		Expired:     now.After(leaf.NotAfter),
	}
	st.ExpiringSoon = !st.Expired && leaf.NotAfter.Sub(now) <= certExpiringSoon
	return st
}

// certSANs 只列 DNS / IP 两类 SAN；URI 与邮件地址不属于连接本 relay 时要核对的名字。
func certSANs(leaf *x509.Certificate) []string {
	var out []string
	for _, name := range leaf.DNSNames {
		out = append(out, "DNS:"+name)
	}
	for _, ip := range leaf.IPAddresses {
		out = append(out, "IP:"+ip.String())
	}
	return out
}

// readNodeCertState 读出节点模式下本机在列表里的节点证书状态。
func readNodeCertState(s *Server, now time.Time) relayext.NodeCertificateState {
	if s.directory == nil {
		return relayext.NodeCertificateState{CertificateState: relayext.CertificateState{Reason: relayext.CertReasonNoNodeMode}}
	}
	view := s.nodeView()
	if view.self == nil {
		return relayext.NodeCertificateState{CertificateState: relayext.CertificateState{Reason: relayext.CertReasonNodeUnknown}}
	}
	cert := view.self.NodeCert
	notAfter := time.Unix(cert.NotAfter, 0).UTC()
	st := relayext.NodeCertificateState{
		CertificateState: relayext.CertificateState{
			Available: true,
			NotAfter:  notAfter.Format(time.RFC3339),
			Expired:   now.After(notAfter),
		},
		Prefix: nodeCertPrefix(cert.Prefix),
		Serial: cert.Serial,
	}
	st.ExpiringSoon = !st.Expired && notAfter.Sub(now) <= certExpiringSoon
	return st
}

// nodeCertPrefix 只展示协助码的首位字符：节点证书的前缀按目录规则就是一个字符，
// 这里仍按 Unicode 字符截取，避免异常输入切出半个 UTF-8 序列。
func nodeCertPrefix(s string) string {
	for _, r := range s {
		return string(r)
	}
	return ""
}
