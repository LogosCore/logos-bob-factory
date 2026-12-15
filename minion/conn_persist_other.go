//go:build !windows

package main

func readPersistedConnBlob(string) ([]byte, bool) { return nil, false }
func writePersistedConnBlob(string, []byte) error { return nil }
