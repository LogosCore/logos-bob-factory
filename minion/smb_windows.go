//go:build windows

package main

import (
	"fmt"
	"strings"
	"syscall"
	"unsafe"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

var (
	modNetapi32          = syscall.NewLazyDLL("netapi32.dll")
	procNetShareEnum     = modNetapi32.NewProc("NetShareEnum")
	procNetApiBufferFree = modNetapi32.NewProc("NetApiBufferFree")
)

// shareInfo1 matches Win32 SHARE_INFO_1 (lmshare.h).
type shareInfo1 struct {
	Netname *uint16
	Type    uint32
	Remark  *uint16
}

const (
	stypeDisktree = 0
	stypeMask     = 0xFF
)

// useAmbientWindowsShareFS reports whether a UNC path with a share segment
// should be handled by standard Windows OS file APIs (using the process or
// thread token) because no per-task credential was supplied.
func useAmbientWindowsShareFS(u uncPath, cred *protocol.Credential) bool {
	return cred == nil && u.Share != ""
}

// useAmbientWindowsServerEnum reports whether bare \\host share discovery
// should use Win32 NetShareEnum under the ambient Windows token.
func useAmbientWindowsServerEnum(cred *protocol.Credential) bool {
	return cred == nil
}

// ambientListShares enumerates disk shares on \\host using Win32 NetShareEnum.
func ambientListShares(host string) ([]smbShareInfo, error) {
	srv, err := syscall.UTF16PtrFromString(`\\` + host)
	if err != nil {
		return nil, err
	}
	var (
		buf        *shareInfo1
		entries    uint32
		total      uint32
		resume     uint32
		maxPrefLen = ^uint32(0) // MAX_PREFERRED_LENGTH
	)
	r0, _, _ := procNetShareEnum.Call(
		uintptr(unsafe.Pointer(srv)),
		1,
		uintptr(unsafe.Pointer(&buf)),
		uintptr(maxPrefLen),
		uintptr(unsafe.Pointer(&entries)),
		uintptr(unsafe.Pointer(&total)),
		uintptr(unsafe.Pointer(&resume)),
	)
	if buf != nil {
		// Freeing the NetAPI buffer on cleanup cannot be recovered from.
		defer func() { _, _, _ = procNetApiBufferFree.Call(uintptr(unsafe.Pointer(buf))) }()
	}
	if r0 != 0 {
		return nil, fmt.Errorf(`NetShareEnum \\%s: %w (error %d)`, host, syscall.Errno(r0), r0)
	}
	items := unsafe.Slice(buf, entries)
	out := make([]smbShareInfo, 0, len(items))
	for _, it := range items {
		if (it.Type & stypeMask) != stypeDisktree {
			continue
		}
		name := utf16PtrToString(it.Netname)
		if name == "" || strings.EqualFold(name, "IPC$") {
			continue
		}
		out = append(out, smbShareInfo{
			Name:    name,
			Comment: utf16PtrToString(it.Remark),
		})
	}
	return out, nil
}

func utf16PtrToString(p *uint16) string {
	if p == nil {
		return ""
	}
	var s []uint16
	for cur := p; *cur != 0; cur = (*uint16)(unsafe.Add(unsafe.Pointer(cur), 2)) {
		s = append(s, *cur)
		if len(s) >= 4096 {
			break
		}
	}
	return syscall.UTF16ToString(s)
}
