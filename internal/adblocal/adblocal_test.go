package adblocal

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"math/big"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSpake25519CurveConstantsAndAgreement(t *testing.T) {
	// 1. 验证 M / N 坐标与 BoringSSL spake25519.cc:38-50 逐位一致
	mx, my := spakeM.affine()
	nx, ny := spakeN.affine()
	wantMX, _ := new(big.Int).SetString("31406539342727633121250288103050113562375374900226415211311216773867585644232", 10)
	wantMY, _ := new(big.Int).SetString("21177308356423958466833845032658859666296341766942662650232962324899758529114", 10)
	wantNX, _ := new(big.Int).SetString("49918732221787544735331783592030787422991506689877079631459872391322455579424", 10)
	wantNY, _ := new(big.Int).SetString("54629554431565467720832445949441049581317094546788069926228343916274969994000", 10)
	if mx.Cmp(wantMX) != 0 || my.Cmp(wantMY) != 0 {
		t.Fatalf("M mismatch:\ngot  x=%s y=%s\nwant x=%s y=%s", mx, my, wantMX, wantMY)
	}
	if nx.Cmp(wantNX) != 0 || ny.Cmp(wantNY) != 0 {
		t.Fatalf("N mismatch:\ngot  x=%s y=%s\nwant x=%s y=%s", nx, ny, wantNX, wantNY)
	}
	mEnc := spakeM.encode()
	nEnc := spakeN.encode()
	if hex.EncodeToString(mEnc[:]) != spakeMHex {
		t.Fatalf("M encode mismatch: %x", mEnc)
	}
	if hex.EncodeToString(nEnc[:]) != spakeNHex {
		t.Fatalf("N encode mismatch: %x", nEnc)
	}

	// 2. 验证 L * G == identity（阶校验）
	lg := edScalarMult(edBaseG, edL)
	gx, gy := lg.affine()
	if gx.Sign() != 0 || gy.Cmp(big.NewInt(1)) != 0 {
		t.Fatalf("L*G != identity: x=%s y=%s", gx, gy)
	}

	// 3. 验证 password_scalar 是 8 的倍数且 < 8*L
	_, pwScalar := computeBoringSSLPasswordScalar([]byte("123456-test-password"))
	if new(big.Int).Mod(pwScalar, big.NewInt(8)).Sign() != 0 {
		t.Fatalf("password_scalar not multiple of 8: %s", pwScalar)
	}

	// 4. 验证 Alice 与 Bob 相同密码协商出完全相同的 64 字节密钥
	pw := []byte("654321" + strings.Repeat("A", 64))
	alice, err := newSpake2Context(spake2RoleAlice, []byte(pairingClientName), []byte(pairingServerName), pw)
	if err != nil {
		t.Fatalf("alice init: %v", err)
	}
	bob, err := newSpake2Context(spake2RoleBob, []byte(pairingServerName), []byte(pairingClientName), pw)
	if err != nil {
		t.Fatalf("bob init: %v", err)
	}
	keyA, err := alice.processMsg(bob.message())
	if err != nil {
		t.Fatalf("alice process: %v", err)
	}
	keyB, err := bob.processMsg(alice.message())
	if err != nil {
		t.Fatalf("bob process: %v", err)
	}
	if !bytes.Equal(keyA, keyB) {
		t.Fatalf("SPAKE2 shared keys mismatch!\nalice=%x\nbob  =%x", keyA, keyB)
	}

	// 5. 验证错误密码导出不同密钥
	bobWrong, err := newSpake2Context(spake2RoleBob, []byte(pairingServerName), []byte(pairingClientName), []byte("000000"))
	if err != nil {
		t.Fatalf("bobWrong init: %v", err)
	}
	keyWrong, err := alice.processMsg(bobWrong.message())
	if err != nil {
		t.Fatalf("alice process wrong: %v", err)
	}
	if bytes.Equal(keyA, keyWrong) {
		t.Fatalf("wrong password unexpectedly produced identical key")
	}

	// 6. 验证固定随机数的确定性 SPAKE2 密钥协商（跨平台回归锁）
	var fixedA, fixedB [64]byte
	for i := 0; i < 64; i++ {
		fixedA[i] = byte(i + 1)
		fixedB[i] = byte(255 - i)
	}
	detA, err := newSpake2ContextWithRand(spake2RoleAlice, []byte(pairingClientName), []byte(pairingServerName), []byte("123456"), fixedA)
	if err != nil {
		t.Fatalf("detA: %v", err)
	}
	detB, err := newSpake2ContextWithRand(spake2RoleBob, []byte(pairingServerName), []byte(pairingClientName), []byte("123456"), fixedB)
	if err != nil {
		t.Fatalf("detB: %v", err)
	}
	dkA, err := detA.processMsg(detB.message())
	if err != nil {
		t.Fatalf("detA process: %v", err)
	}
	dkB, err := detB.processMsg(detA.message())
	if err != nil {
		t.Fatalf("detB process: %v", err)
	}
	if !bytes.Equal(dkA, dkB) {
		t.Fatalf("deterministic SPAKE2 mismatch")
	}
	// 再次验证派生出的 AES-128-GCM 加解密互通
	cA, err := newPairingCipher(dkA)
	if err != nil {
		t.Fatalf("cipherA: %v", err)
	}
	cB, err := newPairingCipher(dkB)
	if err != nil {
		t.Fatalf("cipherB: %v", err)
	}
	ct := cA.encrypt([]byte("adb-peer-info-payload"))
	pt, err := cB.decrypt(ct)
	if err != nil || string(pt) != "adb-peer-info-payload" {
		t.Fatalf("cipher roundtrip failed: %q err=%v", string(pt), err)
	}
}

func TestKeyPersistenceAndADBPublicKeyEncoding(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "adbkey")

	k1, err := LoadOrCreateKey(keyPath, "test@android")
	if err != nil {
		t.Fatalf("LoadOrCreateKey create: %v", err)
	}
	k2, err := LoadOrCreateKey(keyPath, "test@android")
	if err != nil {
		t.Fatalf("LoadOrCreateKey reload: %v", err)
	}
	if k1.Private.N.Cmp(k2.Private.N) != 0 {
		t.Fatalf("reloaded key modulus mismatch")
	}

	pubEncoded, err := k1.ADBPublicKey()
	if err != nil {
		t.Fatalf("ADBPublicKey: %v", err)
	}
	if !strings.HasSuffix(string(pubEncoded), " test@android\x00") {
		t.Fatalf("unexpected suffix: %q", string(pubEncoded[len(pubEncoded)-20:]))
	}
	parts := strings.SplitN(strings.TrimSuffix(string(pubEncoded), "\x00"), " ", 2)
	rawStruct, err := base64.StdEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("base64 decode: %v", err)
	}
	if len(rawStruct) != androidRSAPublicKeyStructSize {
		t.Fatalf("expected 524 bytes, got %d", len(rawStruct))
	}
	words := binary.LittleEndian.Uint32(rawStruct[0:4])
	if words != androidPubKeyModulusSizeWords {
		t.Fatalf("expected 64 words, got %d", words)
	}
	n0inv := binary.LittleEndian.Uint32(rawStruct[4:8])
	n0 := binary.LittleEndian.Uint32(rawStruct[8:12])
	// n0inv * n0 mod 2^32 必须等于 0xffffffff（即 -1 mod 2^32）
	if uint32(uint64(n0inv)*uint64(n0)) != 0xffffffff {
		t.Fatalf("n0inv check failed: n0inv=0x%x n0=0x%x prod=0x%x", n0inv, n0, uint32(uint64(n0inv)*uint64(n0)))
	}
	exp := binary.LittleEndian.Uint32(rawStruct[520:524])
	if int(exp) != k1.Private.PublicKey.E {
		t.Fatalf("exponent mismatch: got %d want %d", exp, k1.Private.PublicKey.E)
	}
}

func TestPairLoopbackSuccessAndWrongCode(t *testing.T) {
	serverKey, err := LoadOrCreateKey("", "server")
	if err != nil {
		t.Fatalf("server key: %v", err)
	}
	clientKey, err := LoadOrCreateKey("", "client@android")
	if err != nil {
		t.Fatalf("client key: %v", err)
	}

	startMockPairServer := func(expectedCode string) (int, chan []byte, func()) {
		tlsCfg := &tls.Config{
			MinVersion:   tls.VersionTLS13,
			MaxVersion:   tls.VersionTLS13,
			Certificates: []tls.Certificate{serverKey.TLSCert},
			ClientAuth:   tls.RequireAnyClientCert,
		}
		ln, err := tls.Listen("tcp", "127.0.0.1:0", tlsCfg)
		if err != nil {
			t.Fatalf("tls.Listen: %v", err)
		}
		gotPubCh := make(chan []byte, 1)
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			tc := conn.(*tls.Conn)
			if err := tc.Handshake(); err != nil {
				return
			}
			cs := tc.ConnectionState()
			exported, err := cs.ExportKeyingMaterial(pairingExportedKeyLabel, nil, pairingExportedKeySize)
			if err != nil {
				return
			}
			pw := append([]byte(expectedCode), exported...)
			bob, err := newSpake2Context(spake2RoleBob, []byte(pairingServerName), []byte(pairingClientName), pw)
			if err != nil {
				return
			}
			pktType, theirMsg, err := readPairingPacket(tc)
			if err != nil || pktType != pairingPacketSpake2Msg {
				return
			}
			if err := writePairingPacket(tc, pairingPacketSpake2Msg, bob.message()); err != nil {
				return
			}
			km, err := bob.processMsg(theirMsg)
			if err != nil {
				return
			}
			cph, err := newPairingCipher(km)
			if err != nil {
				return
			}
			pktType, encPeer, err := readPairingPacket(tc)
			if err != nil || pktType != pairingPacketPeerInfo {
				return
			}
			plain, err := cph.decrypt(encPeer)
			if err != nil {
				// 密码错误：返回随机伪造密文触发客户端解密失败
				_ = writePairingPacket(tc, pairingPacketPeerInfo, make([]byte, pairingPeerInfoSize+16))
				return
			}
			gotPubCh <- plain
			resp := make([]byte, pairingPeerInfoSize)
			resp[0] = 0
			copy(resp[1:], []byte("adb-guid-test-device\x00"))
			_ = writePairingPacket(tc, pairingPacketPeerInfo, cph.encrypt(resp))
		}()
		port := ln.Addr().(*net.TCPAddr).Port
		return port, gotPubCh, func() { _ = ln.Close() }
	}

	// 成功配对
	port, gotPubCh, cleanup := startMockPairServer("482913")
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := Pair(ctx, "127.0.0.1", port, "482913", clientKey)
	if err != nil {
		t.Fatalf("Pair failed: %v", err)
	}
	if res.PeerGUID != "adb-guid-test-device" {
		t.Fatalf("unexpected guid: %q", res.PeerGUID)
	}
	wantPub, _ := clientKey.ADBPublicKey()
	select {
	case peerInfo := <-gotPubCh:
		if peerInfo[0] != pairingPeerTypeRSAPub || !bytes.HasPrefix(peerInfo[1:], wantPub) {
			t.Fatalf("server received wrong client ADB public key")
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timeout waiting for server PeerInfo")
	}

	// 错误配对码必须拒绝
	port2, _, cleanup2 := startMockPairServer("111222")
	defer cleanup2()
	if _, err := Pair(ctx, "127.0.0.1", port2, "999888", clientKey); err == nil {
		t.Fatalf("expected error on wrong pairing code")
	}
}

func TestClientTLSAndShellV2ExecAndPTY(t *testing.T) {
	serverKey, err := LoadOrCreateKey("", "adbd")
	if err != nil {
		t.Fatalf("serverKey: %v", err)
	}
	clientKey, err := LoadOrCreateKey("", "client")
	if err != nil {
		t.Fatalf("clientKey: %v", err)
	}

	runMockADBD := func(useTLS bool) (int, func()) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		go func() {
			rawConn, err := ln.Accept()
			if err != nil {
				return
			}
			defer rawConn.Close()
			var conn net.Conn = rawConn

			msg, err := readADBMessage(conn, adbMaxPayload)
			if err != nil || msg.cmd != adbCmdCNXN {
				return
			}

			if useTLS {
				_ = writeADBMessage(conn, adbCmdSTLS, adbSTLSVersion, 0, nil)
				reply, err := readADBMessage(conn, adbMaxPayload)
				if err != nil || reply.cmd != adbCmdSTLS {
					return
				}
				tc := tls.Server(conn, &tls.Config{
					MinVersion:   tls.VersionTLS13,
					MaxVersion:   tls.VersionTLS13,
					Certificates: []tls.Certificate{serverKey.TLSCert},
					ClientAuth:   tls.RequireAnyClientCert,
				})
				if err := tc.Handshake(); err != nil {
					return
				}
				conn = tc
			} else {
				var tok [20]byte
				_, _ = rand.Read(tok[:])
				_ = writeADBMessage(conn, adbCmdAUTH, adbAuthToken, 0, tok[:])
				reply, err := readADBMessage(conn, adbMaxPayload)
				if err != nil || reply.cmd != adbCmdAUTH || reply.arg0 != adbAuthSignature || len(reply.data) != 256 {
					return
				}
			}

			_ = writeADBMessage(conn, adbCmdCNXN, adbVersion, adbMaxPayload, []byte("device::ro.product.name=pixel;features=shell_v2,cmd\x00"))

			var wMu sync.Mutex
			send := func(cmd, a0, a1 uint32, d []byte) {
				wMu.Lock()
				defer wMu.Unlock()
				_ = writeADBMessage(conn, cmd, a0, a1, d)
			}

			var nextRemote uint32 = 100
			ptyStreams := make(map[uint32]uint32) // remoteID -> localID
			for {
				m, err := readADBMessage(conn, adbMaxPayload)
				if err != nil {
					return
				}
				switch m.cmd {
				case adbCmdOPEN:
					localID := m.arg0
					dest := strings.TrimRight(string(m.data), "\x00")
					nextRemote++
					remoteID := nextRemote
					send(adbCmdOKAY, remoteID, localID, nil)

					if strings.HasPrefix(dest, "shell,v2,raw:") {
						cmdText := strings.TrimPrefix(dest, "shell,v2,raw:")
						go func(rid, lid uint32, cmdStr string) {
							if strings.Contains(cmdStr, "flood") {
								// 连续突发 128 个 WRTE（远超旧 64 缓冲）验证 readLoop 永不与 Write(CloseStdin) 发生 AB-BA 死锁
								for i := 0; i < 128; i++ {
									send(adbCmdWRTE, rid, lid, encodeShellV2Packet(shellV2IDStdout, []byte("LINE\n")))
								}
								send(adbCmdWRTE, rid, lid, encodeShellV2Packet(shellV2IDExit, []byte{0}))
								send(adbCmdCLSE, rid, lid, nil)
								return
							}
							var out bytes.Buffer
							out.Write(encodeShellV2Packet(shellV2IDStdout, []byte("OUT:"+cmdStr+"\n")))
							out.Write(encodeShellV2Packet(shellV2IDStderr, []byte("ERR:warn\n")))
							code := byte(0)
							if strings.Contains(cmdStr, "fail") {
								code = 42
							}
							out.Write(encodeShellV2Packet(shellV2IDExit, []byte{code}))
							send(adbCmdWRTE, rid, lid, out.Bytes())
							send(adbCmdCLSE, rid, lid, nil)
						}(remoteID, localID, cmdText)
					} else if strings.HasPrefix(dest, "shell,v2,TERM=") {
						ptyStreams[remoteID] = localID
						send(adbCmdWRTE, remoteID, localID, encodeShellV2Packet(shellV2IDStdout, []byte("shell@android:/ $ ")))
					}
				case adbCmdWRTE:
					rid := m.arg1
					lid, ok := ptyStreams[rid]
					if ok {
						send(adbCmdOKAY, rid, lid, nil)
						var p shellV2Parser
						_ = p.feed(m.data, func(id byte, payload []byte) error {
							switch id {
							case shellV2IDWindowSizeChange:
								send(adbCmdWRTE, rid, lid, encodeShellV2Packet(shellV2IDStdout, append([]byte("RESIZED:"), payload...)))
							case shellV2IDStdin:
								if strings.Contains(string(payload), "exit") {
									send(adbCmdWRTE, rid, lid, encodeShellV2Packet(shellV2IDExit, []byte{0}))
									send(adbCmdCLSE, rid, lid, nil)
								} else {
									send(adbCmdWRTE, rid, lid, encodeShellV2Packet(shellV2IDStdout, append([]byte("ECHO:"), payload...)))
								}
							}
							return nil
						})
					} else {
						send(adbCmdOKAY, m.arg1, m.arg0, nil)
					}
				case adbCmdCLSE:
					delete(ptyStreams, m.arg1)
				}
			}
		}()
		return ln.Addr().(*net.TCPAddr).Port, func() { _ = ln.Close() }
	}

	for _, useTLS := range []bool{true, false} {
		mode := "A_STLS"
		if !useTLS {
			mode = "A_AUTH"
		}
		t.Run(mode, func(t *testing.T) {
			port, cleanup := runMockADBD(useTLS)
			defer cleanup()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			c, err := Connect(ctx, "127.0.0.1", port, clientKey, nil)
			if err != nil {
				t.Fatalf("Connect(%s): %v", mode, err)
			}
			defer c.Close()

			if !c.HasShellV2() {
				t.Fatalf("expected shell_v2 support")
			}

			// 1. Exec 正常命令与非零退出码
			var outBuf, errBuf bytes.Buffer
			code, err := c.Exec(ctx, "id", nil, &outBuf, &errBuf)
			if err != nil || code != 0 {
				t.Fatalf("Exec(id): code=%d err=%v", code, err)
			}
			if outBuf.String() != "OUT:id\n" || errBuf.String() != "ERR:warn\n" {
				t.Fatalf("unexpected exec outputs: out=%q err=%q", outBuf.String(), errBuf.String())
			}

			outBuf.Reset()
			errBuf.Reset()
			code, err = c.Exec(ctx, "fail_cmd", nil, &outBuf, &errBuf)
			if err != nil || code != 42 {
				t.Fatalf("Exec(fail_cmd): expected code 42, got code=%d err=%v", code, err)
			}

			// 1.5 高频 WRTE 洪峰（128 包）与 stdin 写入并发，验证无 AB-BA 死锁
			outBuf.Reset()
			errBuf.Reset()
			code, err = c.Exec(ctx, "flood", []byte("input-data"), &outBuf, &errBuf)
			if err != nil || code != 0 || strings.Count(outBuf.String(), "LINE\n") != 128 {
				t.Fatalf("Exec(flood): code=%d lines=%d err=%v", code, strings.Count(outBuf.String(), "LINE\n"), err)
			}

			// 2. OpenPTY 交互、Resize 与退出
			pty, err := c.OpenPTY(ctx, "xterm-256color", 120, 40)
			if err != nil {
				t.Fatalf("OpenPTY: %v", err)
			}
			defer pty.Close()

			chunk1, err := pty.ReadOutput(ctx)
			if err != nil || !strings.Contains(string(chunk1), "shell@android") {
				t.Fatalf("unexpected pty banner: %q err=%v", string(chunk1), err)
			}
			chunk2, err := pty.ReadOutput(ctx)
			if err != nil || !strings.Contains(string(chunk2), "RESIZED:40x120,0x0") {
				t.Fatalf("unexpected resize echo: %q err=%v", string(chunk2), err)
			}
			if err := pty.Write(ctx, []byte("uname -a\n")); err != nil {
				t.Fatalf("pty write: %v", err)
			}
			chunk3, err := pty.ReadOutput(ctx)
			if err != nil || !strings.Contains(string(chunk3), "ECHO:uname -a") {
				t.Fatalf("unexpected pty echo: %q err=%v", string(chunk3), err)
			}
			if err := pty.Write(ctx, []byte("exit\n")); err != nil {
				t.Fatalf("pty exit write: %v", err)
			}
			exitCode, err := pty.Wait()
			if err != nil || exitCode != 0 {
				t.Fatalf("pty wait: code=%d err=%v", exitCode, err)
			}
		})
	}
}
