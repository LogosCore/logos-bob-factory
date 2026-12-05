//go:build windows

package main

import (
	"fmt"
	"unsafe"
)

var procGetSystemPowerStatus = kernel32.NewProc("GetSystemPowerStatus")

// readBattery reads the host's power status: GetSystemPowerStatus.
func readBattery() (batteryReading, error) {
	var status [12]byte
	if ok, _, err := procGetSystemPowerStatus.Call(uintptr(unsafe.Pointer(&status[0]))); ok == 0 {
		return batteryReading{}, fmt.Errorf("GetSystemPowerStatus: %w", err)
	}
	return parsePowerStatus(status[:])
}
