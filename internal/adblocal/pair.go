package adblocal

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

const (
	pairingHeaderVersion    = 1
	pairingHeaderSize       = 6
	pairingPacketSpake2Msg  = 0
	pairingPacketPeerInfo   = 1
	pairingPeerInfoSize     = 8192
	pairingMaxPayloadSize   = pairingPeerInfoSize * 2
	pairingPeerTypeRSAPub   = 0
	pairingExportedKeyLabel = "adb-label\x00"
	pairingExportedKeySize  = 64
	defaultPairTimeout      = 15 * time.Second
)

// PairResult 保存 Android 11+ 无线调试配对成功后的对端 GUID 信息。
type PairResult struct {
	PeerGUID string `json:"peer_guid,omitempty"`
}

// Pair 执行 Android 11+ 无线调试 6 位配对码握手（对应系统「使用配对码配对设备」暴露的端口）。
func Pair(ctx context.Context, host string, port int, pairingCode string, key *Key) (*PairResult, error) {
	if key == nil {
		return nil, errors.New("adblocal: nil adb key")
	}
	code := strings.TrimSpace(pairingCode)
	if code == "" {
		return nil, errors.New("adblocal: 配对码不能为空")
	}
	if port <= 0 || port > 65535 {
		return nil, fmt.Errorf("adblocal: 无效的配对端口 %d", port)
	}
	if strings.TrimSpace(host) == "" {
		host = "127.0.0.1"
	}

	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultPairTimeout)
		defer cancel()
	}

	addr := net.JoinHostPort(host, strconv.Itoa(port))
	var d net.Dialer
	rawConn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("adblocal: 连接无线调试配对端口 %s 失败: %w", addr, err)
	}
	defer rawConn.Close()

	if dl, ok := ctx.Deadline(); ok {
		_ = rawConn.SetDeadline(dl)
	}

	tlsConn := tls.Client(rawConn, key.ClientTLSConfig())
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		return nil, fmt.Errorf("adblocal: 配对 TLS 1.3 握手失败: %w", err)
	}

	state := tlsConn.ConnectionState()
	exported, err := state.ExportKeyingMaterial(pairingExportedKeyLabel, nil, pairingExportedKeySize)
	if err != nil {
		return nil, fmt.Errorf("adblocal: 导出 TLS 密钥材料失败: %w", err)
	}

	password := make([]byte, len(code)+len(exported))
	copy(password, code)
	copy(password[len(code):], exported)

	spake, err := newSpake2Context(spake2RoleAlice, []byte(pairingClientName), []byte(pairingServerName), password)
	if err != nil {
		return nil, err
	}

	// 1. 交换 SPAKE2 公钥消息
	if err := writePairingPacket(tlsConn, pairingPacketSpake2Msg, spake.message()); err != nil {
		return nil, fmt.Errorf("adblocal: 发送 SPAKE2 消息失败: %w", err)
	}
	pktType, theirSpakeMsg, err := readPairingPacket(tlsConn)
	if err != nil {
		return nil, fmt.Errorf("adblocal: 读取对端 SPAKE2 消息失败: %w", err)
	}
	if pktType != pairingPacketSpake2Msg {
		return nil, fmt.Errorf("adblocal: 预期 SPAKE2 消息，收到类型 %d", pktType)
	}

	keyMaterial, err := spake.processMsg(theirSpakeMsg)
	if err != nil {
		return nil, fmt.Errorf("adblocal: 处理对端 SPAKE2 失败: %w", err)
	}
	pCipher, err := newPairingCipher(keyMaterial)
	if err != nil {
		return nil, err
	}

	// 2. 交换加密的 8192 字节 PeerInfo（我方发送 ADB RSA 公钥，手机返回设备 GUID）
	adbPub, err := key.ADBPublicKey()
	if err != nil {
		return nil, err
	}
	peerPlain := make([]byte, pairingPeerInfoSize)
	peerPlain[0] = pairingPeerTypeRSAPub
	copy(peerPlain[1:], adbPub)

	encPeer := pCipher.encrypt(peerPlain)
	if err := writePairingPacket(tlsConn, pairingPacketPeerInfo, encPeer); err != nil {
		return nil, fmt.Errorf("adblocal: 发送 PeerInfo 失败: %w", err)
	}

	pktType, theirEncPeer, err := readPairingPacket(tlsConn)
	if err != nil {
		return nil, fmt.Errorf("adblocal: 读取对端 PeerInfo 失败（配对码可能已过期或错误）: %w", err)
	}
	if pktType != pairingPacketPeerInfo {
		return nil, fmt.Errorf("adblocal: 预期 PeerInfo 消息，收到类型 %d", pktType)
	}

	theirPlain, err := pCipher.decrypt(theirEncPeer)
	if err != nil {
		return nil, errors.New("adblocal: 配对码校验失败，请核对 6 位配对码后重试")
	}
	if len(theirPlain) != pairingPeerInfoSize {
		return nil, fmt.Errorf("adblocal: 非法 PeerInfo 长度 %d", len(theirPlain))
	}

	guidBytes := theirPlain[1:]
	if idx := indexByteZero(guidBytes); idx >= 0 {
		guidBytes = guidBytes[:idx]
	}
	return &PairResult{PeerGUID: strings.TrimSpace(string(guidBytes))}, nil
}

func indexByteZero(b []byte) int {
	for i, c := range b {
		if c == 0 {
			return i
		}
	}
	return -1
}

func writePairingPacket(w io.Writer, pktType byte, payload []byte) error {
	var hdr [pairingHeaderSize]byte
	hdr[0] = pairingHeaderVersion
	hdr[1] = pktType
	binary.BigEndian.PutUint32(hdr[2:6], uint32(len(payload)))
	if err := writeFull(w, hdr[:]); err != nil {
		return err
	}
	return writeFull(w, payload)
}

func readPairingPacket(r io.Reader) (byte, []byte, error) {
	var hdr [pairingHeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	ver := hdr[0]
	if ver != pairingHeaderVersion {
		return 0, nil, fmt.Errorf("unsupported pairing packet version %d", ver)
	}
	pktType := hdr[1]
	if pktType != pairingPacketSpake2Msg && pktType != pairingPacketPeerInfo {
		return 0, nil, fmt.Errorf("unknown pairing packet type %d", pktType)
	}
	n := binary.BigEndian.Uint32(hdr[2:6])
	if n == 0 || n > pairingMaxPayloadSize {
		return 0, nil, fmt.Errorf("invalid pairing payload size %d", n)
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return pktType, payload, nil
}

func writeFull(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		b = b[n:]
	}
	return nil
}
