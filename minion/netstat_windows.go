//go:build windows

package main

import (
	"fmt"
	"syscall"
	"unsafe"
)

var (
	procGetExtendedTcpTable = iphlpapi.NewProc("GetExtendedTcpTable")
	procGetExtendedUdpTable = iphlpapi.NewProc("GetExtendedUdpTable")
)

const (
	afInet  = 2
	afInet6 = 23
	// tcpTableOwnerPIDAll: every TCP socket, listeners too, with its pid;
	// udpTableOwnerPID: every UDP socket with its pid.
	tcpTableOwnerPIDAll = 5
	udpTableOwnerPID    = 1
	errorInsufficient   = 122
)

// hostSockets reads every TCP and UDP socket of the host, IPv4 and IPv6,
// with the pid that holds it, from iphlpapi's owner tables.
func hostSockets() ([]sock, error) {
	var out []sock
	for _, q := range []struct {
		proto string
		proc  *syscall.LazyProc
		af    uintptr
		class uintptr
	}{
		{"tcp", procGetExtendedTcpTable, afInet, tcpTableOwnerPIDAll},
		{"tcp6", procGetExtendedTcpTable, afInet6, tcpTableOwnerPIDAll},
		{"udp", procGetExtendedUdpTable, afInet, udpTableOwnerPID},
		{"udp6", procGetExtendedUdpTable, afInet6, udpTableOwnerPID},
	} {
		b, err := ownerTable(q.proc, q.af, q.class)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", q.proto, err)
		}
		socks, err := parseMIBTable(q.proto, b)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", q.proto, err)
		}
		out = append(out, socks...)
	}
	return out, nil
}

// ownerTable calls GetExtendedTcpTable or GetExtendedUdpTable until its
// buffer holds the table (sockets come and go between two calls).
func ownerTable(proc *syscall.LazyProc, af, class uintptr) ([]byte, error) {
	size := uint32(16 << 10)
	for range 8 {
		b := make([]byte, size)
		r, _, _ := proc.Call(uintptr(unsafe.Pointer(&b[0])), uintptr(unsafe.Pointer(&size)), 0, af, class, 0)
		switch r {
		case 0:
			return b[:size], nil
		case errorInsufficient:
			size += 4 << 10
			continue
		}
		return nil, syscall.Errno(r)
	}
	return nil, syscall.Errno(errorInsufficient)
}
