//go:build linux

package tools

import (
	"errors"
	"fmt"
	"image"
	"math"
	"os"
	"syscall"
	"time"
	"unsafe"
)

// Linux DRM dumb buffer + PRIME dmabuf（纯 Go ioctl，零 cgo）：
// 在 Mali / treeland 等合成器上，wlr-screencopy 走 wl_shm 会触发慢速读回（每帧 ~750-1200ms）；
// 改走 DRM dumb buffer + zwp_linux_dmabuf_v1 后，合成器直接渲染/拷入 dmabuf，
// 再由单线程顺序拷贝读出（~13ms），可稳定达到 25-30fps。

const (
	drmIoctlGetMagic        = 0x80046402
	drmIoctlPrimeHandleToFD = 0xC00C642D
	drmIoctlModeCreateDumb  = 0xC02064B2
	drmIoctlModeMapDumb     = 0xC01064B3
	drmIoctlModeDestroyDumb = 0xC00464B4
	dmaBufIoctlSync         = 0x40086200
	dmaBufSyncRead          = 1 << 0
	dmaBufSyncStart         = 0 << 2
	dmaBufSyncEnd           = 1 << 2
	drmCloexec              = 02000000 // O_CLOEXEC
	drmRdwr                 = 02       // O_RDWR
	drmFormatModInvalidHi   = 0x00ffffff
	drmFormatModInvalidLo   = 0xffffffff
	drmFourccXRGB8888       = 0x34325258 // 'X','R','2','4'
	drmFourccARGB8888       = 0x34325241 // 'A','R','2','4'
	drmFourccXBGR8888       = 0x34324258 // 'X','B','2','4'
	drmFourccABGR8888       = 0x34324241 // 'A','B','2','4'
)

type drmAuth struct {
	magic uint32
}

type drmModeCreateDumb struct {
	height uint32
	width  uint32
	bpp    uint32
	flags  uint32
	handle uint32
	pitch  uint32
	size   uint64
}

type drmPrimeHandle struct {
	handle uint32
	flags  uint32
	fd     int32
}

type drmModeMapDumb struct {
	handle uint32
	pad    uint32
	offset uint64
}

type drmModeDestroyDumb struct {
	handle uint32
}

type dmaBufSync struct {
	flags uint64
}

type wlDMABufSlot struct {
	drmFile *os.File
	handle  uint32
	primeFD int
	mem     []byte
	scratch []byte // 普通内存顺序拷贝缓冲（写合并内存单线程大块拷贝最快）
	wlBufID uint32
	w, h    uint32
	stride  uint32
	fourcc  uint32
}

func (s *wlDMABufSlot) close(sendDestroy func(bufID uint32)) {
	if s == nil {
		return
	}
	if s.wlBufID != 0 && sendDestroy != nil {
		sendDestroy(s.wlBufID)
		s.wlBufID = 0
	}
	if s.mem != nil {
		_ = syscall.Munmap(s.mem)
		s.mem = nil
	}
	if s.primeFD >= 0 {
		_ = syscall.Close(s.primeFD)
		s.primeFD = -1
	}
	if s.drmFile != nil {
		if s.handle != 0 {
			d := drmModeDestroyDumb{handle: s.handle}
			_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, s.drmFile.Fd(), drmIoctlModeDestroyDumb, uintptr(unsafe.Pointer(&d)))
			s.handle = 0
		}
		_ = s.drmFile.Close()
		s.drmFile = nil
	}
	s.scratch = nil
}

func drmFourccToShmFormat(fourcc uint32) (uint32, bool) {
	switch fourcc {
	case drmFourccXRGB8888:
		return wlShmFormatXRGB8888, true
	case drmFourccARGB8888:
		return wlShmFormatARGB8888, true
	case drmFourccXBGR8888:
		return wlShmFormatXBGR8888, true
	case drmFourccABGR8888:
		return wlShmFormatABGR8888, true
	default:
		return 0, false
	}
}

func (w *waylandBackend) ensureDMABufSlotLocked(display int, fourcc, fw, fh uint32) (*wlDMABufSlot, error) {
	if w.dmabufID == 0 {
		return nil, errors.New("compositor has no zwp_linux_dmabuf_v1")
	}
	if _, ok := drmFourccToShmFormat(fourcc); !ok {
		return nil, fmt.Errorf("unsupported dmabuf fourcc 0x%08x", fourcc)
	}
	if slot := w.dmaSlots[display]; slot != nil && slot.w == fw && slot.h == fh && slot.fourcc == fourcc {
		return slot, nil
	} else if slot != nil {
		slot.close(func(id uint32) { _ = w.send(wlEncodeMsg(id, 0, nil)) })
		delete(w.dmaSlots, display)
	}

	drmFile, err := os.OpenFile("/dev/dri/card0", os.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	slot := &wlDMABufSlot{drmFile: drmFile, primeFD: -1, w: fw, h: fh, fourcc: fourcc}
	ok := false
	defer func() {
		if !ok {
			slot.close(nil)
		}
	}()

	// 若合成器暴露 mali_buffer_sharing，先经 auth(op=1) 完成 DRM magic 认证（5.4 内核 PRIME 导出必需）
	if w.mbsID != 0 {
		var auth drmAuth
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, drmFile.Fd(), drmIoctlGetMagic, uintptr(unsafe.Pointer(&auth))); errno == 0 {
			if err := w.send(wlEncodeMsg(w.mbsID, 1, wlAppendUint32(nil, auth.magic))); err != nil {
				return nil, err
			}
			if err := w.roundtrip(2*time.Second, nil); err != nil {
				return nil, err
			}
		}
	}

	create := drmModeCreateDumb{width: fw, height: fh, bpp: 32}
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, drmFile.Fd(), drmIoctlModeCreateDumb, uintptr(unsafe.Pointer(&create))); errno != 0 {
		return nil, fmt.Errorf("DRM_IOCTL_MODE_CREATE_DUMB: %w", errno)
	}
	slot.handle = create.handle
	slot.stride = create.pitch
	needBytes := uint64(slot.stride) * uint64(fh)
	if fw == 0 || fh == 0 || uint64(slot.stride) < uint64(fw)*4 ||
		needBytes == 0 || needBytes > math.MaxInt32 ||
		create.size < needBytes || create.size > math.MaxInt32 {
		return nil, fmt.Errorf("invalid drm dumb buffer geometry: %dx%d pitch=%d size=%d", fw, fh, slot.stride, create.size)
	}

	prime := drmPrimeHandle{handle: create.handle, flags: drmCloexec | drmRdwr}
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, drmFile.Fd(), drmIoctlPrimeHandleToFD, uintptr(unsafe.Pointer(&prime))); errno != 0 {
		return nil, fmt.Errorf("DRM_IOCTL_PRIME_HANDLE_TO_FD: %w", errno)
	}
	slot.primeFD = int(prime.fd)

	mp := drmModeMapDumb{handle: create.handle}
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, drmFile.Fd(), drmIoctlModeMapDumb, uintptr(unsafe.Pointer(&mp))); errno != 0 {
		return nil, fmt.Errorf("DRM_IOCTL_MODE_MAP_DUMB: %w", errno)
	}
	mem, err := syscall.Mmap(int(drmFile.Fd()), int64(mp.offset), int(create.size), syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		return nil, fmt.Errorf("mmap dumb buffer: %w", err)
	}
	slot.mem = mem
	slot.scratch = make([]byte, int(needBytes))

	// zwp_linux_dmabuf_v1.create_params(op=1: params_id)
	paramsID := w.allocID()
	if err := w.send(wlEncodeMsg(w.dmabufID, 1, wlAppendUint32(nil, paramsID))); err != nil {
		return nil, err
	}
	// zwp_linux_buffer_params_v1.add(op=1: fd via SCM_RIGHTS, plane_idx=0, offset=0, stride, mod_hi, mod_lo)
	var ap []byte
	ap = wlAppendUint32(ap, 0) // plane_idx
	ap = wlAppendUint32(ap, 0) // offset
	ap = wlAppendUint32(ap, slot.stride)
	ap = wlAppendUint32(ap, drmFormatModInvalidHi)
	ap = wlAppendUint32(ap, drmFormatModInvalidLo)
	if err := w.send(wlEncodeMsg(paramsID, 1, ap), slot.primeFD); err != nil {
		return nil, err
	}
	// zwp_linux_buffer_params_v1.create_immed(op=3: buffer_id, width, height, format, flags=0)
	bufID := w.allocID()
	var cp []byte
	cp = wlAppendUint32(cp, bufID)
	cp = wlAppendInt32(cp, int32(fw))
	cp = wlAppendInt32(cp, int32(fh))
	cp = wlAppendUint32(cp, fourcc)
	cp = wlAppendUint32(cp, 0)
	if err := w.send(wlEncodeMsg(paramsID, 3, cp)); err != nil {
		return nil, err
	}
	// zwp_linux_buffer_params_v1.destroy(op=0)
	_ = w.send(wlEncodeMsg(paramsID, 0, nil))
	if err := w.roundtrip(2*time.Second, nil); err != nil {
		return nil, err
	}

	slot.wlBufID = bufID
	w.dmaSlots[display] = slot
	ok = true
	return slot, nil
}

// readoutRGBA 先单线程顺序拷贝写合并 dumb buffer 到普通内存，再并行 swizzle 转成 RGBA。
func (s *wlDMABufSlot) readoutRGBA(yInvert bool) (*image.RGBA, error) {
	shmFmt, ok := drmFourccToShmFormat(s.fourcc)
	if !ok {
		return nil, fmt.Errorf("unsupported dmabuf fourcc 0x%08x", s.fourcc)
	}
	syncArg := dmaBufSync{flags: dmaBufSyncStart | dmaBufSyncRead}
	_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, uintptr(s.primeFD), dmaBufIoctlSync, uintptr(unsafe.Pointer(&syncArg)))
	copy(s.scratch, s.mem[:len(s.scratch)])
	syncArg.flags = dmaBufSyncEnd | dmaBufSyncRead
	_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, uintptr(s.primeFD), dmaBufIoctlSync, uintptr(unsafe.Pointer(&syncArg)))

	img := image.NewRGBA(image.Rect(0, 0, int(s.w), int(s.h)))
	if err := wlShmConvertToRGBA(img, s.scratch, int(s.stride), shmFmt, yInvert); err != nil {
		return nil, err
	}
	return img, nil
}
