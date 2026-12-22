package main

import (
	"strings"
	"testing"
)

func TestWindowsLinkMapRejectsInvalidInputs(t *testing.T) {
	if _, _, err := windowsLinkMap("bad.exe", []byte("not a PE binary")); err == nil {
		t.Fatal("expected error for non-PE input")
	}
	if got := peMachineLabel(0x9999); !strings.Contains(got, "0x9999") {
		t.Fatalf("unexpected fallback machine label %q", got)
	}
}
