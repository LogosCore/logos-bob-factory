//go:build linux

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

func TestLinuxConnPersistPrimaryAndReload(t *testing.T) {
	xdg := t.TempDir()
	fallback := t.TempDir()
	t.Setenv("XDG_DATA_HOME", xdg)
	prevFallback := linuxFallbackPersistDir
	linuxFallbackPersistDir = fallback
	t.Cleanup(func() { linuxFallbackPersistDir = prevFallback })

	buildID := [16]byte{0x10, 0x20, 0x30, 0x40}
	keys := protocol.AES256CBCHMACSHA256Material{
		EncKey: bytes.Repeat([]byte{0x33}, 32),
		MACKey: bytes.Repeat([]byte{0x44}, 32),
	}

	if _, ok := loadPersistedTransport(buildID, keys); ok {
		t.Fatal("expected no persisted transport before first save")
	}

	conns := []protocol.MinionConnection{
		{Channel: chanHTTP, Kind: protocol.KindNumReverseCall, Params: map[uint64]any{1: "https://one.example"}},
		{Channel: chanHTTP, Kind: protocol.KindNumReversePersistent, Params: map[uint64]any{1: "https://two.example"}},
	}
	tr, err := newTransport(conns)
	if err != nil {
		t.Fatalf("newTransport: %v", err)
	}
	tr.use(1, nil) // place = 2

	savePersistedTransport(buildID, keys, tr)

	// Verify file exists in primary dir with 0600 permissions, and nothing in fallback.
	valueName, _ := deriveConnPersist(buildID, keys)
	fileName := linuxConnFileName(valueName)
	primaryPath := filepath.Join(xdg, fileName)
	info, err := os.Stat(primaryPath)
	if err != nil {
		t.Fatalf("expected persisted file in XDG_DATA_HOME: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("got mode %o, want 0600", perm)
	}
	if _, err := os.Stat(filepath.Join(fallback, fileName)); !os.IsNotExist(err) {
		t.Fatalf("expected no file in fallback dir, got err=%v", err)
	}

	loaded, ok := loadPersistedTransport(buildID, keys)
	if !ok {
		t.Fatal("expected loadPersistedTransport to succeed")
	}
	if loaded.place() != 2 || !loaded.edited || len(loaded.conns) != 2 {
		t.Fatalf("unexpected loaded transport: place=%d edited=%v len=%d", loaded.place(), loaded.edited, len(loaded.conns))
	}
}

func TestLinuxConnPersistFallbackDir(t *testing.T) {
	// Point XDG_DATA_HOME to a regular file so MkdirAll fails and fallback is used.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	fallback := t.TempDir()
	t.Setenv("XDG_DATA_HOME", blocker)
	prevFallback := linuxFallbackPersistDir
	linuxFallbackPersistDir = fallback
	t.Cleanup(func() { linuxFallbackPersistDir = prevFallback })

	buildID := [16]byte{0xaa, 0xbb, 0xcc, 0xdd}
	keys := protocol.AES256CBCHMACSHA256Material{
		EncKey: bytes.Repeat([]byte{0x55}, 32),
		MACKey: bytes.Repeat([]byte{0x66}, 32),
	}
	conns := []protocol.MinionConnection{
		{Channel: chanHTTP, Kind: protocol.KindNumReverseCall, Params: map[uint64]any{1: "https://fb.example"}},
	}
	tr, err := newTransport(conns)
	if err != nil {
		t.Fatalf("newTransport: %v", err)
	}

	savePersistedTransport(buildID, keys, tr)

	valueName, _ := deriveConnPersist(buildID, keys)
	if _, err := os.Stat(filepath.Join(fallback, linuxConnFileName(valueName))); err != nil {
		t.Fatalf("expected persisted file in fallback dir: %v", err)
	}
	loaded, ok := loadPersistedTransport(buildID, keys)
	if !ok || len(loaded.conns) != 1 {
		t.Fatalf("expected fallback load to succeed, ok=%v", ok)
	}
}
