//go:build darwin && cgo

package tools

/*
#cgo LDFLAGS: -framework Foundation -framework CoreGraphics -framework CoreMedia -framework CoreVideo -weak_framework ScreenCaptureKit
#include <stdlib.h>
#include "desktop_darwin_sck_darwin.h"
*/
import "C"

import (
	"image"
	"os"
	"strings"
	"unsafe"
)

func macSCKEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("REMOTE_DESKTOP_MAC_SCK")))
	return v != "0" && v != "false" && v != "off"
}

// macSCKCapture 在 macOS 本地 cgo 构建下优先通过原生 ScreenCaptureKit (SCStream) 抓屏：
// 低延迟、支持光标、兼容 macOS 12.3–15+；不可用或被 REMOTE_DESKTOP_MAC_SCK=0 关闭时返回 false 供上层无缝回落。
func macSCKCapture(displayID uint32) (*image.RGBA, bool) {
	if !macSCKEnabled() {
		return nil, false
	}
	var w, h, stride C.int
	var buf unsafe.Pointer
	if C.rat_sck_grab(C.uint32_t(displayID), &w, &h, &stride, &buf) == 0 || buf == nil {
		return nil, false
	}
	defer C.free(buf)
	iw, ih, istride := int(w), int(h), int(stride)
	if iw <= 0 || ih <= 0 || istride < iw*4 {
		return nil, false
	}
	src := unsafe.Slice((*byte)(buf), istride*ih)
	dst := image.NewRGBA(image.Rect(0, 0, iw, ih))
	swizzleToRGBA(dst, src, istride, 2, 1, 0) // 32BGRA → RGBA
	return dst, true
}

func macSCKReleaseAll() {
	C.rat_sck_release_all()
}
