//go:build linux

package main

import "os"

// readBattery reads the host's power supplies from sysfs.
func readBattery() (batteryReading, error) {
	return parsePowerSupplies(os.DirFS("/sys/class/power_supply"))
}
