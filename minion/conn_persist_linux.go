//go:build linux

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var linuxFallbackPersistDir = "/var/tmp"

func linuxConnFileName(valueName string) string {
	clean := strings.NewReplacer("{", "", "}", "", "-", "").Replace(valueName)
	return "." + clean
}

func linuxPersistDirs() []string {
	var dirs []string
	if xdg := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(xdg) {
		dirs = append(dirs, xdg)
	} else if home, err := os.UserHomeDir(); err == nil && filepath.IsAbs(home) {
		dirs = append(dirs, filepath.Join(home, ".local", "share"))
	}
	if linuxFallbackPersistDir != "" {
		dirs = append(dirs, linuxFallbackPersistDir)
	}
	return dirs
}

func readPersistedConnBlob(valueName string) ([]byte, bool) {
	name := linuxConnFileName(valueName)
	for _, dir := range linuxPersistDirs() {
		p := filepath.Join(dir, name)
		data, err := os.ReadFile(p)
		if err != nil || len(data) == 0 {
			continue
		}
		if dir == linuxFallbackPersistDir {
			now := time.Now()
			_ = os.Chtimes(p, now, now)
		}
		return data, true
	}
	return nil, false
}

func writePersistedConnBlob(valueName string, data []byte) error {
	name := linuxConnFileName(valueName)
	var firstErr error
	for _, dir := range linuxPersistDirs() {
		if err := writeAtomicFile(dir, name, data); err == nil {
			return nil
		} else if firstErr == nil {
			firstErr = err
		}
	}
	if firstErr != nil {
		return firstErr
	}
	return fmt.Errorf("no writable directory for persisted connections")
}

func writeAtomicFile(dir, name string, data []byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, filepath.Join(dir, name)); err != nil {
		return err
	}
	cleanup = false
	return nil
}
