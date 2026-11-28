package extapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"unicode/utf8"

	"github.com/remote-assist/tool/internal/logger"
	"github.com/remote-assist/tool/internal/relay"
	"github.com/remote-assist/tool/pkg/relayext"
)

// 写操作（黑名单处置、暂停 / 恢复 join）共用的请求体解析、错误映射与 ext_request 审计
// （方案 §4.1、§4.2）。

// maxActionBodyBytes 是写操作请求体的上限：与原来 Web API 处置请求体的上限相同（4 KiB），
// 超出 413。鉴权中间件另有整体上限（MaxBodyBytes）。
const maxActionBodyBytes = 4 << 10

// msgInternal 是非 *relay.ExtError 的意外错误的固定文本（不把内部细节透露给调用方）。
const msgInternal = "internal error"

// errExtraBody 表示请求体在第一个 JSON 值之后还有别的内容。
var errExtraBody = errors.New("extra data after request body")

// decodeStrict 严格解析请求体到 v：未知字段拒绝、只允许一个 JSON 值；超过 limit 字节返回
// *http.MaxBytesError。失败时 v 的内容不可信。
func decodeStrict(body io.Reader, limit int64, v any) error {
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return err
	}
	if int64(len(data)) > limit {
		return &http.MaxBytesError{Limit: limit}
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errExtraBody
	}
	return nil
}

// writeBodyError 写请求体解析失败的响应并返回状态码：超限 413，其余 400；error 字符串与
// 原来的 Web API 相同。
func writeBodyError(w http.ResponseWriter, err error) int {
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		writeError(w, http.StatusRequestEntityTooLarge, relayext.CodeInvalidArgument, msgBodyTooLarge)
		return http.StatusRequestEntityTooLarge
	}
	writeError(w, http.StatusBadRequest, relayext.CodeInvalidArgument, msgInvalidBody)
	return http.StatusBadRequest
}

// writeBackendError 把 relay 返回的错误写成错误响应并返回状态码：*relay.ExtError 原样
// 映射，其他错误按 500 internal。
func writeBackendError(w http.ResponseWriter, err error) int {
	var ee *relay.ExtError
	if errors.As(err, &ee) {
		writeError(w, ee.Status, ee.Code, ee.Msg)
		return ee.Status
	}
	writeError(w, http.StatusInternalServerError, relayext.CodeInternal, msgInternal)
	return http.StatusInternalServerError
}

// auditRecord 是一条 ext_request 审计（方案 §4.1）：操作、操作人、目标 IP、结果状态码。
type auditRecord struct {
	Op     string // 如 blocklist.ban、joins.pause
	Actor  string // 请求里的 actor；没有或请求体解析失败时为空
	IP     string // 请求里的目标 IP（原样）；没有时为空
	Status int    // 响应状态码
}

// auditFieldMax 是审计里 actor 与 ip 的字节上限：被拒的请求里它们可能是任意长的原值。
const auditFieldMax = 64

// auditLog 是审计的写出口，与 relay 其他审计共用 internal/logger（测试替换）。
var auditLog = logger.Log

// writeAudit 写一条 ext_request 审计：source=ext；结果是 4xx/5xx 时用 WARN。
func writeAudit(rec auditRecord) {
	level := logger.AuditLevelInfo
	if rec.Status >= http.StatusBadRequest {
		level = logger.AuditLevelWarn
	}
	details := map[string]interface{}{
		"op":     rec.Op,
		"actor":  truncateUTF8(rec.Actor, auditFieldMax),
		"status": rec.Status,
		"source": "ext",
	}
	if rec.IP != "" {
		details["ip"] = truncateUTF8(rec.IP, auditFieldMax)
	}
	auditLog(level, "ext_request", "ext request", details)
}

// truncateUTF8 把 s 截到至多 n 字节，不切断多字节字符。
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
