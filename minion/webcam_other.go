//go:build !linux && !windows

package main

import "errors"

// openHostCam: this OS's camera is not read.
func openHostCam(string, int, int, int, int) (camSource, error) {
	return nil, errors.New("the camera is read on Linux and Windows alone")
}
