//go:build linux

package tools

import (
	"context"
	"errors"
	"fmt"
	"image"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// 纯 Go Wayland 抓屏后端（zwlr_screencopy_manager_v1 + wl_shm）：
// 无需 cgo 与 libwayland-client，直接通过 Unix socket 收发 Wayland wire 协议，
// 优先使用 copy_with_damage 返回增量脏区；适用于 wlroots / treeland 等合成器。

type wlOutputInfo struct {
	globalName uint32
	objID      uint32
	x, y       int
	w, h       int
}

type waylandBackend struct {
	mu           sync.Mutex
	conn         *net.UnixConn
	nextID       uint32
	freeIDs      []uint32 // 经 wl_display.delete_id 回收的客户端对象 ID，避免长期推流耗尽 0xfeffffff 空间
	shmID        uint32
	screencopyID uint32
	screencopyV  uint32
	dmabufID     uint32
	mbsID        uint32
	seatID       uint32
	vkbMgrID     uint32
	vkbID        uint32
	outputs      []*wlOutputInfo
	dmaSlots     map[int]*wlDMABufSlot
	lastFrames   map[int]*image.RGBA
	shmFile      *os.File
	shmMem       []byte
	shmSize      int
	shmPoolID    uint32
	rxBuf        []byte
	rxOff        int
	rxTmp        [4096]byte
	uinput       linuxUinput
}

var wayland = &waylandBackend{
	dmaSlots:   map[int]*wlDMABufSlot{},
	lastFrames: map[int]*image.RGBA{},
}

func waylandSocketPath() string {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = fmt.Sprintf("/run/user/%d", os.Getuid())
	}
	disp := os.Getenv("WAYLAND_DISPLAY")
	if disp == "" {
		var names []string
		if des, err := os.ReadDir(dir); err == nil {
			for _, de := range des {
				if fi, err := de.Info(); err == nil && fi.Mode()&os.ModeSocket != 0 {
					names = append(names, de.Name())
				}
			}
		}
		disp = pickWaylandSocketName("", names)
	}
	if filepath.IsAbs(disp) {
		return disp
	}
	return filepath.Join(dir, disp)
}

func waylandSocketExists() bool {
	p := waylandSocketPath()
	fi, err := os.Stat(p)
	return err == nil && fi.Mode()&os.ModeSocket != 0
}

const (
	wlMaxClientObjID = 0xfeffffff
	wlMaxFreeIDPool  = 4096
)

func (w *waylandBackend) allocID() uint32 {
	if n := len(w.freeIDs); n > 0 {
		id := w.freeIDs[n-1]
		w.freeIDs = w.freeIDs[:n-1]
		return id
	}
	w.nextID++
	return w.nextID
}

func (w *waylandBackend) recycleID(id uint32) {
	if id < 2 || id > wlMaxClientObjID || id > w.nextID {
		return
	}
	if len(w.freeIDs) < wlMaxFreeIDPool {
		w.freeIDs = append(w.freeIDs, id)
	}
}

func (w *waylandBackend) releaseShmPoolLocked(sendDestroy bool) {
	if sendDestroy && w.shmPoolID != 0 && w.conn != nil {
		_ = w.send(wlEncodeMsg(w.shmPoolID, 1, nil)) // wl_shm_pool.destroy
	}
	w.shmPoolID = 0
	if w.shmMem != nil {
		_ = syscall.Munmap(w.shmMem)
		w.shmMem = nil
	}
	if w.shmFile != nil {
		_ = w.shmFile.Close()
		w.shmFile = nil
	}
	w.shmSize = 0
}

func (w *waylandBackend) ensureShmPoolLocked(bufSize int) error {
	if bufSize <= 0 || bufSize > math.MaxInt32 {
		return fmt.Errorf("invalid wayland shm buffer size: %d", bufSize)
	}
	if w.shmPoolID != 0 && w.shmMem != nil && w.shmSize >= bufSize {
		return nil
	}
	// 需要首次创建或扩容：先显式销毁旧 wl_shm_pool 再释放本地 mmap/fd，防合成器泄漏。
	w.releaseShmPoolLocked(true)

	tmpFile, err := os.CreateTemp(filepath.Dir(waylandSocketPath()), ".rat-wl-shm-*")
	if err != nil {
		return err
	}
	_ = os.Remove(tmpFile.Name())
	if err := tmpFile.Truncate(int64(bufSize)); err != nil {
		_ = tmpFile.Close()
		return err
	}
	mem, err := syscall.Mmap(int(tmpFile.Fd()), 0, bufSize, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		_ = tmpFile.Close()
		return err
	}
	poolID := w.allocID()
	// wl_shm.create_pool(op=0: id, fd via SCM_RIGHTS, size)
	var pp []byte
	pp = wlAppendUint32(pp, poolID)
	pp = wlAppendInt32(pp, int32(bufSize))
	if err := w.send(wlEncodeMsg(w.shmID, 0, pp), int(tmpFile.Fd())); err != nil {
		_ = syscall.Munmap(mem)
		_ = tmpFile.Close()
		w.drop()
		return err
	}
	w.shmFile = tmpFile
	w.shmMem = mem
	w.shmSize = bufSize
	w.shmPoolID = poolID
	return nil
}

func (w *waylandBackend) drop() {
	for _, slot := range w.dmaSlots {
		slot.close(nil)
	}
	w.dmaSlots = map[int]*wlDMABufSlot{}
	w.releaseShmPoolLocked(false)
	if w.conn != nil {
		w.conn.Close()
		w.conn = nil
	}
	w.nextID = 1
	w.freeIDs = nil
	w.shmID = 0
	w.screencopyID = 0
	w.screencopyV = 0
	w.dmabufID = 0
	w.mbsID = 0
	w.seatID = 0
	w.vkbMgrID = 0
	w.vkbID = 0
	w.outputs = nil
	w.lastFrames = map[int]*image.RGBA{}
	w.rxBuf = nil
	w.rxOff = 0
	w.uinput.close()
}

func (w *waylandBackend) send(msg []byte, fds ...int) error {
	var oob []byte
	if len(fds) > 0 {
		oob = syscall.UnixRights(fds...)
	}
	_, _, err := w.conn.WriteMsgUnix(msg, oob, nil)
	return err
}

func (w *waylandBackend) nextEvent(deadline time.Time) (objID uint32, opcode uint16, body []byte, err error) {
	_ = w.conn.SetReadDeadline(deadline)
	for {
		rem := w.rxBuf[w.rxOff:]
		if len(rem) >= 8 {
			id, op, sz, decErr := wlDecodeHeader(rem)
			if decErr != nil {
				return 0, 0, nil, decErr
			}
			if len(rem) >= int(sz) {
				b := append([]byte(nil), rem[8:sz]...)
				w.rxOff += int(sz)
				if w.rxOff >= len(w.rxBuf) {
					w.rxOff = 0
					if cap(w.rxBuf) > 65536 {
						w.rxBuf = nil
					} else {
						w.rxBuf = w.rxBuf[:0]
					}
				}
				// 统一处理 wl_display(1) 的全局协议事件：
				//  - op=0 (error)：任何阶段收到致命协议错误立即返回，供调用方 w.drop() 自愈重连；
				//  - op=1 (delete_id)：回收服务端确认释放的对象 ID，防长期推流耗尽 ID 空间。
				if id == 1 {
					if op == 0 {
						errObj, rest, _ := wlReadUint32(b)
						errCode, rest, _ := wlReadUint32(rest)
						errMsg, _, _ := wlReadString(rest)
						return 0, 0, nil, fmt.Errorf("wayland protocol error on obj %d code %d: %s", errObj, errCode, errMsg)
					}
					if op == 1 {
						if delID, _, ok := wlReadUint32(b); ok {
							w.recycleID(delID)
						}
						continue
					}
				}
				return id, op, b, nil
			}
		}
		if w.rxOff > 0 && cap(w.rxBuf)-len(w.rxBuf) < len(w.rxTmp) {
			nrem := copy(w.rxBuf, w.rxBuf[w.rxOff:])
			w.rxBuf = w.rxBuf[:nrem]
			w.rxOff = 0
		}
		n, _, _, _, rerr := w.conn.ReadMsgUnix(w.rxTmp[:], nil)
		if rerr != nil {
			return 0, 0, nil, rerr
		}
		if n == 0 {
			return 0, 0, nil, errors.New("wayland socket closed")
		}
		w.rxBuf = append(w.rxBuf, w.rxTmp[:n]...)
	}
}

func (w *waylandBackend) roundtrip(timeout time.Duration, onEvent func(objID uint32, op uint16, body []byte)) error {
	cbID := w.allocID()
	// wl_display(1).sync(op=0, callback=cbID)
	if err := w.send(wlEncodeMsg(1, 0, wlAppendUint32(nil, cbID))); err != nil {
		return err
	}
	deadline := time.Now().Add(timeout)
	for {
		objID, op, body, err := w.nextEvent(deadline)
		if err != nil {
			return err
		}
		if objID == cbID && op == 0 { // wl_callback.done
			return nil
		}
		if onEvent != nil {
			onEvent(objID, op, body)
		}
	}
}

func (w *waylandBackend) ensureConn() error {
	if w.conn != nil {
		return nil
	}
	sock := waylandSocketPath()
	c, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		return fmt.Errorf("连接 Wayland 合成器 %s 失败: %w", sock, err)
	}
	w.conn = c
	w.nextID = 1
	w.freeIDs = nil

	regID := w.allocID()
	// wl_display(1).get_registry(op=1, registry=regID)
	if err := w.send(wlEncodeMsg(1, 1, wlAppendUint32(nil, regID))); err != nil {
		w.drop()
		return err
	}

	bindGlobal := func(name uint32, iface string, ver uint32) (uint32, error) {
		id := w.allocID()
		var p []byte
		p = wlAppendUint32(p, name)
		p = wlAppendString(p, iface)
		p = wlAppendUint32(p, ver)
		p = wlAppendUint32(p, id)
		// wl_registry.bind(op=0)
		return id, w.send(wlEncodeMsg(regID, 0, p))
	}

	err = w.roundtrip(3*time.Second, func(objID uint32, op uint16, body []byte) {
		if objID != regID || op != 0 { // wl_registry.global
			return
		}
		name, rest, ok := wlReadUint32(body)
		if !ok {
			return
		}
		iface, rest, ok := wlReadString(rest)
		if !ok {
			return
		}
		ver, _, ok := wlReadUint32(rest)
		if !ok {
			return
		}
		switch iface {
		case "wl_shm":
			if w.shmID == 0 {
				if id, e := bindGlobal(name, iface, 1); e == nil {
					w.shmID = id
				}
			}
		case "zwlr_screencopy_manager_v1":
			if w.screencopyID == 0 {
				useVer := ver
				if useVer > 3 {
					useVer = 3
				}
				if id, e := bindGlobal(name, iface, useVer); e == nil {
					w.screencopyID = id
					w.screencopyV = useVer
				}
			}
		case "wl_output":
			useVer := ver
			if useVer > 2 {
				useVer = 2
			}
			if id, e := bindGlobal(name, iface, useVer); e == nil {
				w.outputs = append(w.outputs, &wlOutputInfo{globalName: name, objID: id})
			}
		case "wl_seat":
			if w.seatID == 0 {
				if id, e := bindGlobal(name, iface, 1); e == nil {
					w.seatID = id
				}
			}
		case "zwp_virtual_keyboard_manager_v1":
			if w.vkbMgrID == 0 {
				if id, e := bindGlobal(name, iface, 1); e == nil {
					w.vkbMgrID = id
				}
			}
		case "zwp_linux_dmabuf_v1":
			if w.dmabufID == 0 && ver >= 3 {
				if id, e := bindGlobal(name, iface, 3); e == nil {
					w.dmabufID = id
				}
			}
		case "mali_buffer_sharing":
			if w.mbsID == 0 {
				useVer := ver
				if useVer > 5 {
					useVer = 5
				}
				if id, e := bindGlobal(name, iface, useVer); e == nil {
					w.mbsID = id
				}
			}
		}
	})
	if err != nil {
		w.drop()
		return err
	}
	if w.shmID == 0 || w.screencopyID == 0 {
		w.drop()
		return errors.New("当前 Wayland 合成器不支持 zwlr_screencopy_manager_v1（支持 wlroots/treeland；GNOME/Mutter 请切 X11 或等待 portal 支持）")
	}
	// 第二次 roundtrip 收齐 wl_output geometry & mode 事件
	err = w.roundtrip(3*time.Second, func(objID uint32, op uint16, body []byte) {
		var out *wlOutputInfo
		for _, o := range w.outputs {
			if o.objID == objID {
				out = o
				break
			}
		}
		if out == nil {
			return
		}
		switch op {
		case 0: // wl_output.geometry(x, y, ...)
			x, rest, ok1 := wlReadInt32(body)
			y, _, ok2 := wlReadInt32(rest)
			if ok1 && ok2 {
				out.x, out.y = int(x), int(y)
			}
		case 1: // wl_output.mode(flags, width, height, refresh)
			flags, rest, ok1 := wlReadUint32(body)
			mw, rest, ok2 := wlReadInt32(rest)
			mh, _, ok3 := wlReadInt32(rest)
			if ok1 && ok2 && ok3 && (flags&1 != 0 || out.w == 0) {
				out.w, out.h = int(mw), int(mh)
			}
		}
	})
	if err != nil {
		w.drop()
		return err
	}
	if len(w.outputs) == 0 {
		w.drop()
		return errors.New("Wayland 合成器未上报任何显示器输出")
	}
	return nil
}

func (w *waylandBackend) displays() (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.ensureConn(); err != nil {
		return 0, err
	}
	return len(w.outputs), nil
}

func (w *waylandBackend) bounds(display int) (image.Rectangle, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.ensureConn(); err != nil {
		return image.Rectangle{}, err
	}
	if display < 0 || display >= len(w.outputs) {
		return image.Rectangle{}, fmt.Errorf("display %d out of range (have %d)", display, len(w.outputs))
	}
	o := w.outputs[display]
	return image.Rect(o.x, o.y, o.x+o.w, o.y+o.h), nil
}

func (w *waylandBackend) virtualBoundsLocked() image.Rectangle {
	var all image.Rectangle
	for _, o := range w.outputs {
		r := image.Rect(o.x, o.y, o.x+o.w, o.y+o.h)
		all = all.Union(r)
	}
	return all
}

func (w *waylandBackend) capture(display int) (*image.RGBA, image.Rectangle, error) {
	img, r, _, _, err := w.captureHint(display)
	return img, r, err
}

func (w *waylandBackend) captureHint(display int) (*image.RGBA, image.Rectangle, *image.RGBA, image.Rectangle, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.ensureConn(); err != nil {
		return nil, image.Rectangle{}, nil, image.Rectangle{}, err
	}
	if display < 0 || display >= len(w.outputs) {
		return nil, image.Rectangle{}, nil, image.Rectangle{}, fmt.Errorf("display %d out of range (have %d)", display, len(w.outputs))
	}
	out := w.outputs[display]
	frameID := w.allocID()
	// zwlr_screencopy_manager_v1.capture_output(op=0: frame=new_id, overlay_cursor=1, output=objID)
	var p []byte
	p = wlAppendUint32(p, frameID)
	p = wlAppendInt32(p, 1) // overlay_cursor = true
	p = wlAppendUint32(p, out.objID)
	if err := w.send(wlEncodeMsg(w.screencopyID, 0, p)); err != nil {
		w.drop()
		return nil, image.Rectangle{}, nil, image.Rectangle{}, err
	}

	var (
		fmtID, fw, fh, stride uint32
		gotBuf                bool
		dmaFmt, dmaW, dmaH    uint32
		gotDMA, bufDone       bool
		flags                 uint32
		dirty                 image.Rectangle
		ready, failed         bool
	)
	deadline := time.Now().Add(3 * time.Second)
	wantDone := w.screencopyV >= 3
	for !failed {
		if wantDone && bufDone {
			break
		}
		if !wantDone && gotBuf {
			break
		}
		objID, op, body, err := w.nextEvent(deadline)
		if err != nil {
			w.drop()
			return nil, image.Rectangle{}, nil, image.Rectangle{}, err
		}
		if objID != frameID {
			continue
		}
		switch op {
		case 0: // buffer(format, width, height, stride)
			f, rest, ok1 := wlReadUint32(body)
			bw, rest, ok2 := wlReadUint32(rest)
			bh, rest, ok3 := wlReadUint32(rest)
			st, _, ok4 := wlReadUint32(rest)
			if ok1 && ok2 && ok3 && ok4 {
				fmtID, fw, fh, stride = f, bw, bh, st
				gotBuf = true
			}
		case 3: // failed
			failed = true
		case 5: // linux_dmabuf(format, width, height)
			f, rest, ok1 := wlReadUint32(body)
			bw, rest, ok2 := wlReadUint32(rest)
			bh, _, ok3 := wlReadUint32(rest)
			if ok1 && ok2 && ok3 {
				dmaFmt, dmaW, dmaH = f, bw, bh
				gotDMA = true
			}
		case 6: // buffer_done
			bufDone = true
		}
	}
	if failed || (!gotBuf && !gotDMA) {
		_ = w.send(wlEncodeMsg(frameID, 1, nil)) // destroy
		return nil, image.Rectangle{}, nil, image.Rectangle{}, errors.New("wayland screencopy failed before buffer")
	}

	// 优先走 DRM dumb buffer + zwp_linux_dmabuf_v1（在 Mali/treeland 上比 wl_shm 快 30~50 倍）
	if gotDMA && w.dmabufID != 0 {
		if slot, derr := w.ensureDMABufSlotLocked(display, dmaFmt, dmaW, dmaH); derr == nil {
			if err := w.send(wlEncodeMsg(frameID, 0 /*copy*/, wlAppendUint32(nil, slot.wlBufID))); err != nil {
				w.drop()
				return nil, image.Rectangle{}, nil, image.Rectangle{}, err
			}
			for !ready && !failed {
				objID, op, body, err := w.nextEvent(deadline)
				if err != nil {
					w.drop()
					return nil, image.Rectangle{}, nil, image.Rectangle{}, err
				}
				if objID != frameID {
					continue
				}
				switch op {
				case 1:
					if fl, _, ok := wlReadUint32(body); ok {
						flags = fl
					}
				case 2:
					ready = true
				case 3:
					failed = true
				case 4:
					dx, rest, ok1 := wlReadUint32(body)
					dy, rest, ok2 := wlReadUint32(rest)
					dw, rest, ok3 := wlReadUint32(rest)
					dh, _, ok4 := wlReadUint32(rest)
					if ok1 && ok2 && ok3 && ok4 {
						dirty = dirty.Union(image.Rect(int(dx), int(dy), int(dx+dw), int(dy+dh)))
					}
				}
			}
			_ = w.send(wlEncodeMsg(frameID, 1, nil))
			if !failed && ready {
				img, err := slot.readoutRGBA(flags&1 != 0)
				if err != nil {
					return nil, image.Rectangle{}, nil, image.Rectangle{}, err
				}
				prev := w.lastFrames[display]
				w.lastFrames[display] = img
				rect := image.Rect(out.x, out.y, out.x+int(dmaW), out.y+int(dmaH))
				if prev != nil && !dirty.Empty() {
					return img, rect, prev, dirty.Intersect(img.Bounds()), nil
				}
				return img, rect, nil, image.Rectangle{}, nil
			}
			return nil, image.Rectangle{}, nil, image.Rectangle{}, errors.New("wayland dmabuf screencopy failed")
		}
	}

	if !gotBuf || fw == 0 || fh == 0 {
		_ = w.send(wlEncodeMsg(frameID, 1, nil))
		return nil, image.Rectangle{}, nil, image.Rectangle{}, errors.New("wayland screencopy no usable shm buffer")
	}

	// 复用匿名 SHM 池与 mmap，仅每帧创建/销毁轻量 wl_buffer，省去 30fps 下频繁建删临时文件与缺页开销。
	bufSize64 := int64(stride) * int64(fh)
	if bufSize64 <= 0 || bufSize64 > math.MaxInt32 {
		_ = w.send(wlEncodeMsg(frameID, 1, nil))
		return nil, image.Rectangle{}, nil, image.Rectangle{}, fmt.Errorf("invalid wayland shm buffer size: %d", bufSize64)
	}
	bufSize := int(bufSize64)
	if err := w.ensureShmPoolLocked(bufSize); err != nil {
		if w.conn != nil {
			_ = w.send(wlEncodeMsg(frameID, 1, nil))
		}
		return nil, image.Rectangle{}, nil, image.Rectangle{}, err
	}

	bufID := w.allocID()
	// wl_shm_pool.create_buffer(op=0: id, offset, width, height, stride, format)
	var bp []byte
	bp = wlAppendUint32(bp, bufID)
	bp = wlAppendInt32(bp, 0)
	bp = wlAppendInt32(bp, int32(fw))
	bp = wlAppendInt32(bp, int32(fh))
	bp = wlAppendInt32(bp, int32(stride))
	bp = wlAppendUint32(bp, fmtID)
	if err := w.send(wlEncodeMsg(w.shmPoolID, 0, bp)); err != nil {
		w.drop()
		return nil, image.Rectangle{}, nil, image.Rectangle{}, err
	}

	// 有上一帧且合成器支持 v2+ 时优先使用 copy_with_damage(op=2)，否则 copy(op=0)
	copyOp := uint16(0)
	prev := w.lastFrames[display]
	if w.screencopyV >= 2 && prev != nil && prev.Bounds().Dx() == int(fw) && prev.Bounds().Dy() == int(fh) {
		copyOp = 2
	}
	if err := w.send(wlEncodeMsg(frameID, copyOp, wlAppendUint32(nil, bufID))); err != nil {
		w.drop()
		return nil, image.Rectangle{}, nil, image.Rectangle{}, err
	}

	for !ready && !failed {
		objID, op, body, err := w.nextEvent(deadline)
		if err != nil {
			w.drop()
			return nil, image.Rectangle{}, nil, image.Rectangle{}, err
		}
		if objID != frameID {
			continue
		}
		switch op {
		case 1: // flags(flags)
			if fl, _, ok := wlReadUint32(body); ok {
				flags = fl
			}
		case 2: // ready(tv_sec_hi, tv_sec_lo, tv_nsec)
			ready = true
		case 3: // failed
			failed = true
		case 4: // damage(x, y, width, height)
			dx, rest, ok1 := wlReadUint32(body)
			dy, rest, ok2 := wlReadUint32(rest)
			dw, rest, ok3 := wlReadUint32(rest)
			dh, _, ok4 := wlReadUint32(rest)
			if ok1 && ok2 && ok3 && ok4 {
				dirty = dirty.Union(image.Rect(int(dx), int(dy), int(dx+dw), int(dy+dh)))
			}
		}
	}

	// 销毁本帧 Wayland 对象（buffer/frame；wl_shm_pool 保持复用至扩容或 drop）
	_ = w.send(wlEncodeMsg(bufID, 0, nil))   // wl_buffer.destroy
	_ = w.send(wlEncodeMsg(frameID, 1, nil)) // zwlr_screencopy_frame_v1.destroy

	if failed || !ready {
		return nil, image.Rectangle{}, nil, image.Rectangle{}, errors.New("wayland screencopy copy failed")
	}

	img := image.NewRGBA(image.Rect(0, 0, int(fw), int(fh)))
	if err := wlShmConvertToRGBA(img, w.shmMem[:bufSize], int(stride), fmtID, flags&1 != 0); err != nil {
		return nil, image.Rectangle{}, nil, image.Rectangle{}, err
	}
	w.lastFrames[display] = img
	rect := image.Rect(out.x, out.y, out.x+int(fw), out.y+int(fh))
	if copyOp == 2 && prev != nil && !dirty.Empty() {
		dirty = dirty.Intersect(img.Bounds())
		return img, rect, prev, dirty, nil
	}
	return img, rect, nil, image.Rectangle{}, nil
}

func (w *waylandBackend) mouse(kind string, x, y int, button string, delta int) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.ensureConn(); err != nil {
		return err
	}
	vb := w.virtualBoundsLocked()
	return w.uinput.mouse(kind, x, y, vb, button, delta)
}

func (w *waylandBackend) key(name string, up bool) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.uinput.key(name, up)
}

// typeUnicodeRuneLocked 通过 zwp_virtual_keyboard_v1 动态单键 XKB keymap 原生输入任意 Unicode 字符
// （无需剪贴板，支持锁屏/密码框/中文/全角符号）；若合成器未暴露虚拟键盘协议则返回错误供调用方回落剪贴板。
func (w *waylandBackend) typeUnicodeRuneLocked(r rune) error {
	if err := w.ensureConn(); err != nil {
		return err
	}
	if w.vkbMgrID == 0 || w.seatID == 0 {
		return errors.New("compositor does not expose zwp_virtual_keyboard_manager_v1")
	}
	if w.vkbID == 0 {
		id := w.allocID()
		var p []byte
		p = wlAppendUint32(p, w.seatID)
		p = wlAppendUint32(p, id)
		// zwp_virtual_keyboard_manager_v1.create_virtual_keyboard(op=0: seat, id)
		if err := w.send(wlEncodeMsg(w.vkbMgrID, 0, p)); err != nil {
			w.drop()
			return err
		}
		w.vkbID = id
	}
	km := wlBuildUnicodeKeymap(r)
	tmpFile, err := os.CreateTemp("", "rat-wl-xkb-*")
	if err != nil {
		return err
	}
	_ = os.Remove(tmpFile.Name())
	defer tmpFile.Close()
	if _, err := tmpFile.Write(km); err != nil {
		return err
	}
	if _, err := tmpFile.Seek(0, 0); err != nil {
		return err
	}
	// zwp_virtual_keyboard_v1.keymap(op=0: format=1 XKB_V1, fd via SCM_RIGHTS, size)
	var kp []byte
	kp = wlAppendUint32(kp, 1)
	kp = wlAppendUint32(kp, uint32(len(km)))
	if err := w.send(wlEncodeMsg(w.vkbID, 0, kp), int(tmpFile.Fd())); err != nil {
		w.drop()
		return err
	}
	// zwp_virtual_keyboard_v1.key(op=1: time, key=1 [xkb 9], state=1/0)
	ts := uint32(time.Now().UnixMilli())
	for _, state := range []uint32{1, 0} {
		var p []byte
		p = wlAppendUint32(p, ts)
		p = wlAppendUint32(p, 1)
		p = wlAppendUint32(p, state)
		if err := w.send(wlEncodeMsg(w.vkbID, 1, p)); err != nil {
			w.drop()
			return err
		}
	}
	return w.roundtrip(2*time.Second, nil)
}

func (w *waylandBackend) pasteViaWlCopyLocked(s string) error {
	bin, err := exec.LookPath("wl-copy")
	if err != nil {
		return errors.New("Wayland 合成器不支持 zwp_virtual_keyboard_v1 且未找到 wl-copy，无法注入非 ASCII 文本")
	}
	// 注意：不接管 Stdout/Stderr 管道，因为 wl-copy 会 fork 后台进程持续提供剪贴板内容，
	// 接管管道会导致 cmd.Run() 一直阻塞到超时。
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin)
	cmd.Stdin = strings.NewReader(s)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("wl-copy failed: %w", err)
	}
	return w.uinput.pasteCtrlV()
}

func (w *waylandBackend) text(s string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	for i, r := range s {
		if r <= 127 {
			if err := w.uinput.typeASCIIRune(r); err == nil {
				continue
			}
		}
		if err := w.typeUnicodeRuneLocked(r); err == nil {
			continue
		}
		// 兜底：将当前位置起的整串剩余字符通过 wl-copy + Ctrl+V 一次性粘贴，避免丢弃后续文本。
		return w.pasteViaWlCopyLocked(s[i:])
	}
	return nil
}
