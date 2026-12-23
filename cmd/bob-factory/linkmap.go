package main

import (
	"bytes"
	"cmp"
	"debug/elf"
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

type linkSection struct {
	idx       int
	name      string
	va        uint64
	rva       uint64
	virtSize  uint64
	rawOffset uint64
	rawSize   uint64
	flags     uint64
	alloc     bool
}

type binaryLinkInfo struct {
	format    string
	machine   string
	addrWidth int
	imageBase uint64
	entryVA   uint64
	entryRVA  uint64
	sections  []linkSection
	funcs     []gosym.Func
}

// buildLinkMap extracts a linker-style function linkage map from a compiled Go
// ELF or PE binary using its section headers and embedded .gopclntab.
func buildLinkMap(artifactName string, bin []byte) ([]byte, int, error) {
	info, err := parseBinaryLinkInfo(bin)
	if err != nil {
		return nil, 0, err
	}

	var b bytes.Buffer
	fmt.Fprintf(&b, "Module:      %s\n", artifactName)
	fmt.Fprintf(&b, "Format:      %s\n", info.format)
	fmt.Fprintf(&b, "Machine:     %s\n", info.machine)
	fmt.Fprintf(&b, "ImageBase:   0x%0*x\n", info.addrWidth, info.imageBase)
	fmt.Fprintf(&b, "EntryPoint:  0x%0*x (RVA 0x%08x)\n", info.addrWidth, info.entryVA, info.entryRVA)
	fmt.Fprintf(&b, "Functions:   %d\n", len(info.funcs))

	b.WriteString("\nSections:\n")
	if info.addrWidth == 16 {
		b.WriteString("  Idx   Name                    VA                  RVA         VirtSize    RawOffset   RawSize     Flags\n")
	} else {
		b.WriteString("  Idx   Name                    VA          RVA         VirtSize    RawOffset   RawSize     Flags\n")
	}
	for _, s := range info.sections {
		fmt.Fprintf(&b, "  %04d  %-22s  0x%0*x  0x%08x  0x%08x  0x%08x  0x%08x  0x%08x\n",
			s.idx, s.name, info.addrWidth, s.va, s.rva, s.virtSize, s.rawOffset, s.rawSize, s.flags)
	}

	b.WriteString("\n")
	if info.addrWidth == 16 {
		b.WriteString("Address        VA                  RVA         Size        Function\n")
	} else {
		b.WriteString("Address        VA          RVA         Size        Function\n")
	}
	for _, fn := range info.funcs {
		var rva uint64
		if fn.Entry >= info.imageBase {
			rva = fn.Entry - info.imageBase
		}
		var size uint64
		if fn.End > fn.Entry {
			size = fn.End - fn.Entry
		}
		sectIdx, sectOff := linkSectionOffset(info.sections, fn.Entry)
		fmt.Fprintf(&b, "%04d:%08x  0x%0*x  0x%08x  0x%08x  %s\n",
			sectIdx, sectOff, info.addrWidth, fn.Entry, rva, size, fn.Name)
	}
	return b.Bytes(), len(info.funcs), nil
}

func parseBinaryLinkInfo(bin []byte) (*binaryLinkInfo, error) {
	switch {
	case len(bin) >= 64 && bytes.HasPrefix(bin, []byte("\x7fELF")):
		return parseELFLinkInfo(bin)
	case len(bin) >= 64 && bytes.HasPrefix(bin, []byte("MZ")):
		return parsePELinkInfo(bin)
	default:
		return nil, errors.New("unsupported binary format (expected ELF or PE)")
	}
}

func parseELFLinkInfo(bin []byte) (*binaryLinkInfo, error) {
	f, err := elf.NewFile(bytes.NewReader(bin))
	if err != nil {
		return nil, fmt.Errorf("parse ELF: %w", err)
	}
	defer func() { _ = f.Close() }()

	var (
		ptrSize   uint8 = 8
		addrWidth       = 16
	)
	if f.Class == elf.ELFCLASS32 {
		ptrSize = 4
		addrWidth = 8
	}

	var (
		imageBase uint64
		haveLoad  bool
	)
	for _, p := range f.Progs {
		if p.Type != elf.PT_LOAD {
			continue
		}
		if !haveLoad || p.Vaddr < imageBase {
			imageBase = p.Vaddr
			haveLoad = true
		}
	}

	textSect := f.Section(".text")
	if textSect == nil {
		return nil, errors.New("ELF has no .text section")
	}

	var pcln []byte
	for _, name := range []string{".gopclntab", ".data.rel.ro.gopclntab"} {
		s := f.Section(name)
		if s == nil || s.Type == elf.SHT_NOBITS || s.FileSize == 0 {
			continue
		}
		data, err := s.Data()
		if err != nil {
			continue
		}
		if validPclnHeader(data, f.ByteOrder, ptrSize) {
			pcln = data
			break
		}
	}
	if pcln == nil {
		return nil, errors.New(".gopclntab not found in ELF")
	}

	lt := gosym.NewLineTable(pcln, textSect.Addr)
	tbl, err := gosym.NewTable(nil, lt)
	if err != nil {
		return nil, fmt.Errorf("parse ELF gosym table: %w", err)
	}
	if len(tbl.Funcs) == 0 {
		return nil, errors.New("ELF gosym table contains no functions")
	}

	funcs := slices.Clone(tbl.Funcs)
	slices.SortFunc(funcs, func(a, b gosym.Func) int {
		return cmp.Compare(a.Entry, b.Entry)
	})

	var sections []linkSection
	for i, s := range f.Sections {
		if i == 0 && s.Type == elf.SHT_NULL && s.Name == "" {
			continue
		}
		alloc := s.Flags&elf.SHF_ALLOC != 0
		var rva uint64
		if alloc && s.Addr >= imageBase {
			rva = s.Addr - imageBase
		}
		rawSize := s.FileSize
		if s.Type == elf.SHT_NOBITS {
			rawSize = 0
		}
		sections = append(sections, linkSection{
			idx:       i,
			name:      s.Name,
			va:        s.Addr,
			rva:       rva,
			virtSize:  s.Size,
			rawOffset: s.Offset,
			rawSize:   rawSize,
			flags:     uint64(s.Flags),
			alloc:     alloc,
		})
	}

	var entryRVA uint64
	if f.Entry >= imageBase {
		entryRVA = f.Entry - imageBase
	}
	return &binaryLinkInfo{
		format:    "ELF",
		machine:   elfMachineLabel(f.Machine),
		addrWidth: addrWidth,
		imageBase: imageBase,
		entryVA:   f.Entry,
		entryRVA:  entryRVA,
		sections:  sections,
		funcs:     funcs,
	}, nil
}

func parsePELinkInfo(bin []byte) (*binaryLinkInfo, error) {
	f, err := pe.NewFile(bytes.NewReader(bin))
	if err != nil {
		return nil, fmt.Errorf("parse PE: %w", err)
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
		return nil, fmt.Errorf("unsupported PE optional header %T", f.OptionalHeader)
	}

	var textSect *pe.Section
	for _, s := range f.Sections {
		if strings.TrimRight(s.Name, "\x00") == ".text" {
			textSect = s
			break
		}
	}
	if textSect == nil {
		return nil, errors.New("PE has no .text section")
	}

	pcln, err := findPEPclnTab(f, ptrSize)
	if err != nil {
		return nil, err
	}

	textStart := imageBase + uint64(textSect.VirtualAddress)
	lt := gosym.NewLineTable(pcln, textStart)
	tbl, err := gosym.NewTable(nil, lt)
	if err != nil {
		return nil, fmt.Errorf("parse PE gosym table: %w", err)
	}
	if len(tbl.Funcs) == 0 {
		return nil, errors.New("PE gosym table contains no functions")
	}

	funcs := slices.Clone(tbl.Funcs)
	slices.SortFunc(funcs, func(a, b gosym.Func) int {
		return cmp.Compare(a.Entry, b.Entry)
	})

	sections := make([]linkSection, 0, len(f.Sections))
	for i, s := range f.Sections {
		sections = append(sections, linkSection{
			idx:       i + 1,
			name:      strings.TrimRight(s.Name, "\x00"),
			va:        imageBase + uint64(s.VirtualAddress),
			rva:       uint64(s.VirtualAddress),
			virtSize:  uint64(s.VirtualSize),
			rawOffset: uint64(s.Offset),
			rawSize:   uint64(s.Size),
			flags:     uint64(s.Characteristics),
			alloc:     true,
		})
	}

	return &binaryLinkInfo{
		format:    "PE",
		machine:   peMachineLabel(f.Machine),
		addrWidth: addrWidth,
		imageBase: imageBase,
		entryVA:   imageBase + uint64(entryRVA),
		entryRVA:  uint64(entryRVA),
		sections:  sections,
		funcs:     funcs,
	}, nil
}

func linkSectionOffset(sections []linkSection, va uint64) (int, uint64) {
	for _, s := range sections {
		if !s.alloc {
			continue
		}
		span := max(s.virtSize, s.rawSize)
		if va >= s.va && va < s.va+span {
			return s.idx, va - s.va
		}
	}
	return 0, va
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

func elfMachineLabel(machine elf.Machine) string {
	switch machine {
	case elf.EM_X86_64:
		return "x86-64 (EM_X86_64)"
	case elf.EM_386:
		return "x86 (EM_386)"
	case elf.EM_AARCH64:
		return "AArch64 (EM_AARCH64)"
	case elf.EM_ARM:
		return "ARM (EM_ARM)"
	default:
		return machine.String()
	}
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
				if validPclnHeader(data[off:], binary.LittleEndian, ptrSize) {
					return data[off:], nil
				}
			}
		}
	}
	return nil, errors.New(".gopclntab not found in PE")
}

func validPclnHeader(hdr []byte, order binary.ByteOrder, ptrSize uint8) bool {
	hdrSize := 8 + 8*int(ptrSize)
	if len(hdr) < hdrSize {
		return false
	}
	magic := order.Uint32(hdr[0:4])
	if magic != go120PCLnTabMagic && magic != go118PCLnTabMagic {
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
			return uint64(order.Uint32(hdr[off : off+4]))
		}
		return order.Uint64(hdr[off : off+8])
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
	if funcnameOff >= cuOff || cuOff > filetabOff || filetabOff > pctabOff || pctabOff > pclnOff {
		return false
	}
	if pclnOff+8*nfunc+4 > rem {
		return false
	}
	return hdr[cuOff-1] == 0
}
