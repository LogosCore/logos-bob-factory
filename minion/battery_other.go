//go:build !linux && !windows

package main

func readBattery() (batteryReading, error) { return batteryReading{}, errNotThisOS }
