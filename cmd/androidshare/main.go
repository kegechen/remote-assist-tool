//go:build android

package main

/*
#include <stdlib.h>
#include "jni_bridge.h"
*/
import "C"

import (
	"encoding/json"
	"errors"
	"sync"
	"unsafe"

	"github.com/remote-assist/tool/internal/androidshare"
)

type jniCallbacks struct{}

func cCopyBytes(s string) (*C.uint8_t, C.int) {
	if len(s) == 0 {
		return nil, 0
	}
	b := []byte(s)
	ptr := C.CBytes(b)
	return (*C.uint8_t)(ptr), C.int(len(b))
}

func (jniCallbacks) OnEvent(eventName, dataJSON string) {
	cName, cNameLen := cCopyBytes(eventName)
	cData, cDataLen := cCopyBytes(dataJSON)
	if cName != nil {
		defer C.free(unsafe.Pointer(cName))
	}
	if cData != nil {
		defer C.free(unsafe.Pointer(cData))
	}
	C.jni_emit_event(cName, cNameLen, cData, cDataLen)
}

func (jniCallbacks) OnDesktopStreamControl(active bool, fps, maxWidth, quality int, codec string) {
	act := C.int(0)
	if active {
		act = 1
	}
	cCodec, cCodecLen := cCopyBytes(codec)
	if cCodec != nil {
		defer C.free(unsafe.Pointer(cCodec))
	}
	C.jni_desktop_stream_control(act, C.int(fps), C.int(maxWidth), C.int(quality), cCodec, cCodecLen)
}

func (jniCallbacks) OnRequestKeyframe() {
	C.jni_request_keyframe()
}

func (jniCallbacks) OnScreenCapture(maxWidth, quality int) (*androidshare.ScreenCaptureFrame, error) {
	var (
		outBuf    *C.uint8_t
		outLen    C.int
		outW      C.int
		outH      C.int
		outSW     C.int
		outSH     C.int
		outErr    *C.uint8_t
		outErrLen C.int
	)
	ok := C.jni_screen_capture(
		C.int(maxWidth), C.int(quality),
		&outBuf, &outLen, &outW, &outH, &outSW, &outSH, &outErr, &outErrLen,
	)
	if outErr != nil {
		defer C.free(unsafe.Pointer(outErr))
	}
	if outBuf != nil {
		defer C.free(unsafe.Pointer(outBuf))
	}
	if ok == 0 {
		msg := "desktop_disabled: 屏幕截图失败"
		if outErr != nil && outErrLen > 0 {
			msg = string(C.GoBytes(unsafe.Pointer(outErr), outErrLen))
		}
		return nil, errors.New(msg)
	}
	jpeg := C.GoBytes(unsafe.Pointer(outBuf), outLen)
	return &androidshare.ScreenCaptureFrame{
		JPEG:    jpeg,
		Width:   int(outW),
		Height:  int(outH),
		ScreenW: int(outSW),
		ScreenH: int(outSH),
	}, nil
}

func (jniCallbacks) OnDesktopInput(eventsJSON string, screenW, screenH int) (int, error) {
	cEvents, cEventsLen := cCopyBytes(eventsJSON)
	if cEvents != nil {
		defer C.free(unsafe.Pointer(cEvents))
	}
	var (
		outErr    *C.uint8_t
		outErrLen C.int
	)
	applied := C.jni_desktop_input(cEvents, cEventsLen, C.int(screenW), C.int(screenH), &outErr, &outErrLen)
	if outErr != nil {
		defer C.free(unsafe.Pointer(outErr))
	}
	if applied < 0 {
		msg := "input injection failed"
		if outErr != nil && outErrLen > 0 {
			msg = string(C.GoBytes(unsafe.Pointer(outErr), outErrLen))
		}
		return 0, errors.New(msg)
	}
	return int(applied), nil
}

var (
	// lifecycleMu 串行化 Start / Stop 生命周期，彻底消除并发启停导致双 Host 泄漏或孤儿运行。
	lifecycleMu sync.Mutex
	hostMu      sync.Mutex
	activeHost  *androidshare.Host
)

func writeJSONOut(v any, outPtr *unsafe.Pointer, outLen *C.int) {
	b, err := json.Marshal(v)
	if err != nil {
		b = []byte(`{"ok":false,"error":"marshal error"}`)
	}
	*outPtr = C.CBytes(b)
	*outLen = C.int(len(b))
}

//export goAndroidStart
func goAndroidStart(configUTF8 unsafe.Pointer, configLen C.int, outUTF8 *unsafe.Pointer, outLen *C.int) {
	lifecycleMu.Lock()
	defer lifecycleMu.Unlock()

	var cfg androidshare.Config
	if configUTF8 != nil && configLen > 0 {
		raw := C.GoBytes(configUTF8, configLen)
		if err := json.Unmarshal(raw, &cfg); err != nil {
			writeJSONOut(map[string]any{"ok": false, "error": err.Error()}, outUTF8, outLen)
			return
		}
	}

	hostMu.Lock()
	prev := activeHost
	activeHost = nil
	hostMu.Unlock()
	if prev != nil {
		prev.Stop()
	}

	h := androidshare.NewHost(cfg, jniCallbacks{}, nil)
	if err := h.Start(); err != nil {
		writeJSONOut(map[string]any{"ok": false, "error": err.Error()}, outUTF8, outLen)
		return
	}

	hostMu.Lock()
	activeHost = h
	hostMu.Unlock()
	writeJSONOut(map[string]any{"ok": true}, outUTF8, outLen)
}

//export goAndroidStop
func goAndroidStop() {
	lifecycleMu.Lock()
	defer lifecycleMu.Unlock()

	hostMu.Lock()
	h := activeHost
	activeHost = nil
	hostMu.Unlock()
	if h != nil {
		h.Stop()
	}
}

//export goAndroidSetPolicy
func goAndroidSetPolicy(policyUTF8 unsafe.Pointer, policyLen C.int) {
	if policyUTF8 == nil || policyLen <= 0 {
		return
	}
	raw := C.GoBytes(policyUTF8, policyLen)
	var p androidshare.Policy
	if err := json.Unmarshal(raw, &p); err != nil {
		return
	}
	hostMu.Lock()
	h := activeHost
	hostMu.Unlock()
	if h != nil {
		h.SetPolicy(p)
	}
}

//export goAndroidPushFrame
func goAndroidPushFrame(codec, flags, canvasW, canvasH, screenW, screenH C.int, data unsafe.Pointer, dataLen C.int) C.int {
	if data == nil || dataLen <= 0 {
		return 0
	}
	hostMu.Lock()
	h := activeHost
	hostMu.Unlock()
	if h == nil {
		return 0
	}
	buf := unsafe.Slice((*byte)(data), int(dataLen))
	if h.PushDesktopFrame(
		uint8(codec), uint8(flags),
		uint16(canvasW), uint16(canvasH),
		uint16(screenW), uint16(screenH),
		buf,
	) {
		return 1
	}
	return 0
}

//export goAndroidSetScreenSize
func goAndroidSetScreenSize(screenW, screenH C.int) {
	hostMu.Lock()
	h := activeHost
	hostMu.Unlock()
	if h != nil {
		h.SetScreenSize(int(screenW), int(screenH))
	}
}

//export goAndroidGetStatus
func goAndroidGetStatus(outUTF8 *unsafe.Pointer, outLen *C.int) {
	hostMu.Lock()
	h := activeHost
	hostMu.Unlock()
	if h == nil {
		writeJSONOut(androidshare.StatusSnapshot{Running: false, State: "idle"}, outUTF8, outLen)
		return
	}
	writeJSONOut(h.Status(), outUTF8, outLen)
}

func main() {}
