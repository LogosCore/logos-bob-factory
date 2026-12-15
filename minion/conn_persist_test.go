package main

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

func TestDeriveConnPersist(t *testing.T) {
	buildA := [16]byte{1, 2, 3, 4}
	buildB := [16]byte{1, 2, 3, 5}
	keys := protocol.AES256CBCHMACSHA256Material{
		EncKey: bytes.Repeat([]byte{0xaa}, 32),
		MACKey: bytes.Repeat([]byte{0xbb}, 32),
	}

	nameA1, dkA1 := deriveConnPersist(buildA, keys)
	nameA2, dkA2 := deriveConnPersist(buildA, keys)
	nameB, dkB := deriveConnPersist(buildB, keys)

	if nameA1 != nameA2 || !bytes.Equal(dkA1.EncKey, dkA2.EncKey) || !bytes.Equal(dkA1.MACKey, dkA2.MACKey) {
		t.Fatal("derivation not deterministic")
	}
	if !strings.HasPrefix(nameA1, "{") || !strings.HasSuffix(nameA1, "}") || len(nameA1) != 38 {
		t.Fatalf("unexpected value name format: %q", nameA1)
	}
	if nameA1 == nameB || bytes.Equal(dkA1.EncKey, dkB.EncKey) {
		t.Fatal("different builds must derive distinct names and keys")
	}
	nameHex := strings.NewReplacer("{", "", "}", "", "-", "").Replace(nameA1)
	if strings.Contains(hex.EncodeToString(dkA1.EncKey), nameHex) || strings.Contains(hex.EncodeToString(dkA1.MACKey), nameHex) {
		t.Fatal("value name must not expose derived key material")
	}
}

func TestSealOpenConnState(t *testing.T) {
	buildID := [16]byte{9, 8, 7, 6}
	keys := protocol.AES256CBCHMACSHA256Material{
		EncKey: bytes.Repeat([]byte{0x11}, 32),
		MACKey: bytes.Repeat([]byte{0x22}, 32),
	}
	conns := []connection{
		{protocol.MinionConnection{Channel: chanHTTP, Kind: protocol.KindNumReverseCall, Params: map[uint64]any{1: "https://a.example"}}},
		{protocol.MinionConnection{Channel: chanHTTP, Kind: protocol.KindNumReversePersistent, Params: map[uint64]any{1: "https://b.example"}}},
	}

	blob, err := sealConnState(buildID, keys, 2, conns)
	if err != nil {
		t.Fatalf("sealConnState: %v", err)
	}
	if bytes.Contains(blob, []byte("a.example")) || bytes.Contains(blob, []byte("b.example")) {
		t.Fatal("sealed blob must not expose plaintext connection parameters")
	}

	got, err := openConnState(buildID, keys, blob)
	if err != nil {
		t.Fatalf("openConnState: %v", err)
	}
	if got.Place != 2 || len(got.Conns) != 2 {
		t.Fatalf("got state %+v, want place=2 len=2", got)
	}

	tr, err := transportFromState(got)
	if err != nil {
		t.Fatalf("transportFromState: %v", err)
	}
	if tr.place() != 2 || !tr.edited {
		t.Fatalf("transport place=%d edited=%v, want place=2 edited=true", tr.place(), tr.edited)
	}

	// Tampered blob or mismatched buildID must fail authentication.
	bad := append([]byte(nil), blob...)
	bad[len(bad)-1] ^= 0xff
	if _, err := openConnState(buildID, keys, bad); err == nil {
		t.Fatal("expected error on tampered blob")
	}
	if _, err := openConnState([16]byte{0}, keys, blob); err == nil {
		t.Fatal("expected error on mismatched buildID")
	}
}
