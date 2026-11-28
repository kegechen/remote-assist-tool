package relayext

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// 鉴权：HMAC 请求签名 + 响应签名 + 启动标识（boot）绑定，线路上不传密钥。
//
// 请求头：
//
//	Authorization: RAT-EXT-HMAC ts=<Unix 毫秒>,nonce=<32 个小写十六进制>,boot=<boot_id 或 ->,sig=<64 个小写十六进制>
//
// 其中
//
//	sig = hex(HMAC-SHA256(key, "RAT-EXT-V1\n" + 方法 + "\n" + 请求 URI + "\n" + ts + "\n" + nonce + "\n" + boot + "\n" + hex(SHA-256(请求体))))
//
// 请求 URI 是请求行里的原样字符串（路径 + 查询串，不做规范化）：服务端取 http.Request.RequestURI，
// 客户端取 url.URL.RequestURI()。四个字段顺序固定、逗号分隔、无空格，十六进制一律小写。
//
// 服务端校验顺序：格式 → 时间（|now − ts| ≤ 30 秒，墙钟）→ 签名（常数时间比较）→ boot（等于当前
// boot_id；只有 GET /v1/info 允许 boot=-）→ nonce 未在最近 90 秒出现过。前四步由 VerifyRequest 完成，
// nonce 去重由服务端在 VerifyRequest 通过之后做（只有前面都通过才记入 nonce）。
//
// 响应头（鉴权通过后的所有响应都签，含错误响应）：
//
//	X-Rat-Ext-Sig: hex(HMAC-SHA256(key, "RAT-EXT-V1-RESP\n" + 请求 nonce + "\n" + 状态码 + "\n" + hex(SHA-256(响应体))))
//
// 状态码是十进制三位数。客户端用 VerifyResponse 校验，不通过即「relay 身份校验失败」，不重试。

const (
	HeaderAuthorization = "Authorization"
	AuthScheme          = "RAT-EXT-HMAC"
	HeaderResponseSig   = "X-Rat-Ext-Sig"
	// NoBoot 是请求头里「不绑定 boot」的取值，只有 GET /v1/info 接受。
	NoBoot = "-"

	KeySize      = 32 // 密钥字节数
	NonceHexLen  = 32 // nonce：16 字节随机数的小写十六进制
	BootIDHexLen = 32 // boot_id：16 字节随机数的小写十六进制
	SigHexLen    = 64 // HMAC-SHA256 的小写十六进制

	// DefaultMaxClockSkew 是请求时间戳与服务端墙钟允许的最大偏差（两个方向都算）。
	DefaultMaxClockSkew = 30 * time.Second
	// DefaultNonceRetention 是服务端保留已用 nonce 的时长：±30 秒的窗口里同一个请求最长可在 60 秒
	// 跨度内被重放，保留 90 秒留出余量。
	DefaultNonceRetention = 90 * time.Second

	requestDomain  = "RAT-EXT-V1"
	responseDomain = "RAT-EXT-V1-RESP"
)

var (
	// ErrInvalidKey：密钥无效（零值、长度或格式不对）。绝不接受空密钥或短密钥。
	ErrInvalidKey = errors.New("relayext: invalid key")
	// ErrAuthFormat：Authorization 头（或方法、URI）格式不对。
	ErrAuthFormat = errors.New("relayext: malformed authorization")
	// ErrAuthClock：请求时间戳超出允许的时间窗（过期或来自未来）。
	ErrAuthClock = errors.New("relayext: request timestamp outside allowed window")
	// ErrAuthSignature：请求签名不对。
	ErrAuthSignature = errors.New("relayext: request signature mismatch")
	// ErrAuthBoot：签名对，但请求绑定的 boot 不是当前进程的 boot_id（服务端返回 401 boot_mismatch）。
	ErrAuthBoot = errors.New("relayext: boot mismatch")
	// ErrResponseSignature：响应签名缺失或不对，即「relay 身份校验失败」。
	ErrResponseSignature = errors.New("relayext: response signature mismatch")
)

// Key 是扩展接口的 32 字节共享密钥。零值无效。
// String / GoString 不输出内容，避免密钥被误打进日志。
type Key [KeySize]byte

func (Key) String() string   { return "relayext.Key(redacted)" }
func (Key) GoString() string { return "relayext.Key(redacted)" }

func (k Key) valid() bool { return k != Key{} }

// NewKey 用 crypto/rand 生成一个新密钥。
func NewKey() (Key, error) {
	var k Key
	if _, err := rand.Read(k[:]); err != nil {
		return Key{}, fmt.Errorf("relayext: generate key: %w", err)
	}
	if !k.valid() {
		return Key{}, ErrInvalidKey
	}
	return k, nil
}

// ParseKeyFile 解析密钥文件内容：恰好 64 个十六进制字符（大小写均可），允许结尾一个换行
// （"\n" 或 "\r\n"），解码成 32 字节；其余一律视为无效，全零也无效。
func ParseKeyFile(data []byte) (Key, error) {
	s := data
	if bytes.HasSuffix(s, []byte("\r\n")) {
		s = s[:len(s)-2]
	} else if bytes.HasSuffix(s, []byte("\n")) {
		s = s[:len(s)-1]
	}
	if len(s) != 2*KeySize {
		return Key{}, fmt.Errorf("%w: want %d hex characters", ErrInvalidKey, 2*KeySize)
	}
	var k Key
	if _, err := hex.Decode(k[:], s); err != nil {
		return Key{}, fmt.Errorf("%w: not hex", ErrInvalidKey)
	}
	if !k.valid() {
		return Key{}, fmt.Errorf("%w: all zero", ErrInvalidKey)
	}
	return k, nil
}

// EncodeKeyFile 返回密钥文件内容：64 个小写十六进制字符加换行。
func EncodeKeyFile(k Key) []byte {
	out := make([]byte, 2*KeySize+1)
	hex.Encode(out, k[:])
	out[2*KeySize] = '\n'
	return out
}

// NewNonce 生成一个请求 nonce（16 字节随机数的小写十六进制）。
func NewNonce() (string, error) { return randomHex(NonceHexLen / 2) }

// NewBootID 生成一个启动标识（16 字节随机数的小写十六进制），每次进程启动生成一次。
func NewBootID() (string, error) { return randomHex(BootIDHexLen / 2) }

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("relayext: random: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// RequestAuth 是 Authorization 头里的四个字段。
type RequestAuth struct {
	TS    int64  // Unix 毫秒（墙钟）
	Nonce string // NonceHexLen 个小写十六进制
	Boot  string // boot_id 或 NoBoot
	Sig   string // SigHexLen 个小写十六进制
}

// Header 返回 Authorization 头的值。
func (a RequestAuth) Header() string {
	return AuthScheme + " ts=" + strconv.FormatInt(a.TS, 10) + ",nonce=" + a.Nonce + ",boot=" + a.Boot + ",sig=" + a.Sig
}

// ParseAuthorization 严格解析 Authorization 头（只查格式，不验签名）。
// 格式不对时返回的错误满足 errors.Is(err, ErrAuthFormat)。
func ParseAuthorization(header string) (RequestAuth, error) {
	rest, ok := strings.CutPrefix(header, AuthScheme+" ")
	if !ok {
		return RequestAuth{}, fmt.Errorf("%w: scheme", ErrAuthFormat)
	}
	parts := strings.Split(rest, ",")
	if len(parts) != 4 {
		return RequestAuth{}, fmt.Errorf("%w: want 4 fields", ErrAuthFormat)
	}
	var vals [4]string
	for i, name := range [4]string{"ts", "nonce", "boot", "sig"} {
		v, ok := strings.CutPrefix(parts[i], name+"=")
		if !ok {
			return RequestAuth{}, fmt.Errorf("%w: field %d must be %s", ErrAuthFormat, i+1, name)
		}
		vals[i] = v
	}
	ts, ok := parseTS(vals[0])
	if !ok {
		return RequestAuth{}, fmt.Errorf("%w: ts", ErrAuthFormat)
	}
	if !isLowerHex(vals[1], NonceHexLen) {
		return RequestAuth{}, fmt.Errorf("%w: nonce", ErrAuthFormat)
	}
	if !validBoot(vals[2]) {
		return RequestAuth{}, fmt.Errorf("%w: boot", ErrAuthFormat)
	}
	if !isLowerHex(vals[3], SigHexLen) {
		return RequestAuth{}, fmt.Errorf("%w: sig", ErrAuthFormat)
	}
	return RequestAuth{TS: ts, Nonce: vals[1], Boot: vals[2], Sig: vals[3]}, nil
}

// SignRequest 用 now 的 Unix 毫秒与新生成的 nonce 给请求签名。boot 为当前已知的 boot_id，
// 或 NoBoot（只用于 GET /v1/info）。响应校验要用返回值里的 Nonce。
func SignRequest(key Key, method, uri string, body []byte, boot string, now time.Time) (RequestAuth, error) {
	if !key.valid() {
		return RequestAuth{}, ErrInvalidKey
	}
	nonce, err := NewNonce()
	if err != nil {
		return RequestAuth{}, err
	}
	return SignRequestAt(key, method, uri, body, boot, now.UnixMilli(), nonce)
}

// SignRequestAt 用给定的 ts（Unix 毫秒）与 nonce 给请求签名。nonce 必须每个请求新生成，
// 只有测试向量这类场合才自己指定。
func SignRequestAt(key Key, method, uri string, body []byte, boot string, ts int64, nonce string) (RequestAuth, error) {
	if !key.valid() {
		return RequestAuth{}, ErrInvalidKey
	}
	if !validField(method) || !validField(uri) {
		return RequestAuth{}, fmt.Errorf("%w: method or uri", ErrAuthFormat)
	}
	if ts <= 0 {
		return RequestAuth{}, fmt.Errorf("%w: ts", ErrAuthFormat)
	}
	if !isLowerHex(nonce, NonceHexLen) {
		return RequestAuth{}, fmt.Errorf("%w: nonce", ErrAuthFormat)
	}
	if !validBoot(boot) {
		return RequestAuth{}, fmt.Errorf("%w: boot", ErrAuthFormat)
	}
	sig := hex.EncodeToString(mac(key, requestStringToSign(method, uri, ts, nonce, boot, body)))
	return RequestAuth{TS: ts, Nonce: nonce, Boot: boot, Sig: sig}, nil
}

// VerifyOptions 是服务端校验请求时的上下文。
type VerifyOptions struct {
	Now          time.Time     // 墙钟（可注入）；零值时间会让所有请求因时间窗失败
	MaxClockSkew time.Duration // ≤ 0 时用 DefaultMaxClockSkew
	BootID       string        // 当前进程的 boot_id
	AllowNoBoot  bool          // 是否接受 boot=-（只有 GET /v1/info 为真）
}

// VerifyRequest 按「格式 → 时间 → 签名 → boot」的顺序校验请求，返回解析出的字段；
// nonce 去重由调用方（服务端）在本函数返回 nil 之后做。
//
// 错误分别满足 errors.Is 于 ErrInvalidKey、ErrAuthFormat、ErrAuthClock、ErrAuthSignature、
// ErrAuthBoot。前四种对外一律回 401 unauthorized；ErrAuthBoot 回 401 boot_mismatch，
// 这时签名已经通过，返回的 RequestAuth 仍然有效（服务端用其中的 Nonce 给响应签名）。
// 其他错误时返回零值 RequestAuth。
func VerifyRequest(key Key, header, method, uri string, body []byte, opt VerifyOptions) (RequestAuth, error) {
	if !key.valid() {
		return RequestAuth{}, ErrInvalidKey
	}
	auth, err := ParseAuthorization(header)
	if err != nil {
		return RequestAuth{}, err
	}
	if !validField(method) || !validField(uri) {
		return RequestAuth{}, fmt.Errorf("%w: method or uri", ErrAuthFormat)
	}

	skew := opt.MaxClockSkew
	if skew <= 0 {
		skew = DefaultMaxClockSkew
	}
	now, skewMs := opt.Now.UnixMilli(), skew.Milliseconds()
	if auth.TS < now-skewMs || auth.TS > now+skewMs {
		return RequestAuth{}, ErrAuthClock
	}

	got, err := hex.DecodeString(auth.Sig)
	if err != nil { // 格式已校验，不会发生
		return RequestAuth{}, fmt.Errorf("%w: sig", ErrAuthFormat)
	}
	if !hmac.Equal(got, mac(key, requestStringToSign(method, uri, auth.TS, auth.Nonce, auth.Boot, body))) {
		return RequestAuth{}, ErrAuthSignature
	}

	if auth.Boot == NoBoot {
		if !opt.AllowNoBoot {
			return auth, ErrAuthBoot
		}
	} else if auth.Boot != opt.BootID {
		return auth, ErrAuthBoot
	}
	return auth, nil
}

// SignResponse 给响应签名，返回 X-Rat-Ext-Sig 头的值。nonce 是请求里的 nonce，status 是 HTTP 状态码。
func SignResponse(key Key, nonce string, status int, body []byte) (string, error) {
	if !key.valid() {
		return "", ErrInvalidKey
	}
	if !isLowerHex(nonce, NonceHexLen) {
		return "", fmt.Errorf("%w: nonce", ErrAuthFormat)
	}
	if !validStatus(status) {
		return "", fmt.Errorf("relayext: invalid status %d", status)
	}
	return hex.EncodeToString(mac(key, responseStringToSign(nonce, status, body))), nil
}

// VerifyResponse 校验响应签名（常数时间比较）。sig 是 X-Rat-Ext-Sig 头的值，缺失时传空串。
// 不通过时返回的错误满足 errors.Is(err, ErrResponseSignature)；密钥无效时为 ErrInvalidKey。
func VerifyResponse(key Key, nonce string, status int, body []byte, sig string) error {
	if !key.valid() {
		return ErrInvalidKey
	}
	if !isLowerHex(nonce, NonceHexLen) || !validStatus(status) {
		return fmt.Errorf("%w: nonce or status", ErrResponseSignature)
	}
	if !isLowerHex(sig, SigHexLen) {
		return fmt.Errorf("%w: malformed", ErrResponseSignature)
	}
	got, err := hex.DecodeString(sig)
	if err != nil {
		return fmt.Errorf("%w: malformed", ErrResponseSignature)
	}
	if !hmac.Equal(got, mac(key, responseStringToSign(nonce, status, body))) {
		return ErrResponseSignature
	}
	return nil
}

func requestStringToSign(method, uri string, ts int64, nonce, boot string, body []byte) string {
	return requestDomain + "\n" + method + "\n" + uri + "\n" + strconv.FormatInt(ts, 10) + "\n" +
		nonce + "\n" + boot + "\n" + bodyHash(body)
}

func responseStringToSign(nonce string, status int, body []byte) string {
	return responseDomain + "\n" + nonce + "\n" + strconv.Itoa(status) + "\n" + bodyHash(body)
}

func bodyHash(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func mac(key Key, msg string) []byte {
	m := hmac.New(sha256.New, key[:])
	m.Write([]byte(msg))
	return m.Sum(nil)
}

// parseTS 只接受规范的十进制正整数（无符号、无前导零），保证待签字符串里的 ts 与头里的原文一致。
func parseTS(s string) (int64, bool) {
	if s == "" || len(s) > 19 || s[0] == '0' {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v <= 0 {
		return 0, false
	}
	return v, true
}

func isLowerHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func validBoot(s string) bool { return s == NoBoot || isLowerHex(s, BootIDHexLen) }

// validField 要求方法与 URI 非空且不含换行：待签字符串以换行分隔字段，含换行会产生歧义。
func validField(s string) bool { return s != "" && !strings.ContainsAny(s, "\r\n") }

func validStatus(status int) bool { return status >= 100 && status <= 999 }
