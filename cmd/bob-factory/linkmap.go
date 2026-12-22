package main

import (
	"bytes"
	"cmp"
	"debug/gosym"
	"debug/pe"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const (
	linkMapSidecarKey = "link.map"
	linkMapMediaType  = "text/plain; charset=utf-8"

	go118PCLnTabMagic = 0xfffffff0
	go120PCLnTabMagic = 0xfffffff1
)

// windowsLinkMap extracts a linker-style function linkage map from a compiled
// Go Windows PE executable using its PE headers and embedded .gopclntab.
func windowsLinkMap(exeName string, bin []byte) ([]byte, int, error) {
	f, err := pe.NewFile(bytes.NewReader(bin))
	if err != nil {
		return nil, 0, fmt.Errorf("parse PE: %w", err)
	}
	defer func() { _ = f.Close() }()

	var (
		imageBase uint64
		entryRVA  uint32
		ptrSize   uint8
		addrWidth int
	)
	switch h := f.OptionalHeader.(type) {
	case *pe.OptionalHeader64:
		imageBase = h.ImageBase
		entryRVA = h.AddressOfEntryPoint
		ptrSize = 8
		addrWidth = 16
	case *pe.OptionalHeader32:
		imageBase = uint64(h.ImageBase)
		entryRVA = h.AddressOfEntryPoint
		ptrSize = 4
		addrWidth = 8
	default:
		return nil, 0, fmt.Errorf("unsupported PE optional header %T", f.OptionalHeader)
	}

	var textSect *pe.Section
	for _, s := range f.Sections {
		if strings.TrimRight(s.Name, "\x00") == ".text" {
			textSect = s
			break
		}
	}
	if textSect == nil {
		return nil, 0, errors.New("PE has no .text section")
	}

	pcln, err := findPEPclnTab(f, ptrSize)
	if err != nil {
		return nil, 0, err
	}

	textStart := imageBase + uint64(textSect.VirtualAddress)
	lt := gosym.NewLineTable(pcln, textStart)
	tbl, err := gosym.NewTable(nil, lt)
	if err != nil {
		return nil, 0, fmt.Errorf("parse gosym table: %w", err)
	}
	if len(tbl.Funcs) == 0 {
		return nil, 0, errors.New("gosym table contains no functions")
	}

	funcs := slices.Clone(tbl.Funcs)
	slices.SortFunc(funcs, func(a, b gosym.Func) int {
		return cmp.Compare(a.Entry, b.Entry)
	})

	var b bytes.Buffer
	fmt.Fprintf(&b, "Module:      %s\n", exeName)
	fmt.Fprintf(&b, "Machine:     %s\n", peMachineLabel(f.Machine))
	fmt.Fprintf(&b, "ImageBase:   0x%0*x\n", addrWidth, imageBase)
	fmt.Fprintf(&b, "EntryPoint:  0x%0*x (RVA 0x%08x)\n", addrWidth, imageBase+uint64(entryRVA), entryRVA)
	fmt.Fprintf(&b, "Functions:   %d\n", len(funcs))

	b.WriteString("\nSections:\n")
	b.WriteString("  Idx   Name      RVA         VirtSize    RawOffset   RawSize     Flags\n")
	for i, s := range f.Sections {
		name := strings.TrimRight(s.Name, "\x00")
		fmt.Fprintf(&b, "  %04d  %-8s  0x%08x  0x%08x  0x%08x  0x%08x  0x%08x\n",
			i+1, name, s.VirtualAddress, s.VirtualSize, s.Offset, s.Size, s.Characteristics)
	}

	b.WriteString("\n")
	if addrWidth == 16 {
		b.WriteString("Address        VA                  RVA         Size        Function\n")
	} else {
		b.WriteString("Address        VA          RVA         Size        Function\n")
	}
	for _, fn := range funcs {
		var rva uint64
		if fn.Entry >= imageBase {
			rva = fn.Entry - imageBase
		}
		var size uint64
		if fn.End > fn.Entry {
			size = fn.End - fn.Entry
		}
		sectIdx, sectOff := peSectionOffset(f.Sections, rva)
		fmt.Fprintf(&b, "%04d:%08x  0x%0*x  0x%08x  0x%08x  %s\n",
			sectIdx, sectOff, addrWidth, fn.Entry, rva, size, fn.Name)
	}
	return b.Bytes(), len(funcs), nil
}

func peMachineLabel(machine uint16) string {
	switch machine {
	case pe.IMAGE_FILE_MACHINE_AMD64:
		return "x64 (IMAGE_FILE_MACHINE_AMD64)"
	case pe.IMAGE_FILE_MACHINE_I386:
		return "x86 (IMAGE_FILE_MACHINE_I386)"
	case pe.IMAGE_FILE_MACHINE_ARM64:
		return "arm64 (IMAGE_FILE_MACHINE_ARM64)"
	default:
		return fmt.Sprintf("0x%04x", machine)
	}
}

func peSectionOffset(sections []*pe.Section, rva uint64) (int, uint64) {
	for i, s := range sections {
		base := uint64(s.VirtualAddress)
		span := uint64(max(s.VirtualSize, s.Size))
		if rva >= base && rva < base+span {
			return i + 1, rva - base
		}
	}
	return 0, rva
}

// findPEPclnTab locates the Go 1.18+ .gopclntab inside a PE's .gopclntab or
// .rdata section.
func findPEPclnTab(f *pe.File, ptrSize uint8) ([]byte, error) {
	step := int(ptrSize)
	minHdr := 8 + 8*step
	for _, want := range []string{".gopclntab", ".rdata"} {
		for _, s := range f.Sections {
			if strings.TrimRight(s.Name, "\x00") != want || s.Size == 0 {
				continue
			}
			if s.Characteristics&(pe.IMAGE_SCN_CNT_CODE|pe.IMAGE_SCN_MEM_EXECUTE) != 0 {
				continue
			}
			data, err := s.Data()
			if err != nil {
				continue
			}
			for off := 0; off+minHdr <= len(data); off += step {
				magic := binary.LittleEndian.Uint32(data[off : off+4])
				if magic != go120PCLnTabMagic && magic != go118PCLnTabMagic {
					continue
				}
				if validPEPclnHeader(data[off:], ptrSize) {
					return data[off:], nil
				}
			}
		}
	}
	return nil, errors.New("Go .gopclntab not found in PE")
}

func validPEPclnHeader(hdr []byte, ptrSize uint8) bool {
	hdrSize := 8 + 8*int(ptrSize)
	if len(hdr) < hdrSize {
		return false
	}
	if hdr[4] != 0 || hdr[5] != 0 || hdr[7] != ptrSize {
		return false
	}
	if minLC := hdr[6]; minLC != 1 && minLC != 2 && minLC != 4 {
		return false
	}
	word := func(i int) uint64 {
		off := 8 + i*int(ptrSize)
		if ptrSize == 4 {
			return uint64(binary.LittleEndian.Uint32(hdr[off : off+4]))
		}
		return binary.LittleEndian.Uint64(hdr[off : off+8])
	}
	nfunc := word(0)
	nfiles := word(1)
	funcnameOff := word(3)
	cuOff := word(4)
	filetabOff := word(5)
	pctabOff := word(6)
	pclnOff := word(7)

	rem := uint64(len(hdr))
	if nfunc == 0 || nfunc > 1_000_000 || nfiles > 1_000_000 {
		return false
	}
	if funcnameOff < uint64(hdrSize) || funcnameOff > uint64(hdrSize+64) {
		return false
	}
	if !(funcnameOff < cuOff && cuOff <= filetabOff && filetabOff <= pctabOff && pctabOff <= pclnOff) {
		return false
	}
	if pclnOff+8*nfunc+4 > rem {
		return false
	}
	return hdr[cuOff-1] == 0
}
