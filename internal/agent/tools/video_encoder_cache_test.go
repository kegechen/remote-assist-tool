package tools

import (
	"testing"
	"time"
)

// 试编失败不能永久缓存：上一次流刚停时 QSV 试编可能瞬时失败，永久 false 会让整个
// share 进程再也协商不上 H.265/硬件编码；超过 encoderFailTTL 后必须重新探测。
func TestEncoderUsableFailureCacheExpires(t *testing.T) {
	resetEncoderUsabilityCacheForTest()
	defer resetEncoderUsabilityCacheForTest()

	old := time.Now().Add(-2 * encoderFailTTL)
	encoderUsableMu.Lock()
	encoderUsableOK["fake_encoder"] = encoderUsableEntry{ok: false, at: old}
	encoderUsableMu.Unlock()

	// 不存在的 ffmpeg 路径：真实试编必然失败；用于确认过期后确实重新探测并刷新了时间戳。
	if encoderUsable("/definitely/not/ffmpeg.exe", "fake_encoder") {
		t.Fatal("不存在的二进制不应探测为可用")
	}
	encoderUsableMu.Lock()
	e := encoderUsableOK["fake_encoder"]
	encoderUsableMu.Unlock()
	if !e.at.After(old) {
		t.Fatal("失败缓存过期后应重新试编并刷新时间戳")
	}

	// 成功结果长期缓存：不应被过期逻辑清掉。
	fresh := time.Now().Add(-100 * encoderFailTTL)
	encoderUsableMu.Lock()
	encoderUsableOK["fake_ok"] = encoderUsableEntry{ok: true, at: fresh}
	encoderUsableMu.Unlock()
	if !encoderUsable("/definitely/not/ffmpeg.exe", "fake_ok") {
		t.Fatal("成功缓存应一直生效，不重新试编")
	}
}
