//go:build !windows

package main

import (
	"errors"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

var errRegWindowsOnly = errors.New("registry commands are only supported on Windows")

func hostRegUsers() ([]protocol.RegUser, error) {
	return nil, errRegWindowsOnly
}

func hostRegReadKey(string, string) (regReadResult, error) {
	return regReadResult{}, errRegWindowsOnly
}

func hostRegCreateKey(string, string) error {
	return errRegWindowsOnly
}

func hostRegDeleteKey(string, bool, string) error {
	return errRegWindowsOnly
}

func hostRegSetValue(string, string, *protocol.RegValueArg, string) error {
	return errRegWindowsOnly
}

func hostRegDeleteValue(string, string, string) error {
	return errRegWindowsOnly
}
