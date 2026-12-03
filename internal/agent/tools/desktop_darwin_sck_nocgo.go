//go:build darwin && !cgo

package tools

import "image"

// 无 cgo（例如交叉编译或 CI 默认构建）时的空桩：透明回落 CGDisplayCreateImage / screencapture 路径。
func macSCKCapture(_ uint32) (*image.RGBA, bool) {
	return nil, false
}

func macSCKReleaseAll() {}
