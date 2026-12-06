//go:build !linux && !windows

package main

import "errors"

// openHostMic: this OS's microphone is not read.
func openHostMic(string, int, int) (micSource, error) {
	return nil, errors.New("the microphone is read on Linux and Windows alone")
}

// hostAudioInputs: this OS's inputs are not listed.
func hostAudioInputs() ([]audioInput, error) {
	return nil, errors.New("audio inputs are listed on Linux and Windows alone")
}
