//go:build windows

package main

import (
	"errors"
	"fmt"
	"image"
)

// A screen stream's source on Windows: the session's desktop by GDI, a
// rectangle of it (every monitor's, or the one asked) copied each picture.

type gdiScreen struct {
	area monitor
}

// openHostScreen opens screen n of the session's desktop, 0 for every
// monitor in one picture. Windows has no X display: the second is not used.
func openHostScreen(n int, _ string) (screenSource, error) {
	if sessionZero() {
		return nil, errors.New("the minion runs in session 0, as a service: it has no desktop to take")
	}
	dpiAwareOnce.Do(dpiAware)
	area := monitor{x: metric(smXVirtualScreen), y: metric(smYVirtualScreen), w: metric(smCXVirtualScreen), h: metric(smCYVirtualScreen)}
	if n > 0 {
		ms, err := enumMonitors()
		if err != nil {
			return nil, err
		}
		if area, err = pickScreen(ms, n); err != nil {
			return nil, err
		}
	}
	if area.w <= 0 || area.h <= 0 {
		return nil, fmt.Errorf("a desktop of %d × %d pixels", area.w, area.h)
	}
	return &gdiScreen{area: area}, nil
}

func (s *gdiScreen) Grab() (*image.RGBA, error) { return grab(s.area) }
func (s *gdiScreen) Close() error               { return nil }
func (s *gdiScreen) Size() (int, int)           { return s.area.w, s.area.h }

func (s *gdiScreen) Name() string {
	if s.area.name != "" {
		return s.area.name
	}
	return "Desktop"
}
