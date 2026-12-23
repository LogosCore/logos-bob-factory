package main

import (
	"debug/elf"
	"strings"
	"testing"
)

func TestBuildLinkMapRejectsInvalidInputs(t *testing.T) {
	if _, _, err := buildLinkMap("bad.bin", []byte("not an ELF or PE binary")); err == nil {
		t.Fatal("expected error for invalid binary input")
	}
	if got := peMachineLabel(0x9999); !strings.Contains(got, "0x9999") {
		t.Fatalf("unexpected fallback PE machine label %q", got)
	}
	if got := elfMachineLabel(elf.EM_RISCV); got == "" {
		t.Fatalf("unexpected empty fallback ELF machine label")
	}
}
