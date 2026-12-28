//go:build !windows

package main

import (
	"errors"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

func useAmbientWindowsShareFS(_ uncPath, _ *protocol.Credential) bool {
	return false
}

func useAmbientWindowsServerEnum(_ *protocol.Credential) bool {
	return false
}

func ambientListShares(_ string) ([]smbShareInfo, error) {
	return nil, errors.New("ambient Windows share enumeration is unavailable on this platform")
}
