package relayext

import (
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"
)

// 测试向量：用独立实现（Python hmac / openssl dgst -hmac）按 §4.1 的定义算出后写死。
// 改动签名算法必须让这里失败。
var vectorKey = func() Key {
	var k Key
	for i := range k {
		k[i] = byte(i) // 000102…1f
	}
	return k
}()

const (
	vecBoot   = "0123456789abcdef0123456789abcdef"
	vecNonce1 = "00112233445566778899aabbccddeeff"
	vecNonce2 = "ffeeddccbbaa99887766554433221100"
	emptySHA  = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
)

type requestVector struct {
	method, uri string
	ts          int64
	nonce, boot string
	body        string
	toSign      string
	sig         string
	header      string
}

var requestVectors = []requestVector{
	{
		method: "POST", uri: "/v1/joins/pause?trace=1&a=%2F", ts: 1732770000000, nonce: vecNonce1, boot: vecBoot,
		body:   `{"message":"m","ttl_sec":180,"gen":7}`,
		toSign: "RAT-EXT-V1\nPOST\n/v1/joins/pause?trace=1&a=%2F\n1732770000000\n" + vecNonce1 + "\n" + vecBoot + "\nf58326671f9abe0b05bbe16ffa5303519b97e5bb4d79c86b1178dc7d7079321c",
		sig:    "49ac56b0479e6868894b8de8096d1bea0c16396de53e1b0c0dabbf3442bfe801",
		header: "RAT-EXT-HMAC ts=1732770000000,nonce=" + vecNonce1 + ",boot=" + vecBoot + ",sig=49ac56b0479e6868894b8de8096d1bea0c16396de53e1b0c0dabbf3442bfe801",
	},
	{
		method: "GET", uri: "/v1/info", ts: 1732770000123, nonce: vecNonce2, boot: NoBoot,
		body:   "",
		toSign: "RAT-EXT-V1\nGET\n/v1/info\n1732770000123\n" + vecNonce2 + "\n-\n" + emptySHA,
		sig:    "7b7159c82558cc4a72a6bf959d4d259838c9279e62a25a015e2a8a53911bbc50",
		header: "RAT-EXT-HMAC ts=1732770000123,nonce=" + vecNonce2 + ",boot=-,sig=7b7159c82558cc4a72a6bf959d4d259838c9279e62a25a015e2a8a53911bbc50",
	},
}

type responseVector struct {
	nonce  string
	status int
	body   string
	toSign string
	sig    string
}

var responseVectors = []responseVector{
	{vecNonce1, 200, `{"ok":true}`, "RAT-EXT-V1-RESP\n" + vecNonce1 + "\n200\n4062edaf750fb8074e7e83e0c9028c94e32468a8b6f1614774328ef045150f93",
		"aaf2da8a42a15c515843a2ee79653fbb1cd192a17b89ef53c6584b46f887c22e"},
	{vecNonce2, 401, "", "RAT-EXT-V1-RESP\n" + vecNonce2 + "\n401\n" + emptySHA,
		"40ddf1f389a84735688a649f543ee885bb3c8d135e77cc9e61b078efca8098af"},
}

func vecOpts(ts int64, boot string) VerifyOptions {
	return VerifyOptions{Now: time.UnixMilli(ts), BootID: boot}
}

func TestRequestSignatureVectors(t *testing.T) {
	for _, v := range requestVectors {
		if got := requestStringToSign(v.method, v.uri, v.ts, v.nonce, v.boot, []byte(v.body)); got != v.toSign {
			t.Errorf("%s %s 待签字符串\n得到 %q\n期望 %q", v.method, v.uri, got, v.toSign)
		}
		auth, err := SignRequestAt(vectorKey, v.method, v.uri, []byte(v.body), v.boot, v.ts, v.nonce)
		if err != nil {
			t.Fatalf("%s %s 签名: %v", v.method, v.uri, err)
		}
		if auth.Sig != v.sig {
			t.Errorf("%s %s sig = %s，期望 %s", v.method, v.uri, auth.Sig, v.sig)
		}
		if h := auth.Header(); h != v.header {
			t.Errorf("%s %s 请求头\n得到 %s\n期望 %s", v.method, v.uri, h, v.header)
		}
		opt := vecOpts(v.ts, vecBoot)
		opt.AllowNoBoot = v.boot == NoBoot
		got, err := VerifyRequest(vectorKey, v.header, v.method, v.uri, []byte(v.body), opt)
		if err != nil {
			t.Fatalf("%s %s 校验: %v", v.method, v.uri, err)
		}
		if got != auth {
			t.Errorf("校验返回 %+v，期望 %+v", got, auth)
		}
	}
}

func TestResponseSignatureVectors(t *testing.T) {
	for _, v := range responseVectors {
		if got := responseStringToSign(v.nonce, v.status, []byte(v.body)); got != v.toSign {
			t.Errorf("%d 待签字符串\n得到 %q\n期望 %q", v.status, got, v.toSign)
		}
		sig, err := SignResponse(vectorKey, v.nonce, v.status, []byte(v.body))
		if err != nil {
			t.Fatal(err)
		}
		if sig != v.sig {
			t.Errorf("%d 响应签名 = %s，期望 %s", v.status, sig, v.sig)
		}
		if err := VerifyResponse(vectorKey, v.nonce, v.status, []byte(v.body), v.sig); err != nil {
			t.Errorf("%d 响应校验: %v", v.status, err)
		}
	}
}

// flipHex 把十六进制串第 i 位换成另一个合法的小写十六进制字符。
func flipHex(s string, i int) string {
	c := byte('0')
	if s[i] == '0' {
		c = '1'
	}
	return s[:i] + string(c) + s[i+1:]
}

func TestVerifyRequestTampered(t *testing.T) {
	v := requestVectors[0]
	body := []byte(v.body)
	opt := vecOpts(v.ts, vecBoot)
	expectSig := func(name, header, method, uri string, body []byte, opt VerifyOptions) {
		t.Helper()
		if _, err := VerifyRequest(vectorKey, header, method, uri, body, opt); !errors.Is(err, ErrAuthSignature) {
			t.Errorf("%s：期望 ErrAuthSignature，得到 %v", name, err)
		}
	}
	for i := range body {
		mod := append([]byte(nil), body...)
		mod[i] ^= 0x01
		expectSig(fmt.Sprintf("请求体第 %d 字节", i), v.header, v.method, v.uri, mod, opt)
	}
	expectSig("请求体多一个字节", v.header, v.method, v.uri, append(append([]byte(nil), body...), ' '), opt)
	expectSig("请求体少一个字节", v.header, v.method, v.uri, body[:len(body)-1], opt)
	expectSig("方法", v.header, "PUT", v.uri, body, opt)
	expectSig("方法大小写", v.header, "post", v.uri, body, opt)
	expectSig("路径", v.header, v.method, "/v1/joins/resume?trace=1&a=%2F", body, opt)
	expectSig("查询串", v.header, v.method, "/v1/joins/pause?trace=2&a=%2F", body, opt)
	expectSig("查询串未转义", v.header, v.method, "/v1/joins/pause?trace=1&a=/", body, opt)
	for i := 0; i < SigHexLen; i++ {
		h := strings.Replace(v.header, "sig="+v.sig, "sig="+flipHex(v.sig, i), 1)
		expectSig(fmt.Sprintf("sig 第 %d 位", i), h, v.method, v.uri, body, opt)
	}
	// 签名覆盖 ts / nonce / boot：只改头里的这些字段（格式仍合法、时间仍在窗口内）也过不了。
	expectSig("ts+1", strings.Replace(v.header, "ts=1732770000000", "ts=1732770000001", 1), v.method, v.uri, body, opt)
	expectSig("nonce", strings.Replace(v.header, "nonce="+vecNonce1, "nonce="+vecNonce2, 1), v.method, v.uri, body, opt)
	otherBoot := "fedcba9876543210fedcba9876543210"
	h := strings.Replace(v.header, "boot="+vecBoot, "boot="+otherBoot, 1)
	expectSig("boot（服务端也是这个 boot）", h, v.method, v.uri, body, vecOpts(v.ts, otherBoot))
	other := vectorKey
	other[31] ^= 0x80
	if _, err := VerifyRequest(other, v.header, v.method, v.uri, body, opt); !errors.Is(err, ErrAuthSignature) {
		t.Errorf("换密钥：期望 ErrAuthSignature，得到 %v", err)
	}
}

func TestVerifyRequestBoot(t *testing.T) {
	v := requestVectors[0] // boot = vecBoot
	body := []byte(v.body)
	otherBoot := "fedcba9876543210fedcba9876543210"
	auth, err := VerifyRequest(vectorKey, v.header, v.method, v.uri, body, vecOpts(v.ts, otherBoot))
	if !errors.Is(err, ErrAuthBoot) {
		t.Errorf("错 boot：期望 ErrAuthBoot，得到 %v", err)
	}
	// 签名已经通过：仍返回解析结果，服务端要用其中的 nonce 给 boot_mismatch 响应签名。
	if auth.Nonce != vecNonce1 || auth.Boot != vecBoot {
		t.Errorf("ErrAuthBoot 时应返回解析结果，得到 %+v", auth)
	}
	opt := vecOpts(v.ts, otherBoot)
	opt.AllowNoBoot = true
	if _, err := VerifyRequest(vectorKey, v.header, v.method, v.uri, body, opt); !errors.Is(err, ErrAuthBoot) {
		t.Errorf("允许 boot=- 的接口上带了错 boot：期望 ErrAuthBoot，得到 %v", err)
	}

	info := requestVectors[1] // boot = "-"
	if _, err := VerifyRequest(vectorKey, info.header, info.method, info.uri, nil, vecOpts(info.ts, vecBoot)); !errors.Is(err, ErrAuthBoot) {
		t.Errorf("不允许 boot=- 的接口：期望 ErrAuthBoot，得到 %v", err)
	}
	opt = vecOpts(info.ts, vecBoot)
	opt.AllowNoBoot = true
	if _, err := VerifyRequest(vectorKey, info.header, info.method, info.uri, nil, opt); err != nil {
		t.Errorf("允许 boot=- 的接口：%v", err)
	}
}

func TestVerifyRequestClock(t *testing.T) {
	v := requestVectors[0]
	body := []byte(v.body)
	cases := []struct {
		name  string
		delta int64 // now - ts，毫秒
		skew  time.Duration
		ok    bool
	}{
		{"同一时刻", 0, 0, true},
		{"晚 30 秒（边界）", 30000, 0, true},
		{"晚 30.001 秒（过期）", 30001, 0, false},
		{"早 30 秒（边界）", -30000, 0, true},
		{"早 30.001 秒（未来）", -30001, 0, false},
		{"晚一天", 86400000, 0, false},
		{"自定义窗口 1 秒内", 1000, time.Second, true},
		{"自定义窗口 1 秒外", 1001, time.Second, false},
		{"自定义窗口 1 秒外（未来）", -1001, time.Second, false},
	}
	for _, c := range cases {
		opt := VerifyOptions{Now: time.UnixMilli(v.ts + c.delta), BootID: vecBoot, MaxClockSkew: c.skew}
		_, err := VerifyRequest(vectorKey, v.header, v.method, v.uri, body, opt)
		if c.ok && err != nil {
			t.Errorf("%s：期望通过，得到 %v", c.name, err)
		}
		if !c.ok && !errors.Is(err, ErrAuthClock) {
			t.Errorf("%s：期望 ErrAuthClock，得到 %v", c.name, err)
		}
	}
	if _, err := VerifyRequest(vectorKey, v.header, v.method, v.uri, body, VerifyOptions{BootID: vecBoot}); !errors.Is(err, ErrAuthClock) {
		t.Errorf("没给 Now（零值时间）：期望 ErrAuthClock，得到 %v", err)
	}
}

// TestVerifyRequestOrder 固定校验顺序：格式 → 时间 → 签名 → boot。
func TestVerifyRequestOrder(t *testing.T) {
	v := requestVectors[0]
	body := []byte(v.body)
	badSig := strings.Replace(v.header, "sig="+v.sig, "sig="+flipHex(v.sig, 0), 1)
	expired := VerifyOptions{Now: time.UnixMilli(v.ts + 60000), BootID: vecBoot}
	wrongBoot := vecOpts(v.ts, "fedcba9876543210fedcba9876543210")
	cases := []struct {
		name   string
		header string
		body   []byte
		opt    VerifyOptions
		want   error
	}{
		{"格式错且过期 → 格式", strings.Replace(v.header, "nonce=", "nonce=x", 1), body, expired, ErrAuthFormat},
		{"过期且签名错 → 时间", badSig, body, expired, ErrAuthClock},
		{"签名错且 boot 错 → 签名", badSig, body, wrongBoot, ErrAuthSignature},
		{"请求体错且 boot 错 → 签名", v.header, []byte("{}"), wrongBoot, ErrAuthSignature},
		{"只有 boot 错 → boot", v.header, body, wrongBoot, ErrAuthBoot},
	}
	for _, c := range cases {
		if _, err := VerifyRequest(vectorKey, c.header, v.method, v.uri, c.body, c.opt); !errors.Is(err, c.want) {
			t.Errorf("%s：得到 %v", c.name, err)
		}
	}
}

func TestParseAuthorizationFormat(t *testing.T) {
	good := requestVectors[0].header
	auth, err := ParseAuthorization(good)
	if err != nil {
		t.Fatal(err)
	}
	if auth.TS != 1732770000000 || auth.Nonce != vecNonce1 || auth.Boot != vecBoot || auth.Sig != requestVectors[0].sig {
		t.Fatalf("解析结果 %+v", auth)
	}
	if auth.Header() != good {
		t.Fatalf("Header() 与原文不同：%s", auth.Header())
	}
	sig := requestVectors[0].sig
	tail := ",nonce=" + vecNonce1 + ",boot=" + vecBoot + ",sig=" + sig
	bad := map[string]string{
		"空":           "",
		"只有方案":        "RAT-EXT-HMAC",
		"方案后无空格":      "RAT-EXT-HMACts=1" + tail,
		"方案小写":        "rat-ext-hmac ts=1732770000000" + tail,
		"其他方案":        "Bearer ts=1732770000000" + tail,
		"方案后两个空格":     "RAT-EXT-HMAC  ts=1732770000000" + tail,
		"字段间有空格":      "RAT-EXT-HMAC ts=1732770000000, nonce=" + vecNonce1 + ",boot=" + vecBoot + ",sig=" + sig,
		"结尾空格":        good + " ",
		"结尾逗号":        good + ",",
		"多一个字段":       good + ",x=1",
		"少 sig":       "RAT-EXT-HMAC ts=1732770000000,nonce=" + vecNonce1 + ",boot=" + vecBoot,
		"顺序不对":        "RAT-EXT-HMAC nonce=" + vecNonce1 + ",ts=1732770000000,boot=" + vecBoot + ",sig=" + sig,
		"重复字段":        "RAT-EXT-HMAC ts=1732770000000,ts=1732770000000,boot=" + vecBoot + ",sig=" + sig,
		"ts 为空":       "RAT-EXT-HMAC ts=" + tail,
		"ts 前导零":      "RAT-EXT-HMAC ts=01732770000000" + tail,
		"ts 为 0":      "RAT-EXT-HMAC ts=0" + tail,
		"ts 负数":       "RAT-EXT-HMAC ts=-1732770000000" + tail,
		"ts 带正号":      "RAT-EXT-HMAC ts=+1732770000000" + tail,
		"ts 非数字":      "RAT-EXT-HMAC ts=17327700000x0" + tail,
		"ts 溢出":       "RAT-EXT-HMAC ts=99999999999999999999" + tail,
		"ts 小数":       "RAT-EXT-HMAC ts=1732770000000.5" + tail,
		"nonce 31 位":  "RAT-EXT-HMAC ts=1732770000000,nonce=" + vecNonce1[:31] + ",boot=" + vecBoot + ",sig=" + sig,
		"nonce 33 位":  "RAT-EXT-HMAC ts=1732770000000,nonce=" + vecNonce1 + "0,boot=" + vecBoot + ",sig=" + sig,
		"nonce 大写":    "RAT-EXT-HMAC ts=1732770000000,nonce=" + strings.ToUpper(vecNonce1) + ",boot=" + vecBoot + ",sig=" + sig,
		"nonce 非十六进制": "RAT-EXT-HMAC ts=1732770000000,nonce=" + vecNonce1[:31] + "g,boot=" + vecBoot + ",sig=" + sig,
		"boot 为空":     "RAT-EXT-HMAC ts=1732770000000,nonce=" + vecNonce1 + ",boot=,sig=" + sig,
		"boot 31 位":   "RAT-EXT-HMAC ts=1732770000000,nonce=" + vecNonce1 + ",boot=" + vecBoot[:31] + ",sig=" + sig,
		"boot 大写":     "RAT-EXT-HMAC ts=1732770000000,nonce=" + vecNonce1 + ",boot=" + strings.ToUpper(vecBoot) + ",sig=" + sig,
		"boot 两个横线":   "RAT-EXT-HMAC ts=1732770000000,nonce=" + vecNonce1 + ",boot=--,sig=" + sig,
		"sig 63 位":    "RAT-EXT-HMAC ts=1732770000000,nonce=" + vecNonce1 + ",boot=" + vecBoot + ",sig=" + sig[:63],
		"sig 65 位":    good + "0",
		"sig 大写":      "RAT-EXT-HMAC ts=1732770000000,nonce=" + vecNonce1 + ",boot=" + vecBoot + ",sig=" + strings.ToUpper(sig),
		"sig 含换行":     strings.Replace(good, "sig="+sig, "sig="+sig[:63]+"\n", 1),
	}
	for name, h := range bad {
		if _, err := ParseAuthorization(h); !errors.Is(err, ErrAuthFormat) {
			t.Errorf("%s：期望 ErrAuthFormat，得到 %v", name, err)
		}
		// VerifyRequest 也先报格式错误（即使时间、boot 都对）。
		if _, err := VerifyRequest(vectorKey, h, "POST", "/v1/joins/pause?trace=1&a=%2F", nil, vecOpts(1732770000000, vecBoot)); !errors.Is(err, ErrAuthFormat) {
			t.Errorf("%s：VerifyRequest 期望 ErrAuthFormat，得到 %v", name, err)
		}
	}
}

func TestVerifyRequestBadMethodOrURI(t *testing.T) {
	v := requestVectors[0]
	for name, mu := range map[string][2]string{
		"空方法":          {"", v.uri},
		"空 URI":        {v.method, ""},
		"方法含换行":        {"POST\n", v.uri},
		"URI 含换行":      {v.method, v.uri + "\n"},
		"URI 含回车":      {v.method, "/v1/info\r"},
		"方法与 URI 拼接歧义": {"POST\n/v1/joins/pause?trace=1&a=%2F", ""},
	} {
		if _, err := VerifyRequest(vectorKey, v.header, mu[0], mu[1], []byte(v.body), vecOpts(v.ts, vecBoot)); !errors.Is(err, ErrAuthFormat) {
			t.Errorf("%s：VerifyRequest 期望 ErrAuthFormat，得到 %v", name, err)
		}
		if _, err := SignRequestAt(vectorKey, mu[0], mu[1], nil, vecBoot, v.ts, vecNonce1); !errors.Is(err, ErrAuthFormat) {
			t.Errorf("%s：SignRequestAt 期望 ErrAuthFormat，得到 %v", name, err)
		}
	}
}

func TestSignRequestRejectsBadFields(t *testing.T) {
	for name, c := range map[string]struct {
		ts          int64
		nonce, boot string
	}{
		"ts 为 0":   {0, vecNonce1, vecBoot},
		"ts 负数":    {-1, vecNonce1, vecBoot},
		"nonce 太短": {1, vecNonce1[:30], vecBoot},
		"nonce 大写": {1, strings.ToUpper(vecNonce1), vecBoot},
		"boot 为空":  {1, vecNonce1, ""},
		"boot 非法":  {1, vecNonce1, "boot"},
	} {
		if _, err := SignRequestAt(vectorKey, "GET", "/v1/status", nil, c.boot, c.ts, c.nonce); !errors.Is(err, ErrAuthFormat) {
			t.Errorf("%s：期望 ErrAuthFormat，得到 %v", name, err)
		}
	}
}

func TestRequestBodyEmptyVsNonEmpty(t *testing.T) {
	const ts = 1732770000000
	a1, err := SignRequestAt(vectorKey, "GET", "/v1/status", nil, vecBoot, ts, vecNonce1)
	if err != nil {
		t.Fatal(err)
	}
	a2, err := SignRequestAt(vectorKey, "GET", "/v1/status", []byte{}, vecBoot, ts, vecNonce1)
	if err != nil {
		t.Fatal(err)
	}
	if a1.Sig != a2.Sig {
		t.Fatal("nil 与空切片的请求体签名应相同")
	}
	if !strings.HasSuffix(requestStringToSign("GET", "/v1/status", ts, vecNonce1, vecBoot, nil), "\n"+emptySHA) {
		t.Fatal("空请求体按 SHA-256(\"\") 参与签名")
	}
	opt := vecOpts(ts, vecBoot)
	if _, err := VerifyRequest(vectorKey, a1.Header(), "GET", "/v1/status", nil, opt); err != nil {
		t.Fatalf("空体：%v", err)
	}
	if _, err := VerifyRequest(vectorKey, a1.Header(), "GET", "/v1/status", []byte("x"), opt); !errors.Is(err, ErrAuthSignature) {
		t.Errorf("按空体签、带非空体发：期望 ErrAuthSignature，得到 %v", err)
	}
	a3, err := SignRequestAt(vectorKey, "GET", "/v1/status", []byte("x"), vecBoot, ts, vecNonce1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyRequest(vectorKey, a3.Header(), "GET", "/v1/status", nil, opt); !errors.Is(err, ErrAuthSignature) {
		t.Errorf("按非空体签、带空体发：期望 ErrAuthSignature，得到 %v", err)
	}
}

func TestInvalidKeyRejected(t *testing.T) {
	var zero Key
	v := requestVectors[0]
	if _, err := SignRequestAt(zero, v.method, v.uri, nil, vecBoot, v.ts, vecNonce1); !errors.Is(err, ErrInvalidKey) {
		t.Errorf("SignRequestAt 零密钥：%v", err)
	}
	if _, err := SignRequest(zero, v.method, v.uri, nil, vecBoot, time.Now()); !errors.Is(err, ErrInvalidKey) {
		t.Errorf("SignRequest 零密钥：%v", err)
	}
	if _, err := VerifyRequest(zero, v.header, v.method, v.uri, []byte(v.body), vecOpts(v.ts, vecBoot)); !errors.Is(err, ErrInvalidKey) {
		t.Errorf("VerifyRequest 零密钥：%v", err)
	}
	if _, err := SignResponse(zero, vecNonce1, 200, nil); !errors.Is(err, ErrInvalidKey) {
		t.Errorf("SignResponse 零密钥：%v", err)
	}
	if err := VerifyResponse(zero, vecNonce1, 200, nil, responseVectors[0].sig); !errors.Is(err, ErrInvalidKey) {
		t.Errorf("VerifyResponse 零密钥：%v", err)
	}
}

func TestVerifyResponseTampered(t *testing.T) {
	v := responseVectors[0]
	body := []byte(v.body)
	expect := func(name string, key Key, nonce string, status int, body []byte, sig string) {
		t.Helper()
		if err := VerifyResponse(key, nonce, status, body, sig); !errors.Is(err, ErrResponseSignature) {
			t.Errorf("%s：期望 ErrResponseSignature，得到 %v", name, err)
		}
	}
	for i := range body {
		mod := append([]byte(nil), body...)
		mod[i] ^= 0x01
		expect(fmt.Sprintf("响应体第 %d 字节", i), vectorKey, v.nonce, v.status, mod, v.sig)
	}
	expect("响应体为空", vectorKey, v.nonce, v.status, nil, v.sig)
	expect("状态码", vectorKey, v.nonce, 201, body, v.sig)
	expect("nonce", vectorKey, vecNonce2, v.status, body, v.sig)
	for i := 0; i < SigHexLen; i++ {
		expect(fmt.Sprintf("sig 第 %d 位", i), vectorKey, v.nonce, v.status, body, flipHex(v.sig, i))
	}
	other := vectorKey
	other[0] ^= 0x01
	expect("换密钥", other, v.nonce, v.status, body, v.sig)
	expect("sig 为空", vectorKey, v.nonce, v.status, body, "")
	expect("sig 大写", vectorKey, v.nonce, v.status, body, strings.ToUpper(v.sig))
	expect("sig 少一位", vectorKey, v.nonce, v.status, body, v.sig[:63])
	expect("sig 多一位", vectorKey, v.nonce, v.status, body, v.sig+"0")
	expect("sig 带空格", vectorKey, v.nonce, v.status, body, " "+v.sig[1:])
	expect("nonce 格式错", vectorKey, "x", v.status, body, v.sig)
	expect("状态码越界", vectorKey, v.nonce, 2000, body, v.sig)
	if _, err := SignResponse(vectorKey, "x", 200, nil); err == nil {
		t.Error("SignResponse 应拒绝格式错的 nonce")
	}
	if _, err := SignResponse(vectorKey, vecNonce1, 99, nil); err == nil {
		t.Error("SignResponse 应拒绝越界状态码")
	}
}

func TestParseKeyFile(t *testing.T) {
	const hexKey = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	for name, data := range map[string]string{
		"恰好 64 位": hexKey,
		"结尾换行":    hexKey + "\n",
		"结尾 CRLF": hexKey + "\r\n",
		"大写十六进制":  strings.ToUpper(hexKey),
	} {
		k, err := ParseKeyFile([]byte(data))
		if err != nil {
			t.Errorf("%s：%v", name, err)
			continue
		}
		if k != vectorKey {
			t.Errorf("%s：解析结果不对", name)
		}
	}
	for name, data := range map[string]string{
		"空":         "",
		"只有换行":      "\n",
		"63 位":      hexKey[:63],
		"65 位":      hexKey + "0",
		"32 位（短密钥）": hexKey[:32],
		"非十六进制":     hexKey[:63] + "g",
		"两个换行":      hexKey + "\n\n",
		"只有回车":      hexKey + "\r",
		"前导空格":      " " + hexKey,
		"结尾空格":      hexKey + " ",
		"中间换行":      hexKey[:32] + "\n" + hexKey[32:],
		"全零":        strings.Repeat("0", 64),
		"128 位":     hexKey + hexKey,
	} {
		if _, err := ParseKeyFile([]byte(data)); !errors.Is(err, ErrInvalidKey) {
			t.Errorf("%s：期望 ErrInvalidKey，得到 %v", name, err)
		}
	}
	enc := EncodeKeyFile(vectorKey)
	if string(enc) != hexKey+"\n" {
		t.Fatalf("EncodeKeyFile = %q", enc)
	}
}

var lowerHex32 = regexp.MustCompile(`^[0-9a-f]{32}$`)

func TestRandomHelpers(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 64; i++ {
		n, err := NewNonce()
		if err != nil {
			t.Fatal(err)
		}
		if !lowerHex32.MatchString(n) {
			t.Fatalf("nonce 格式：%q", n)
		}
		if seen[n] {
			t.Fatalf("nonce 重复：%s", n)
		}
		seen[n] = true
	}
	b, err := NewBootID()
	if err != nil {
		t.Fatal(err)
	}
	if !lowerHex32.MatchString(b) {
		t.Fatalf("boot_id 格式：%q", b)
	}
	k, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	if k == (Key{}) {
		t.Fatal("NewKey 生成了零密钥")
	}
	if back, err := ParseKeyFile(EncodeKeyFile(k)); err != nil || back != k {
		t.Fatalf("密钥文件往返：%v", err)
	}

	now := time.UnixMilli(1732770000000)
	auth, err := SignRequest(vectorKey, "GET", "/v1/status", nil, b, now)
	if err != nil {
		t.Fatal(err)
	}
	if auth.TS != now.UnixMilli() || !lowerHex32.MatchString(auth.Nonce) || auth.Boot != b {
		t.Fatalf("SignRequest 结果 %+v", auth)
	}
	if _, err := VerifyRequest(vectorKey, auth.Header(), "GET", "/v1/status", nil, VerifyOptions{Now: now, BootID: b}); err != nil {
		t.Fatalf("SignRequest 的结果应能校验通过：%v", err)
	}
}

func TestKeyNotPrinted(t *testing.T) {
	full := hex.EncodeToString(vectorKey[:])
	for _, s := range []string{fmt.Sprint(vectorKey), fmt.Sprintf("%v", vectorKey), fmt.Sprintf("%+v", vectorKey), fmt.Sprintf("%#v", vectorKey), fmt.Sprintf("%s", vectorKey)} {
		if strings.Contains(s, full) || strings.Contains(s, "0x1f") || strings.Contains(s, "31]") {
			t.Errorf("密钥被打印出来了：%s", s)
		}
	}
}

func TestAuthDefaults(t *testing.T) {
	if DefaultMaxClockSkew != 30*time.Second {
		t.Errorf("DefaultMaxClockSkew = %v", DefaultMaxClockSkew)
	}
	if DefaultNonceRetention != 90*time.Second {
		t.Errorf("DefaultNonceRetention = %v", DefaultNonceRetention)
	}
	// ±30 秒的窗口里同一个请求最长可在 60 秒跨度内被重放，nonce 保留时间必须盖住它。
	if DefaultNonceRetention <= 2*DefaultMaxClockSkew {
		t.Errorf("nonce 保留 %v 不足以覆盖 2×时间窗 %v", DefaultNonceRetention, 2*DefaultMaxClockSkew)
	}
	if AuthScheme != "RAT-EXT-HMAC" || HeaderAuthorization != "Authorization" || HeaderResponseSig != "X-Rat-Ext-Sig" || NoBoot != "-" {
		t.Error("鉴权头常量被改动")
	}
	if KeySize != 32 || NonceHexLen != 32 || BootIDHexLen != 32 || SigHexLen != 64 {
		t.Error("长度常量被改动")
	}
}
