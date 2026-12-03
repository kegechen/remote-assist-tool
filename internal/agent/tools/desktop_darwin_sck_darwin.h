#ifndef RAT_DESKTOP_DARWIN_SCK_H
#define RAT_DESKTOP_DARWIN_SCK_H

#include <stdint.h>

// 从指定 displayID 的 SCStream 获取最新一帧 BGRA 像素（返回 1 表示成功，outBuf 需由调用方 free）。
// 若系统低于 macOS 12.3 或 ScreenCaptureKit 初始化/抓帧失败，返回 0，由 Go 侧无缝回落旧路径。
int rat_sck_grab(uint32_t displayID, int *outW, int *outH, int *outStride, void **outBuf);

// 停止并释放所有活跃的 SCStream（空闲回收时调用）。
void rat_sck_release_all(void);

#endif
