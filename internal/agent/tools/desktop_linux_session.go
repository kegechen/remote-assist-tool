//go:build linux

package tools

import (
	"image"
	"os"
	"sync"
	"time"
)

const linuxSessionProbeTTL = 1500 * time.Millisecond

// linuxSessionBackend 动态探测当前图形会话（X11 或 Wayland），并在注销/切换/重登后自动自愈切换。
type linuxSessionBackend struct {
	mu            sync.Mutex
	cachedWayland bool
	cachedAt      time.Time
}

var linuxSession = &linuxSessionBackend{}

func (s *linuxSessionBackend) isWayland() bool {
	now := time.Now()
	s.mu.Lock()
	if !s.cachedAt.IsZero() && now.Sub(s.cachedAt) < linuxSessionProbeTTL {
		v := s.cachedWayland
		s.mu.Unlock()
		return v
	}
	s.mu.Unlock()

	kind := chooseLinuxBackendKind(
		os.Getenv("REMOTE_DESKTOP_LINUX_BACKEND"),
		os.Getenv("XDG_SESSION_TYPE"),
		os.Getenv("DISPLAY"),
		waylandSocketExists(),
	)
	v := kind == "wayland"
	s.mu.Lock()
	s.cachedWayland = v
	s.cachedAt = now
	s.mu.Unlock()
	return v
}

func (s *linuxSessionBackend) displays() (int, error) {
	if s.isWayland() {
		return wayland.displays()
	}
	return x11.displays()
}

func (s *linuxSessionBackend) bounds(display int) (image.Rectangle, error) {
	if s.isWayland() {
		return wayland.bounds(display)
	}
	return x11.bounds(display)
}

func (s *linuxSessionBackend) capture(display int) (*image.RGBA, image.Rectangle, error) {
	if s.isWayland() {
		return wayland.capture(display)
	}
	return x11.capture(display)
}

func (s *linuxSessionBackend) captureHint(display int) (*image.RGBA, image.Rectangle, *image.RGBA, image.Rectangle, error) {
	if s.isWayland() {
		return wayland.captureHint(display)
	}
	return x11.captureHint(display)
}

func (s *linuxSessionBackend) captureScaledHint(display, maxWidth int) (*image.RGBA, image.Rectangle, *image.RGBA, image.Rectangle, error) {
	if s.isWayland() {
		return wayland.captureHint(display)
	}
	return x11.captureScaledHint(display, maxWidth)
}

func (s *linuxSessionBackend) mouse(kind string, x, y int, button string, delta int) error {
	if s.isWayland() {
		return wayland.mouse(kind, x, y, button, delta)
	}
	return x11.mouse(kind, x, y, button, delta)
}

func (s *linuxSessionBackend) key(name string, up bool) error {
	if s.isWayland() {
		return wayland.key(name, up)
	}
	return x11.key(name, up)
}

func (s *linuxSessionBackend) text(str string) error {
	if s.isWayland() {
		return wayland.text(str)
	}
	return x11.text(str)
}

func (s *linuxSessionBackend) listWindows() ([]WindowInfo, error) {
	if s.isWayland() {
		return nil, errWindowX11Unavailable
	}
	return x11.listWindows()
}

func (s *linuxSessionBackend) focusWindow(id string) error {
	if s.isWayland() {
		return errWindowX11Unavailable
	}
	return x11.focusWindow(id)
}
