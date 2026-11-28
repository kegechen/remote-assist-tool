package relayext

import (
	"errors"
	"strconv"
)

// ErrBootChanged 表示 relay 已经换了进程（请求钉住的 boot 不是当前的 boot_id，relay 返回
// 401 boot_mismatch）。钉住 boot 的调用直接返回它、不自动刷新重试。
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
