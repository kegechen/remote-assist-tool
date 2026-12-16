package tools

import "testing"

// TestFrameCacheCloseDeletesFromGlobalMap 验证短生命周期桌面流退出调用 close() 后，
// 会从全局 frameCaches 注销，不会无限累积泄漏指针。
func TestFrameCacheCloseDeletesFromGlobalMap(t *testing.T) {
	fc := newFrameCache()
	if _, ok := frameCaches.Load(fc); !ok {
		t.Fatal("newFrameCache 应已登记到全局 frameCaches")
	}
	fc.close()
	if _, ok := frameCaches.Load(fc); ok {
		t.Fatal("close() 后应从全局 frameCaches 注销")
	}
	// 重复 close 与全局空闲回收并发安全
	fc.close()
	releaseAllFrameCaches()
}
