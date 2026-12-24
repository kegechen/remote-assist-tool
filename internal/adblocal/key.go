// Package adblocal 实现纯 Go 内嵌 Android 11+ 无线调试（Wireless Debugging）自连 ADB 客户端：
// 支持 BoringSSL 兼容的 Ed25519 SPAKE2 配对协议（_adb-tls-pairing._tcp）、
// TLS 1.3 A_STLS 与传统 A_AUTH 认证连接（_adb-tls-connect._tcp / TCP 5555），
// 以及基于 shell,v2 多路复用流的 uid=2000 命令执行与真 PTY 终端。
package adblocal

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"time"
)

const (
	androidPubKeyModulusSize      = 2048 / 8
	androidPubKeyModulusSizeWords = androidPubKeyModulusSize / 4
	androidRSAPublicKeyStructSize = 524
	defaultADBKeyName             = "remote-assist@android"
)

// Key 保存持久化 RSA-2048 密钥、对应的 TLS 1.3 客户端自签证书与 Android ADB 公钥编码。
type Key struct {
	Private *rsa.PrivateKey
	TLSCert tls.Certificate
	Name    string
}

// LoadOrCreateKey 从 keyPath 读取（或首次生成并 0600 持久化）RSA-2048 ADB 密钥。
// keyPath 为空时仅在内存中生成临时密钥。
func LoadOrCreateKey(keyPath, name string) (*Key, error) {
	if name == "" {
		name = defaultADBKeyName
	}
	var priv *rsa.PrivateKey
	if keyPath != "" {
		if raw, err := os.ReadFile(keyPath); err == nil && len(raw) > 0 {
			if parsed, perr := parseRSAPrivateKeyPEM(raw); perr == nil && parsed.N.BitLen() == 2048 {
				priv = parsed
			}
		}
	}
	if priv == nil {
		var err error
		priv, err = rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			return nil, fmt.Errorf("adblocal: generate rsa key: %w", err)
		}
		if keyPath != "" {
			if err := saveRSAPrivateKeyPEM(keyPath, priv); err != nil {
				return nil, fmt.Errorf("adblocal: save rsa key: %w", err)
			}
		}
	}
	tlsCert, err := buildSelfSignedTLSCert(priv)
	if err != nil {
		return nil, fmt.Errorf("adblocal: build tls cert: %w", err)
	}
	return &Key{
		Private: priv,
		TLSCert: tlsCert,
		Name:    name,
	}, nil
}

func parseRSAPrivateKeyPEM(data []byte) (*rsa.PrivateKey, error) {
	blk, _ := pem.Decode(data)
	if blk == nil {
		return nil, errors.New("invalid pem")
	}
	if k, err := x509.ParsePKCS8PrivateKey(blk.Bytes); err == nil {
		if rk, ok := k.(*rsa.PrivateKey); ok {
			return rk, nil
		}
	}
	return x509.ParsePKCS1PrivateKey(blk.Bytes)
}

func saveRSAPrivateKeyPEM(path string, priv *rsa.PrivateKey) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return err
	}
	raw := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return os.WriteFile(path, raw, 0o600)
	}
	return nil
}

func buildSelfSignedTLSCert(priv *rsa.PrivateKey) (tls.Certificate, error) {
	now := time.Now().UTC()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "00"},
		NotBefore:    now.Add(-24 * time.Hour),
		NotAfter:     now.AddDate(10, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
	}, nil
}

// ADBPublicKey 按 AOSP libcrypto_utils/android_pubkey.c 格式编码 2048-bit RSA 公钥：
// base64(RSAPublicKey[524]) + " " + name + "\x00"。
func (k *Key) ADBPublicKey() ([]byte, error) {
	return EncodeADBPublicKey(&k.Private.PublicKey, k.Name)
}

// EncodeADBPublicKey 将 RSA-2048 公钥编码为 Android adbd 要求的二进制结构与 Base64 文本（含末尾 NUL）。
func EncodeADBPublicKey(pub *rsa.PublicKey, name string) ([]byte, error) {
	if pub == nil || pub.N == nil || pub.N.BitLen() != 2048 {
		return nil, errors.New("adblocal: rsa public key must be 2048-bit")
	}
	if name == "" {
		name = defaultADBKeyName
	}

	r32 := new(big.Int).Lsh(big.NewInt(1), 32)
	n0 := new(big.Int).Mod(pub.N, r32)
	n0Inv := new(big.Int).ModInverse(n0, r32)
	if n0Inv == nil {
		return nil, errors.New("adblocal: invalid rsa modulus (not odd)")
	}
	// n0inv = -1 / N[0] mod 2^32
	n0Inv.Sub(r32, n0Inv)
	n0Inv.Mod(n0Inv, r32)

	// rr = (2^2048)^2 mod N
	r := new(big.Int).Lsh(big.NewInt(1), androidPubKeyModulusSize*8)
	rr := new(big.Int).Exp(r, big.NewInt(2), pub.N)

	buf := make([]byte, androidRSAPublicKeyStructSize)
	binary.LittleEndian.PutUint32(buf[0:4], androidPubKeyModulusSizeWords)
	binary.LittleEndian.PutUint32(buf[4:8], uint32(n0Inv.Uint64()))
	writeBigIntLEWords(buf[8:8+androidPubKeyModulusSize], pub.N)
	writeBigIntLEWords(buf[8+androidPubKeyModulusSize:8+2*androidPubKeyModulusSize], rr)
	binary.LittleEndian.PutUint32(buf[8+2*androidPubKeyModulusSize:androidRSAPublicKeyStructSize], uint32(pub.E))

	b64 := make([]byte, base64.StdEncoding.EncodedLen(len(buf)))
	base64.StdEncoding.Encode(b64, buf)

	suffix := " " + name + "\x00"
	out := make([]byte, len(b64)+len(suffix))
	copy(out, b64)
	copy(out[len(b64):], suffix)
	return out, nil
}

func writeBigIntLEWords(dst []byte, v *big.Int) {
	r32 := new(big.Int).Lsh(big.NewInt(1), 32)
	tmp := new(big.Int).Set(v)
	rem := new(big.Int)
	for i := 0; i < androidPubKeyModulusSizeWords; i++ {
		tmp.QuoRem(tmp, r32, rem)
		binary.LittleEndian.PutUint32(dst[i*4:(i+1)*4], uint32(rem.Uint64()))
	}
}

// SignToken 对 A_AUTH 阶段 adbd 下发的 20 字节随机 token 进行 RSA PKCS#1 v1.5 (SHA-1 DigestInfo) 签名。
func (k *Key) SignToken(token []byte) ([]byte, error) {
	if len(token) != 20 {
		return nil, fmt.Errorf("adblocal: unexpected auth token length %d", len(token))
	}
	return rsa.SignPKCS1v15(rand.Reader, k.Private, crypto.SHA1, token)
}

// ClientTLSConfig 构建用于 Android 11+ 无线调试配对与 A_STLS 连接的 TLS 1.3 配置。
func (k *Key) ClientTLSConfig() *tls.Config {
	cert := k.TLSCert
	return &tls.Config{
		MinVersion:         tls.VersionTLS13,
		MaxVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true,
		Certificates:       []tls.Certificate{cert},
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return &cert, nil
		},
	}
}
