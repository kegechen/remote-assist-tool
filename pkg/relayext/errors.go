package relayext

import (
	"errors"
	"strconv"
)

// ErrBootChanged 表示 relay 已经换了进程（请求钉住的 boot 不是当前的 boot_id，relay 返回
// 401 boot_mismatch）。钉住 boot 的调用直接返回它、不自动刷新重试；没钉住的调用刷新 boot
// 重试一次后仍然对不上才返回它。
var ErrBootChanged = errors.New("relayext: relay boot changed")

// ErrStaleGen 表示暂停 / 恢复 join 的代次小于 relay 已见过的最大代次（409 stale_gen），
// relay 没有改变状态。具体错误是 *StaleGenError，用 errors.Is(err, ErrStaleGen) 判断。
var ErrStaleGen = errors.New("relayext: stale joins generation")

// StaleGenError 是 409 stale_gen 对应的错误，带 relay 已见过的最大代次。
type StaleGenError struct {
	MaxGen uint64
}

func (e *StaleGenError) Error() string {
	return ErrStaleGen.Error() + " (max_gen=" + strconv.FormatUint(e.MaxGen, 10) + ")"
}

// Is 让 errors.Is(err, ErrStaleGen) 为真。
func (e *StaleGenError) Is(target error) bool { return target == ErrStaleGen }

// ErrLogReset 表示事件日志不是调用方记的那个（409 log_reset：relay 换了事件日志，或调用方
// 记的游标超出了当前日志）。具体错误是 *LogResetError，用 errors.Is(err, ErrLogReset) 判断。
var ErrLogReset = errors.New("relayext: event log reset")

// LogResetError 是 409 log_reset 对应的错误，带当前事件日志的标识与序号范围。
type LogResetError struct {
	LogID string
	First uint64
	Head  uint64
}

func (e *LogResetError) Error() string {
	return ErrLogReset.Error() + " (log_id=" + e.LogID + ", first=" + strconv.FormatUint(e.First, 10) +
		", head=" + strconv.FormatUint(e.Head, 10) + ")"
}

// Is 让 errors.Is(err, ErrLogReset) 为真。
func (e *LogResetError) Is(target error) bool { return target == ErrLogReset }

// ErrUnauthorized 表示 relay 不认这个请求的签名（401 unauthorized：密钥对不上、时钟偏差
// 超出时间窗等，relay 不区分原因）。具体错误是 *APIError，用 errors.Is(err, ErrUnauthorized)
// 判断。
var ErrUnauthorized = errors.New("relayext: unauthorized")

// APIError 是 relay 返回的其他错误响应（不含 boot_mismatch、stale_gen、log_reset，它们各有
// 专门的错误）。
type APIError struct {
	Status  int    // HTTP 状态码
	Code    string // 机器可读的错误码，取值见 Code* 常量；响应体不是 JSON 时为空
	Message string // 人可读的错误说明；响应体不是 JSON 时为截短的响应体文本
}

func (e *APIError) Error() string {
	s := "relayext: relay returned " + strconv.Itoa(e.Status)
	if e.Code != "" {
		s += " " + e.Code
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	return s
}

// Is 让 401 的 errors.Is(err, ErrUnauthorized) 为真。
func (e *APIError) Is(target error) bool { return target == ErrUnauthorized && e.Status == 401 }
