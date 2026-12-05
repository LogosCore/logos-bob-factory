//go:build !linux && !windows

package main

import "errors"

// hostSockets: BOB builds minions for Linux and Windows only.
func hostSockets() ([]sock, error) { return nil, errors.New("not on this OS") }
