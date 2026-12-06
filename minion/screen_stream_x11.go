//go:build !windows

package main

import (
	"fmt"
	"image"
	"os"
)

// A screen stream's source on an X display: one connection for all its
// pictures (GetImage of the root window, the area of the screen asked).

type xScreen struct {
	x    *xConn
	area monitor
	name string
}

// openHostScreen opens screen n (0: every screen) of X display d: DISPLAY's
// when d is empty, else :0.
func openHostScreen(n int, d string) (screenSource, error) {
	if d == "" {
		d = os.Getenv("DISPLAY")
	}
	if d == "" {
		d = ":0"
	}
	x, err := dialX(d)
	if err != nil {
		return nil, fmt.Errorf("the X display %s: %w", d, err)
	}
	area := monitor{w: x.width, h: x.height}
	if n > 0 {
		ms, err := x.monitors()
		if err != nil {
			x.close()
			return nil, fmt.Errorf("the X display %s: %w", d, err)
		}
		if area, err = pickScreen(ms, n); err != nil {
			x.close()
			return nil, err
		}
	}
	name := d
	if area.name != "" {
		name = d + " " + area.name
	}
	return &xScreen{x: x, area: area, name: name}, nil
}

func (s *xScreen) Grab() (*image.RGBA, error) {
	return s.x.image(s.area.x, s.area.y, s.area.w, s.area.h)
}

func (s *xScreen) Close() error {
	s.x.close()
	return nil
}

func (s *xScreen) Name() string     { return s.name }
func (s *xScreen) Size() (int, int) { return s.area.w, s.area.h }
