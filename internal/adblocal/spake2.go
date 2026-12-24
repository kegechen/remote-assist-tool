package adblocal

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"

	"golang.org/x/crypto/hkdf"
)

// 本文件严格对齐 BoringSSL crypto/curve25519/spake25519.cc 与 AOSP adb pairing_auth：
// - 曲线：Ed25519（-x^2 + y^2 = 1 + d*x^2*y^2 mod p，p = 2^255 - 19）
// - 盲化点 M / N：BoringSSL 预计算常量点
// - 密码标量：SHA-512(password) mod L 后按 BoringSSL password_scalar_hack 补齐 L/2L/4L 使其成为 8 的倍数
// - 密钥派生：SHA-512 长度前缀转录 -> HKDF-SHA256("adb pairing_auth aes-128-gcm key") -> AES-128-GCM

var (
	edP     *big.Int // 2^255 - 19
	edL     *big.Int // 2^252 + 27742317777372353535851937790883648493
	edD     *big.Int // -121665 / 121666 mod p
	ed2D    *big.Int // 2 * d mod p
	edSqrtM *big.Int // sqrt(-1) = 2^((p-1)/4) mod p
	edP38   *big.Int // (p + 3) / 8

	edBaseG *edPoint
	spakeM  *edPoint
	spakeN  *edPoint
)

const (
	spakeMHex = "5ada7e4bf6ddd9adb6626d32131c6b5c51a1e347a3478f53cfcf441b88eed12e"
	spakeNHex = "10e3df0ae37d8e7a99b5fe74b44672103dbddcbd06af680d71329a11693bc778"

	pairingClientName = "adb pair client\x00"
	pairingServerName = "adb pair server\x00"
	pairingHKDFInfo   = "adb pairing_auth aes-128-gcm key"
)

func init() {
	edP = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 255), big.NewInt(19))
	edL, _ = new(big.Int).SetString("7237005577332262213973186563042994240857116359379907606001950938285454250989", 10)

	// d = -121665 * inv(121666) mod p
	num := new(big.Int).Mod(big.NewInt(-121665), edP)
	denInv := new(big.Int).ModInverse(big.NewInt(121666), edP)
	edD = modMul(num, denInv)
	ed2D = modAdd(edD, edD)

	// sqrt(-1) = 2^((p-1)/4) mod p
	expSqrtM := new(big.Int).Rsh(new(big.Int).Sub(edP, big.NewInt(1)), 2)
	edSqrtM = new(big.Int).Exp(big.NewInt(2), expSqrtM, edP)

	// (p + 3) / 8
	edP38 = new(big.Int).Rsh(new(big.Int).Add(edP, big.NewInt(3)), 3)

	// 标准 RFC 8032 基点 G: y = 4/5 mod p, x > 0 且为偶数
	gy := modMul(big.NewInt(4), new(big.Int).ModInverse(big.NewInt(5), edP))
	gx, ok := recoverEdX(gy, 0)
	if !ok {
		panic("adblocal: failed to initialize Ed25519 base point")
	}
	edBaseG = newEdPoint(gx, gy)

	mBytes, _ := hex.DecodeString(spakeMHex)
	nBytes, _ := hex.DecodeString(spakeNHex)
	var err error
	spakeM, err = decodeEdPoint(mBytes)
	if err != nil {
		panic("adblocal: failed to decode SPAKE2 M point: " + err.Error())
	}
	spakeN, err = decodeEdPoint(nBytes)
	if err != nil {
		panic("adblocal: failed to decode SPAKE2 N point: " + err.Error())
	}
}

// edPoint 表示 Ed25519 扩展扭曲爱德华坐标 (X:Y:Z:T)，满足 x=X/Z, y=Y/Z, x*y=T/Z。
type edPoint struct {
	X, Y, Z, T *big.Int
}

func edIdentity() *edPoint {
	return &edPoint{
		X: big.NewInt(0),
		Y: big.NewInt(1),
		Z: big.NewInt(1),
		T: big.NewInt(0),
	}
}

func newEdPoint(x, y *big.Int) *edPoint {
	xm := modP(x)
	ym := modP(y)
	return &edPoint{
		X: xm,
		Y: ym,
		Z: big.NewInt(1),
		T: modMul(xm, ym),
	}
}

func modP(a *big.Int) *big.Int {
	r := new(big.Int).Mod(a, edP)
	if r.Sign() < 0 {
		r.Add(r, edP)
	}
	return r
}

func modAdd(a, b *big.Int) *big.Int {
	r := new(big.Int).Add(a, b)
	if r.Cmp(edP) >= 0 {
		r.Sub(r, edP)
	}
	return r
}

func modSub(a, b *big.Int) *big.Int {
	r := new(big.Int).Sub(a, b)
	if r.Sign() < 0 {
		r.Add(r, edP)
	}
	return r
}

func modMul(a, b *big.Int) *big.Int {
	r := new(big.Int).Mul(a, b)
	return r.Mod(r, edP)
}

// edAdd 按 RFC 8032 Section 5.1.4 统一完整加法公式计算 P + Q（对扭曲爱德华曲线 a=-1 恒成立）。
func edAdd(p, q *edPoint) *edPoint {
	a := modMul(modSub(p.Y, p.X), modSub(q.Y, q.X))
	b := modMul(modAdd(p.Y, p.X), modAdd(q.Y, q.X))
	c := modMul(modMul(p.T, ed2D), q.T)
	d := modMul(modAdd(p.Z, p.Z), q.Z)
	e := modSub(b, a)
	f := modSub(d, c)
	g := modAdd(d, c)
	h := modAdd(b, a)
	return &edPoint{
		X: modMul(e, f),
		Y: modMul(g, h),
		Z: modMul(f, g),
		T: modMul(e, h),
	}
}

func edNeg(p *edPoint) *edPoint {
	return &edPoint{
		X: modSub(big.NewInt(0), p.X),
		Y: new(big.Int).Set(p.Y),
		Z: new(big.Int).Set(p.Z),
		T: modSub(big.NewInt(0), p.T),
	}
}

func edSub(p, q *edPoint) *edPoint {
	return edAdd(p, edNeg(q))
}

// edScalarMult 计算 k * P（支持任意非负标量，包含 BoringSSL < 8*L 的未约简标量）。
func edScalarMult(p *edPoint, k *big.Int) *edPoint {
	res := edIdentity()
	addend := &edPoint{
		X: new(big.Int).Set(p.X),
		Y: new(big.Int).Set(p.Y),
		Z: new(big.Int).Set(p.Z),
		T: new(big.Int).Set(p.T),
	}
	for i := 0; i < k.BitLen(); i++ {
		if k.Bit(i) == 1 {
			res = edAdd(res, addend)
		}
		addend = edAdd(addend, addend)
	}
	return res
}

func (p *edPoint) affine() (x, y *big.Int) {
	zInv := new(big.Int).ModInverse(p.Z, edP)
	return modMul(p.X, zInv), modMul(p.Y, zInv)
}

func (p *edPoint) encode() [32]byte {
	x, y := p.affine()
	var out [32]byte
	yBytes := y.Bytes() // big-endian
	for i := 0; i < len(yBytes); i++ {
		out[i] = yBytes[len(yBytes)-1-i]
	}
	if x.Bit(0) == 1 {
		out[31] |= 0x80
	}
	return out
}

func recoverEdX(y *big.Int, signBit uint) (*big.Int, bool) {
	if y.Sign() < 0 || y.Cmp(edP) >= 0 {
		return nil, false
	}
	y2 := modMul(y, y)
	u := modSub(y2, big.NewInt(1))          // y^2 - 1
	v := modAdd(modMul(edD, y2), big.NewInt(1)) // d*y^2 + 1
	vInv := new(big.Int).ModInverse(v, edP)
	if vInv == nil {
		return nil, false
	}
	x2 := modMul(u, vInv)
	if x2.Sign() == 0 {
		if signBit == 1 {
			return nil, false
		}
		return big.NewInt(0), true
	}
	x := new(big.Int).Exp(x2, edP38, edP)
	if modMul(x, x).Cmp(x2) != 0 {
		x = modMul(x, edSqrtM)
		if modMul(x, x).Cmp(x2) != 0 {
			return nil, false
		}
	}
	if x.Bit(0) != signBit {
		x = modSub(big.NewInt(0), x)
	}
	return x, true
}

func decodeEdPoint(in []byte) (*edPoint, error) {
	if len(in) != 32 {
		return nil, errors.New("adblocal: invalid ed25519 point length")
	}
	var le [32]byte
	copy(le[:], in)
	signBit := uint((le[31] >> 7) & 1)
	le[31] &= 0x7f
	// little-endian -> big-endian for big.Int.SetBytes
	var be [32]byte
	for i := 0; i < 32; i++ {
		be[i] = le[31-i]
	}
	y := new(big.Int).SetBytes(be[:])
	x, ok := recoverEdX(y, signBit)
	if !ok {
		return nil, errors.New("adblocal: point is not on Ed25519 curve")
	}
	return newEdPoint(x, y), nil
}

// bytesLEToBigInt 将小端字节数组转为非负 big.Int（对齐 BoringSSL x25519_sc_reduce 输入格式）。
func bytesLEToBigInt(le []byte) *big.Int {
	be := make([]byte, len(le))
	for i := 0; i < len(le); i++ {
		be[i] = le[len(le)-1-i]
	}
	return new(big.Int).SetBytes(be)
}

// computeBoringSSLPasswordScalar 复现 BoringSSL spake25519.cc:383-432 的密码标量与余因子清零逻辑。
func computeBoringSSLPasswordScalar(password []byte) (pwHash [64]byte, pwScalar *big.Int) {
	pwHash = sha512.Sum512(password)
	s := bytesLEToBigInt(pwHash[:])
	s.Mod(s, edL)

	// 依次按最低 3 bit 条件加 L、2*L、4*L，使 s 成为 8 的倍数且仍满足 s < 8*L < 2^256。
	order := new(big.Int).Set(edL)
	if s.Bit(0) == 1 {
		s.Add(s, order)
	}
	order.Lsh(order, 1) // 2 * L
	if s.Bit(1) == 1 {
		s.Add(s, order)
	}
	order.Lsh(order, 1) // 4 * L
	if s.Bit(2) == 1 {
		s.Add(s, order)
	}
	return pwHash, s
}

type spake2Role int

const (
	spake2RoleAlice spake2Role = iota
	spake2RoleBob
)

type spake2Context struct {
	role           spake2Role
	myName         []byte
	theirName      []byte
	privateScalar  *big.Int
	passwordHash   [64]byte
	passwordScalar *big.Int
	myMsg          [32]byte
}

func newSpake2Context(role spake2Role, myName, theirName, password []byte) (*spake2Context, error) {
	var privRand [64]byte
	if _, err := io.ReadFull(rand.Reader, privRand[:]); err != nil {
		return nil, fmt.Errorf("adblocal: rand spake2 key: %w", err)
	}
	return newSpake2ContextWithRand(role, myName, theirName, password, privRand)
}

func newSpake2ContextWithRand(role spake2Role, myName, theirName, password []byte, privRand [64]byte) (*spake2Context, error) {
	priv := bytesLEToBigInt(privRand[:])
	priv.Mod(priv, edL)
	// left_shift_3：乘以余因子 8
	priv.Lsh(priv, 3)

	pwHash, pwScalar := computeBoringSSLPasswordScalar(password)

	P := edScalarMult(edBaseG, priv)
	blindBase := spakeM
	if role == spake2RoleBob {
		blindBase = spakeN
	}
	mask := edScalarMult(blindBase, pwScalar)
	pStar := edAdd(P, mask)

	ctx := &spake2Context{
		role:           role,
		myName:         append([]byte(nil), myName...),
		theirName:      append([]byte(nil), theirName...),
		privateScalar:  priv,
		passwordHash:   pwHash,
		passwordScalar: pwScalar,
		myMsg:          pStar.encode(),
	}
	return ctx, nil
}

func (c *spake2Context) message() []byte {
	out := make([]byte, 32)
	copy(out, c.myMsg[:])
	return out
}

func (c *spake2Context) processMsg(theirMsg []byte) ([]byte, error) {
	if len(theirMsg) != 32 {
		return nil, fmt.Errorf("adblocal: invalid peer spake2 msg length %d", len(theirMsg))
	}
	qStar, err := decodeEdPoint(theirMsg)
	if err != nil {
		return nil, err
	}
	peerBase := spakeN
	if c.role == spake2RoleBob {
		peerBase = spakeM
	}
	peerMask := edScalarMult(peerBase, c.passwordScalar)
	Q := edSub(qStar, peerMask)
	dhShared := edScalarMult(Q, c.privateScalar).encode()

	h := sha512.New()
	writeLenPrefixed := func(b []byte) {
		var lenLE [8]byte
		binary.LittleEndian.PutUint64(lenLE[:], uint64(len(b)))
		_, _ = h.Write(lenLE[:])
		_, _ = h.Write(b)
	}
	if c.role == spake2RoleAlice {
		writeLenPrefixed(c.myName)
		writeLenPrefixed(c.theirName)
		writeLenPrefixed(c.myMsg[:])
		writeLenPrefixed(theirMsg)
	} else {
		writeLenPrefixed(c.theirName)
		writeLenPrefixed(c.myName)
		writeLenPrefixed(theirMsg)
		writeLenPrefixed(c.myMsg[:])
	}
	writeLenPrefixed(dhShared[:])
	writeLenPrefixed(c.passwordHash[:])

	return h.Sum(nil), nil
}

// pairingCipher 封装配对后段的 HKDF-SHA256 + AES-128-GCM 顺序序号加解密。
type pairingCipher struct {
	aead   cipher.AEAD
	encSeq uint64
	decSeq uint64
}

func newPairingCipher(spakeKeyMaterial []byte) (*pairingCipher, error) {
	r := hkdf.New(sha256.New, spakeKeyMaterial, nil, []byte(pairingHKDFInfo))
	var aesKey [16]byte
	if _, err := io.ReadFull(r, aesKey[:]); err != nil {
		return nil, fmt.Errorf("adblocal: hkdf derive key: %w", err)
	}
	blk, err := aes.NewCipher(aesKey[:])
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	return &pairingCipher{aead: aead}, nil
}

func (c *pairingCipher) encrypt(plain []byte) []byte {
	var nonce [12]byte
	binary.LittleEndian.PutUint64(nonce[:8], c.encSeq)
	c.encSeq++
	return c.aead.Seal(nil, nonce[:], plain, nil)
}

func (c *pairingCipher) decrypt(ciphertext []byte) ([]byte, error) {
	var nonce [12]byte
	binary.LittleEndian.PutUint64(nonce[:8], c.decSeq)
	c.decSeq++
	return c.aead.Open(nil, nonce[:], ciphertext, nil)
}
