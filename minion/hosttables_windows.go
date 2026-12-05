//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"runtime"
	"syscall"
	"unsafe"
)

var (
	procGetIPForwardTable2          = iphlpapi.NewProc("GetIpForwardTable2")
	procGetIPNetTable2              = iphlpapi.NewProc("GetIpNetTable2")
	procFreeMibTable                = iphlpapi.NewProc("FreeMibTable")
	wtsapi32                        = syscall.NewLazyDLL("wtsapi32.dll")
	procWTSEnumerateSessionsW       = wtsapi32.NewProc("WTSEnumerateSessionsW")
	procWTSQuerySessionInformationW = wtsapi32.NewProc("WTSQuerySessionInformationW")
	procWTSFreeMemory               = wtsapi32.NewProc("WTSFreeMemory")
)

// mibTable2 calls GetIpForwardTable2 or GetIpNetTable2 for every family and
// copies the table it allocates: its count, then rowSize bytes a row from 8.
func mibTable2(proc *syscall.LazyProc, rowSize int) ([]byte, error) {
	var table unsafe.Pointer
	if r, _, _ := proc.Call(0, uintptr(unsafe.Pointer(&table))); r != 0 {
		return nil, syscall.Errno(r)
	}
	defer func() { _, _, _ = procFreeMibTable.Call(uintptr(table)) }()
	n := *(*uint32)(table)
	return append([]byte(nil), unsafe.Slice((*byte)(table), mibTable2Rows+int(n)*rowSize)...), nil
}

func hostRoutes() ([]route, error) {
	b, err := mibTable2(procGetIPForwardTable2, forwardRow2Size)
	if err != nil {
		return nil, fmt.Errorf("GetIpForwardTable2: %w", err)
	}
	return parseForwardTable2(b, ifaceNames())
}

func hostNeighbors() ([]neighbor, error) {
	b, err := mibTable2(procGetIPNetTable2, netRow2Size)
	if err != nil {
		return nil, fmt.Errorf("GetIpNetTable2: %w", err)
	}
	return parseNetTable2(b)
}

// WTS_INFO_CLASS values a list asks for.
const (
	wtsClientName    = 10
	wtsClientAddress = 14
	wtsSessionInfo   = 24
)

// wtsSessionInfoW is WTS_SESSION_INFOW, laid out as C lays it out.
type wtsSessionInfoW struct {
	SessionID      uint32
	WinStationName *uint16
	State          uint32
}

// hostLogons lists the sessions that hold a user's logon: each one's
// WTSINFO, with the client's name and IPv4 address. A session whose
// information the minion may not read is listed by what enumerating them
// says (its station and state), where it is active or disconnected.
func hostLogons() ([]logon, error) {
	var list unsafe.Pointer
	var count uint32
	if r, _, err := procWTSEnumerateSessionsW.Call(0, 0, 1, uintptr(unsafe.Pointer(&list)), uintptr(unsafe.Pointer(&count))); r == 0 {
		return nil, fmt.Errorf("WTSEnumerateSessions: %w", err)
	}
	defer func() { _, _, _ = procWTSFreeMemory.Call(uintptr(list)) }()
	var out []logon
	for _, s := range unsafe.Slice((*wtsSessionInfoW)(list), count) {
		info, err := wtsQuery(s.SessionID, wtsSessionInfo)
		var w wtsInfo
		if err == nil {
			w, err = parseWTSInfo(info)
		}
		if err != nil {
			w = wtsInfo{id: s.SessionID, state: wtsStateName(s.State), station: utf16PtrString(s.WinStationName)}
			if w.state != "active" && w.state != "disconnected" {
				continue
			}
		} else if w.user == "" {
			continue
		}
		var client, address string
		if b, err := wtsQuery(s.SessionID, wtsClientName); err == nil {
			client = wString(b)
		}
		if b, err := wtsQuery(s.SessionID, wtsClientAddress); err == nil && len(b) >= 10 && b[0] == 2 {
			// WTS_CLIENT_ADDRESS: AF_INET, the address at Address[2:6].
			address = netip.AddrFrom4([4]byte(b[6:10])).String()
		}
		out = append(out, windowsLogon(w, client, address))
	}
	return out, nil
}

// wtsQuery is a session's information of class, copied.
func wtsQuery(id uint32, class uintptr) ([]byte, error) {
	var buf unsafe.Pointer
	var n uint32
	if r, _, err := procWTSQuerySessionInformationW.Call(0, uintptr(id), class, uintptr(unsafe.Pointer(&buf)), uintptr(unsafe.Pointer(&n))); r == 0 {
		return nil, err
	}
	defer func() { _, _, _ = procWTSFreeMemory.Call(uintptr(buf)) }()
	if buf == nil || n == 0 {
		return nil, nil
	}
	return append([]byte(nil), unsafe.Slice((*byte)(buf), n)...), nil
}

func utf16PtrString(p *uint16) string {
	if p == nil {
		return ""
	}
	n := 0
	for s := unsafe.Slice(p, 1<<16); n < len(s) && s[n] != 0; n++ {
	}
	return syscall.UTF16ToString(unsafe.Slice(p, n))
}

// The registry's views of HKLM (KEY_WOW64_64KEY, KEY_WOW64_32KEY), and the
// uninstall keys under them.
const (
	keyWOW6432Key = 0x0200
	uninstallKey  = `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`
	// errorNoMoreItems ends RegEnumKeyEx's keys.
	errorNoMoreItems syscall.Errno = 259
)

// hostSoftware reads the uninstall keys: the machine's in both views on a
// 64-bit Windows (its one on a 32-bit one), and the minion's user's.
func hostSoftware(context.Context) ([]pkg, error) {
	type view struct {
		root         syscall.Handle
		flags        uint32
		arch, source string
	}
	views := []view{{syscall.HKEY_LOCAL_MACHINE, 0, "32-bit", "machine"}}
	if windows64() {
		views = []view{{syscall.HKEY_LOCAL_MACHINE, keyWOW6464Key, "64-bit", "machine"}, {syscall.HKEY_LOCAL_MACHINE, keyWOW6432Key, "32-bit", "machine"}}
	}
	views = append(views, view{syscall.HKEY_CURRENT_USER, 0, "", "user"})
	var out []pkg
	opened := false
	for _, v := range views {
		ps, err := uninstallEntries(v.root, v.flags, v.arch, v.source)
		if err != nil {
			continue
		}
		opened = true
		out = append(out, ps...)
	}
	if !opened {
		return nil, errors.New(`no uninstall key reads (HKLM\` + uninstallKey + `)`)
	}
	return out, nil
}

// windows64 reports whether Windows is 64-bit: a 32-bit minion runs on one
// under WOW64.
func windows64() bool {
	if runtime.GOARCH != "386" {
		return true
	}
	var wow int32
	r, _, _ := procIsWow64Process.Call(uintptr(syscall.Handle(^uintptr(0))), uintptr(unsafe.Pointer(&wow)))
	return r != 0 && wow != 0
}

// uninstallEntries reads one view's uninstall key: each program as Apps &
// features lists it, with a name, not a system component, an update or a
// part of another.
func uninstallEntries(root syscall.Handle, flags uint32, arch, source string) ([]pkg, error) {
	path, _ := syscall.UTF16PtrFromString(uninstallKey)
	var h syscall.Handle
	if err := syscall.RegOpenKeyEx(root, path, 0, syscall.KEY_READ|flags, &h); err != nil {
		return nil, err
	}
	defer func() { _ = syscall.RegCloseKey(h) }()
	var out []pkg
	for i := uint32(0); ; i++ {
		buf := make([]uint16, 256)
		n := uint32(len(buf))
		if err := syscall.RegEnumKeyEx(h, i, &buf[0], &n, nil, nil, nil, nil); err != nil {
			if errors.Is(err, errorNoMoreItems) {
				break
			}
			continue
		}
		sub, _ := syscall.UTF16PtrFromString(syscall.UTF16ToString(buf[:n]))
		var k syscall.Handle
		if syscall.RegOpenKeyEx(h, sub, 0, syscall.KEY_QUERY_VALUE|flags, &k) != nil {
			continue
		}
		p, ok := uninstallEntry(k, arch, source)
		_ = syscall.RegCloseKey(k)
		if ok {
			out = append(out, p)
		}
	}
	return out, nil
}

func uninstallEntry(k syscall.Handle, arch, source string) (pkg, bool) {
	name := regString(k, "DisplayName")
	if name == "" || regDWORD(k, "SystemComponent") == 1 || regString(k, "ParentKeyName") != "" {
		return pkg{}, false
	}
	switch regString(k, "ReleaseType") {
	case "Update", "Hotfix", "Security Update", "Service Pack":
		return pkg{}, false
	}
	p := pkg{name: name, version: regString(k, "DisplayVersion"), publisher: regString(k, "Publisher"), arch: arch,
		installed: windowsDay(regString(k, "InstallDate")), source: source, size: -1}
	if kb := regDWORD(k, "EstimatedSize"); kb > 0 {
		p.size = kb << 10
	}
	return p, true
}

// regValue is a value's type and data, "" type 0 when it does not read.
func regValue(k syscall.Handle, name string) (uint32, []byte) {
	p, _ := syscall.UTF16PtrFromString(name)
	n := uint32(512)
	for range 4 {
		buf := make([]byte, max(n, 2))
		var typ uint32
		err := syscall.RegQueryValueEx(k, p, nil, &typ, &buf[0], &n)
		if err == nil {
			return typ, buf[:n]
		}
		if !errors.Is(err, syscall.ERROR_MORE_DATA) {
			return 0, nil
		}
	}
	return 0, nil
}

func regString(k syscall.Handle, name string) string {
	typ, b := regValue(k, name)
	if typ != syscall.REG_SZ && typ != syscall.REG_EXPAND_SZ {
		return ""
	}
	return wString(b)
}

// regDWORD is a REG_DWORD value; -1 when it is none.
func regDWORD(k syscall.Handle, name string) int64 {
	typ, b := regValue(k, name)
	if typ != syscall.REG_DWORD || len(b) < 4 {
		return -1
	}
	return int64(uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24)
}
