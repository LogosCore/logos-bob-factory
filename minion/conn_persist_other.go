//go:build !windows && !linux

package main

func readPersistedConnBlob(string) ([]byte, bool) { return nil, false }
func writePersistedConnBlob(string, []byte) error { return nil }
