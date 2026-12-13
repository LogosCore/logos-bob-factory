//go:build windows

package main

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"github.com/logoscore/logos-golang-protocol/protocol"
)

const (
	regKeyWOW64_64         uint32 = 0x0100
	regOptionNonVolatile   uint32 = 0
	regErrNoMoreItems             = syscall.Errno(259)
	regErrPrivilegeNotHeld        = syscall.Errno(1314)
	regErrNotAllAssigned          = syscall.Errno(1300)
	sePrivilegeEnabled     uint32 = 0x00000002
)

var (
	regAdvapi32           = syscall.NewLazyDLL("advapi32.dll")
	procRegCreateKeyExW   = regAdvapi32.NewProc("RegCreateKeyExW")
	procRegDeleteKeyExW   = regAdvapi32.NewProc("RegDeleteKeyExW")
	procRegDeleteTreeW    = regAdvapi32.NewProc("RegDeleteTreeW")
	procRegSetValueExW    = regAdvapi32.NewProc("RegSetValueExW")
	procRegDeleteValueW   = regAdvapi32.NewProc("RegDeleteValueW")
	procRegEnumValueW     = regAdvapi32.NewProc("RegEnumValueW")
	procRegLoadKeyW       = regAdvapi32.NewProc("RegLoadKeyW")
	procRegUnLoadKeyW     = regAdvapi32.NewProc("RegUnLoadKeyW")
	procLookupPrivValueW  = regAdvapi32.NewProc("LookupPrivilegeValueW")
	procAdjustTokenPrivs  = regAdvapi32.NewProc("AdjustTokenPrivileges")
	regKernel32           = syscall.NewLazyDLL("kernel32.dll")
	procExpandEnvStringsW = regKernel32.NewProc("ExpandEnvironmentStringsW")

	offlineHiveMu sync.Mutex
)

const profileListKey = `SOFTWARE\Microsoft\Windows NT\CurrentVersion\ProfileList`

func hostRegUsers() ([]protocol.RegUser, error) {
	loaded := map[string]bool{}
	if subkeys, err := enumSubkeyNames(syscall.HKEY_USERS, ""); err == nil {
		for _, name := range subkeys {
			loaded[strings.ToUpper(name)] = true
		}
	}

	seen := map[string]bool{}
	var out []protocol.RegUser

	sids, err := enumSubkeyNames(syscall.HKEY_LOCAL_MACHINE, profileListKey)
	if err != nil {
		return nil, fmt.Errorf("read ProfileList: %w", err)
	}
	for _, sid := range sids {
		if !strings.HasPrefix(strings.ToUpper(sid), "S-1-") {
			continue
		}
		sidUpper := strings.ToUpper(sid)
		seen[sidUpper] = true
		profilePath := readRegStringValue(syscall.HKEY_LOCAL_MACHINE, profileListKey+`\`+sid, "ProfileImagePath")
		user := lookupSIDName(sid)
		out = append(out, protocol.RegUser{
			SID:         sid,
			User:        user,
			ProfilePath: profilePath,
			Loaded:      loaded[sidUpper],
		})
	}
	for sidUpper := range loaded {
		if seen[sidUpper] || !strings.HasPrefix(sidUpper, "S-1-") || strings.HasSuffix(sidUpper, "_CLASSES") {
			continue
		}
		out = append(out, protocol.RegUser{
			SID:    sidUpper,
			User:   lookupSIDName(sidUpper),
			Loaded: true,
		})
	}
	return out, nil
}

type regTarget struct {
	root    syscall.Handle
	subPath string
	sid     string
	user    string
	cleanup func()
}

func (rt *regTarget) close() {
	if rt != nil && rt.cleanup != nil {
		rt.cleanup()
	}
}

func resolveRegTarget(normPath, targetUser string) (*regTarget, int, error) {
	hive, subPath, _ := strings.Cut(normPath, `\`)
	switch hive {
	case "HKCR":
		return &regTarget{root: syscall.HKEY_CLASSES_ROOT, subPath: subPath}, 0, nil
	case "HKLM":
		return &regTarget{root: syscall.HKEY_LOCAL_MACHINE, subPath: subPath}, 0, nil
	case "HKU":
		return &regTarget{root: syscall.HKEY_USERS, subPath: subPath}, 0, nil
	case "HKCC":
		return &regTarget{root: syscall.HKEY_CURRENT_CONFIG, subPath: subPath}, 0, nil
	case "HKCU":
		ownSID, ownUser := currentTokenUser()
		targetUser = strings.TrimSpace(targetUser)
		if targetUser == "" {
			return &regTarget{root: syscall.HKEY_CURRENT_USER, subPath: subPath, sid: ownSID, user: ownUser}, 0, nil
		}
		targetSID, resolvedUser, err := resolveUserToSID(targetUser)
		if err != nil {
			return nil, protocol.ListingErrNotFound, err
		}
		if ownSID != "" && strings.EqualFold(targetSID, ownSID) {
			return &regTarget{root: syscall.HKEY_CURRENT_USER, subPath: subPath, sid: ownSID, user: ownUser}, 0, nil
		}
		// Check if HKEY_USERS\<targetSID> is currently loaded.
		var testHandle syscall.Handle
		sidPtr, err := syscall.UTF16PtrFromString(targetSID)
		if err != nil {
			return nil, protocol.ListingErrOther, err
		}
		openErr := syscall.RegOpenKeyEx(syscall.HKEY_USERS, sidPtr, 0, syscall.KEY_READ|regKeyWOW64_64, &testHandle)
		if openErr == nil {
			_ = syscall.RegCloseKey(testHandle)
			fullSub := targetSID
			if subPath != "" {
				fullSub = targetSID + `\` + subPath
			}
			return &regTarget{root: syscall.HKEY_USERS, subPath: fullSub, sid: targetSID, user: resolvedUser}, 0, nil
		}
		if errors.Is(openErr, syscall.ERROR_ACCESS_DENIED) {
			return &regTarget{sid: targetSID, user: resolvedUser}, protocol.ListingErrDenied, openErr
		}
		if !errors.Is(openErr, syscall.ERROR_FILE_NOT_FOUND) {
			return &regTarget{sid: targetSID, user: resolvedUser}, regErrCode(openErr), openErr
		}
		// Hive is offline: attempt to mount <ProfileImagePath>\NTUSER.DAT via RegLoadKeyW.
		tmpKey, cleanup, mountErr := mountOfflineUserHive(targetSID)
		if mountErr != nil {
			code := protocol.ListingErrDenied
			if !errors.Is(mountErr, syscall.ERROR_ACCESS_DENIED) && !errors.Is(mountErr, regErrPrivilegeNotHeld) {
				code = protocol.ListingErrOther
			}
			return &regTarget{sid: targetSID, user: resolvedUser}, code, fmt.Errorf("user hive is not loaded: %w", mountErr)
		}
		fullSub := tmpKey
		if subPath != "" {
			fullSub = tmpKey + `\` + subPath
		}
		return &regTarget{root: syscall.HKEY_USERS, subPath: fullSub, sid: targetSID, user: resolvedUser, cleanup: cleanup}, 0, nil
	default:
		return nil, protocol.ListingErrOther, fmt.Errorf("unknown registry hive %q", hive)
	}
}

func hostRegReadKey(normPath, targetUser string) (regReadResult, error) {
	rt, errCode, err := resolveRegTarget(normPath, targetUser)
	if err != nil {
		res := regReadResult{errCode: errCode, errMsg: err.Error()}
		if rt != nil {
			res.sid, res.user = rt.sid, rt.user
		}
		return res, err
	}
	defer rt.close()

	h, err := openRegKey(rt.root, rt.subPath, syscall.KEY_READ|regKeyWOW64_64)
	if err != nil {
		return regReadResult{
			sid:     rt.sid,
			user:    rt.user,
			errCode: regErrCode(err),
			errMsg:  err.Error(),
		}, err
	}
	defer func() { _ = syscall.RegCloseKey(h) }()

	var subkeyCount, maxSubkeyLen, valueCount, maxValNameLen, maxValDataLen uint32
	var lastWrite syscall.Filetime
	if err := syscall.RegQueryInfoKey(h, nil, nil, nil, &subkeyCount, &maxSubkeyLen, nil,
		&valueCount, &maxValNameLen, &maxValDataLen, nil, &lastWrite); err != nil {
		return regReadResult{
			sid:     rt.sid,
			user:    rt.user,
			errCode: regErrCode(err),
			errMsg:  err.Error(),
		}, err
	}
	res := regReadResult{
		sid:      rt.sid,
		user:     rt.user,
		modified: filetimeUnixPtr(lastWrite),
	}

	// Enumerate subkeys.
	nameBuf := make([]uint16, max(maxSubkeyLen+1, 256))
	for i := uint32(0); ; i++ {
		n := uint32(len(nameBuf))
		var ft syscall.Filetime
		err := syscall.RegEnumKeyEx(h, i, &nameBuf[0], &n, nil, nil, nil, &ft)
		if errors.Is(err, regErrNoMoreItems) {
			break
		}
		if errors.Is(err, syscall.ERROR_MORE_DATA) {
			nameBuf = make([]uint16, len(nameBuf)*2)
			i--
			continue
		}
		if err != nil {
			break
		}
		res.subkeys = append(res.subkeys, protocol.RegSubkeyWire{
			Name:     syscall.UTF16ToString(nameBuf[:n]),
			Modified: filetimeUnixPtr(ft),
		})
	}

	// Enumerate values.
	valNameBuf := make([]uint16, max(maxValNameLen+1, 256))
	dataCap := min(max(maxValDataLen, 256), 1<<20)
	valDataBuf := make([]byte, dataCap)
	for i := uint32(0); ; i++ {
		nameLen := uint32(len(valNameBuf))
		dataLen := uint32(len(valDataBuf))
		var typ uint32
		r1, _, _ := procRegEnumValueW.Call(
			uintptr(h),
			uintptr(i),
			uintptr(unsafe.Pointer(&valNameBuf[0])),
			uintptr(unsafe.Pointer(&nameLen)),
			0,
			uintptr(unsafe.Pointer(&typ)),
			uintptr(unsafe.Pointer(&valDataBuf[0])),
			uintptr(unsafe.Pointer(&dataLen)),
		)
		err := syscall.Errno(r1)
		if err == regErrNoMoreItems {
			break
		}
		if err == syscall.ERROR_MORE_DATA {
			if nameLen >= uint32(len(valNameBuf)) {
				valNameBuf = make([]uint16, nameLen+2)
			}
			if dataLen > uint32(len(valDataBuf)) {
				if dataLen <= 4<<20 {
					valDataBuf = make([]byte, dataLen)
				} else {
					// Value is larger than 4 MiB: read only its metadata (truncated, no inline data).
					name := syscall.UTF16ToString(valNameBuf[:nameLen])
					sz := uint64(dataLen)
					res.values = append(res.values, protocol.RegValueWire{
						Name:      name,
						Type:      uint64(typ),
						Size:      &sz,
						Truncated: true,
					})
					continue
				}
			}
			i--
			continue
		}
		if err != 0 {
			break
		}
		name := syscall.UTF16ToString(valNameBuf[:nameLen])
		res.values = append(res.values, decodeRegValueWire(name, typ, valDataBuf[:dataLen]))
	}
	return res, nil
}

func hostRegCreateKey(normPath, targetUser string) error {
	rt, _, err := resolveRegTarget(normPath, targetUser)
	if err != nil {
		return err
	}
	defer rt.close()
	if rt.subPath == "" {
		return nil
	}
	subPtr, err := syscall.UTF16PtrFromString(rt.subPath)
	if err != nil {
		return err
	}
	var h syscall.Handle
	var disp uint32
	r1, _, _ := procRegCreateKeyExW.Call(
		uintptr(rt.root),
		uintptr(unsafe.Pointer(subPtr)),
		0,
		0,
		uintptr(regOptionNonVolatile),
		uintptr(syscall.KEY_WRITE|regKeyWOW64_64),
		0,
		uintptr(unsafe.Pointer(&h)),
		uintptr(unsafe.Pointer(&disp)),
	)
	if r1 != 0 {
		return syscall.Errno(r1)
	}
	_ = syscall.RegCloseKey(h)
	return nil
}

func hostRegDeleteKey(normPath string, recursive bool, targetUser string) error {
	rt, _, err := resolveRegTarget(normPath, targetUser)
	if err != nil {
		return err
	}
	defer rt.close()
	if rt.subPath == "" {
		return errors.New("cannot delete a registry hive root")
	}
	subPtr, err := syscall.UTF16PtrFromString(rt.subPath)
	if err != nil {
		return err
	}
	if recursive {
		r1, _, _ := procRegDeleteTreeW.Call(uintptr(rt.root), uintptr(unsafe.Pointer(subPtr)))
		if r1 != 0 {
			return syscall.Errno(r1)
		}
		// RegDeleteTreeW removes children and the key itself on Windows Vista+.
		return nil
	}
	r1, _, _ := procRegDeleteKeyExW.Call(
		uintptr(rt.root),
		uintptr(unsafe.Pointer(subPtr)),
		uintptr(regKeyWOW64_64),
		0,
	)
	if r1 != 0 {
		return syscall.Errno(r1)
	}
	return nil
}

func hostRegSetValue(normPath, name string, arg *protocol.RegValueArg, targetUser string) error {
	typ, data, err := encodeRegValueBytes(arg)
	if err != nil {
		return err
	}
	rt, _, err := resolveRegTarget(normPath, targetUser)
	if err != nil {
		return err
	}
	defer rt.close()

	var h syscall.Handle
	if rt.subPath == "" {
		h, err = openRegKey(rt.root, "", syscall.KEY_SET_VALUE|regKeyWOW64_64)
		if err != nil {
			return err
		}
	} else {
		subPtr, err := syscall.UTF16PtrFromString(rt.subPath)
		if err != nil {
			return err
		}
		var disp uint32
		r1, _, _ := procRegCreateKeyExW.Call(
			uintptr(rt.root),
			uintptr(unsafe.Pointer(subPtr)),
			0,
			0,
			uintptr(regOptionNonVolatile),
			uintptr(syscall.KEY_SET_VALUE|regKeyWOW64_64),
			0,
			uintptr(unsafe.Pointer(&h)),
			uintptr(unsafe.Pointer(&disp)),
		)
		if r1 != 0 {
			return syscall.Errno(r1)
		}
	}
	defer func() { _ = syscall.RegCloseKey(h) }()

	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return err
	}
	var dataPtr uintptr
	if len(data) > 0 {
		dataPtr = uintptr(unsafe.Pointer(&data[0]))
	}
	r1, _, _ := procRegSetValueExW.Call(
		uintptr(h),
		uintptr(unsafe.Pointer(namePtr)),
		0,
		uintptr(typ),
		dataPtr,
		uintptr(len(data)),
	)
	if r1 != 0 {
		return syscall.Errno(r1)
	}
	return nil
}

func hostRegDeleteValue(normPath, name, targetUser string) error {
	rt, _, err := resolveRegTarget(normPath, targetUser)
	if err != nil {
		return err
	}
	defer rt.close()
	h, err := openRegKey(rt.root, rt.subPath, syscall.KEY_SET_VALUE|regKeyWOW64_64)
	if err != nil {
		return err
	}
	defer func() { _ = syscall.RegCloseKey(h) }()

	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return err
	}
	r1, _, _ := procRegDeleteValueW.Call(uintptr(h), uintptr(unsafe.Pointer(namePtr)))
	if r1 != 0 {
		return syscall.Errno(r1)
	}
	return nil
}

func openRegKey(root syscall.Handle, subPath string, access uint32) (syscall.Handle, error) {
	var subPtr *uint16
	if subPath != "" {
		var err error
		subPtr, err = syscall.UTF16PtrFromString(subPath)
		if err != nil {
			return 0, err
		}
	}
	var h syscall.Handle
	if err := syscall.RegOpenKeyEx(root, subPtr, 0, access, &h); err != nil {
		return 0, err
	}
	return h, nil
}

func enumSubkeyNames(root syscall.Handle, subPath string) ([]string, error) {
	h, err := openRegKey(root, subPath, syscall.KEY_ENUMERATE_SUB_KEYS|syscall.KEY_QUERY_VALUE|regKeyWOW64_64)
	if err != nil {
		return nil, err
	}
	defer func() { _ = syscall.RegCloseKey(h) }()
	buf := make([]uint16, 256)
	var names []string
	for i := uint32(0); ; i++ {
		n := uint32(len(buf))
		err := syscall.RegEnumKeyEx(h, i, &buf[0], &n, nil, nil, nil, nil)
		if errors.Is(err, regErrNoMoreItems) {
			break
		}
		if errors.Is(err, syscall.ERROR_MORE_DATA) {
			buf = make([]uint16, len(buf)*2)
			i--
			continue
		}
		if err != nil {
			return names, err
		}
		names = append(names, syscall.UTF16ToString(buf[:n]))
	}
	return names, nil
}

func readRegStringValue(root syscall.Handle, subPath, valueName string) string {
	h, err := openRegKey(root, subPath, syscall.KEY_QUERY_VALUE|regKeyWOW64_64)
	if err != nil {
		return ""
	}
	defer func() { _ = syscall.RegCloseKey(h) }()
	namePtr, err := syscall.UTF16PtrFromString(valueName)
	if err != nil {
		return ""
	}
	var typ, n uint32
	if err := syscall.RegQueryValueEx(h, namePtr, nil, &typ, nil, &n); err != nil || n == 0 {
		return ""
	}
	buf := make([]byte, n)
	if err := syscall.RegQueryValueEx(h, namePtr, nil, &typ, &buf[0], &n); err != nil {
		return ""
	}
	return strings.TrimRight(decodeUTF16LE(buf[:n]), "\x00")
}

func currentTokenUser() (string, string) {
	p, err := syscall.GetCurrentProcess()
	if err != nil {
		return "", ""
	}
	var tok syscall.Token
	if err := syscall.OpenProcessToken(p, syscall.TOKEN_QUERY, &tok); err != nil {
		return "", ""
	}
	defer func() { _ = tok.Close() }()
	tu, err := tok.GetTokenUser()
	if err != nil || tu == nil || tu.User.Sid == nil {
		return "", ""
	}
	sidStr, _ := tu.User.Sid.String()
	account, domain, _, err := tu.User.Sid.LookupAccount("")
	user := ""
	if err == nil {
		if domain != "" {
			user = domain + `\` + account
		} else {
			user = account
		}
	}
	return sidStr, user
}

func lookupSIDName(sidStr string) string {
	sid, err := syscall.StringToSid(sidStr)
	if err != nil {
		return ""
	}
	account, domain, _, err := sid.LookupAccount("")
	if err != nil {
		return ""
	}
	if domain != "" {
		return domain + `\` + account
	}
	return account
}

func resolveUserToSID(target string) (string, string, error) {
	if strings.HasPrefix(strings.ToUpper(target), "S-1-") {
		if _, err := syscall.StringToSid(target); err != nil {
			return "", "", fmt.Errorf("invalid SID %q: %w", target, err)
		}
		return strings.ToUpper(target), lookupSIDName(target), nil
	}
	sid, domain, _, err := syscall.LookupSID("", target)
	if err != nil {
		return "", "", fmt.Errorf("lookup user %q: %w", target, err)
	}
	sidStr, err := sid.String()
	if err != nil {
		return "", "", err
	}
	name := target
	if account, dom, _, lerr := sid.LookupAccount(""); lerr == nil {
		if dom != "" {
			name = dom + `\` + account
		} else if domain != "" {
			name = domain + `\` + account
		} else {
			name = account
		}
	}
	return strings.ToUpper(sidStr), name, nil
}

func mountOfflineUserHive(sid string) (string, func(), error) {
	profilePath := readRegStringValue(syscall.HKEY_LOCAL_MACHINE, profileListKey+`\`+sid, "ProfileImagePath")
	if profilePath == "" {
		return "", nil, errors.New("profile path not found in ProfileList")
	}
	expanded := expandEnvStrings(profilePath)
	ntuser := filepath.Join(expanded, "NTUSER.DAT")

	offlineHiveMu.Lock()
	if err := enablePrivileges("SeBackupPrivilege", "SeRestorePrivilege"); err != nil {
		offlineHiveMu.Unlock()
		return "", nil, err
	}
	tmpKey := "logos_tmp_" + strings.ReplaceAll(sid, "-", "_")
	subPtr, err := syscall.UTF16PtrFromString(tmpKey)
	if err != nil {
		offlineHiveMu.Unlock()
		return "", nil, err
	}
	filePtr, err := syscall.UTF16PtrFromString(ntuser)
	if err != nil {
		offlineHiveMu.Unlock()
		return "", nil, err
	}
	r1, _, _ := procRegLoadKeyW.Call(
		uintptr(syscall.HKEY_USERS),
		uintptr(unsafe.Pointer(subPtr)),
		uintptr(unsafe.Pointer(filePtr)),
	)
	if r1 != 0 {
		offlineHiveMu.Unlock()
		return "", nil, syscall.Errno(r1)
	}
	cleanup := func() {
		_, _, _ = procRegUnLoadKeyW.Call(uintptr(syscall.HKEY_USERS), uintptr(unsafe.Pointer(subPtr)))
		offlineHiveMu.Unlock()
	}
	return tmpKey, cleanup, nil
}

func expandEnvStrings(s string) string {
	src, err := syscall.UTF16PtrFromString(s)
	if err != nil {
		return s
	}
	buf := make([]uint16, 512)
	r1, _, _ := procExpandEnvStringsW.Call(
		uintptr(unsafe.Pointer(src)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
	)
	if r1 == 0 {
		return s
	}
	if int(r1) > len(buf) {
		buf = make([]uint16, r1)
		r1, _, _ = procExpandEnvStringsW.Call(
			uintptr(unsafe.Pointer(src)),
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(len(buf)),
		)
		if r1 == 0 {
			return s
		}
	}
	return syscall.UTF16ToString(buf)
}

type luid struct {
	LowPart  uint32
	HighPart int32
}

type luidAndAttributes struct {
	Luid       luid
	Attributes uint32
}

type tokenPrivileges struct {
	PrivilegeCount uint32
	Privileges     [1]luidAndAttributes
}

func enablePrivileges(names ...string) error {
	p, err := syscall.GetCurrentProcess()
	if err != nil {
		return err
	}
	var tok syscall.Token
	if err := syscall.OpenProcessToken(p, syscall.TOKEN_ADJUST_PRIVILEGES|syscall.TOKEN_QUERY, &tok); err != nil {
		return err
	}
	defer func() { _ = tok.Close() }()
	for _, name := range names {
		namePtr, err := syscall.UTF16PtrFromString(name)
		if err != nil {
			return err
		}
		var id luid
		r1, _, lastErr := procLookupPrivValueW.Call(0, uintptr(unsafe.Pointer(namePtr)), uintptr(unsafe.Pointer(&id)))
		if r1 == 0 {
			return lastErr
		}
		tp := tokenPrivileges{
			PrivilegeCount: 1,
			Privileges:     [1]luidAndAttributes{{Luid: id, Attributes: sePrivilegeEnabled}},
		}
		r1, _, lastErr = procAdjustTokenPrivs.Call(
			uintptr(tok),
			0,
			uintptr(unsafe.Pointer(&tp)),
			0,
			0,
			0,
		)
		if r1 == 0 {
			return lastErr
		}
		if lastErr == regErrNotAllAssigned {
			return regErrPrivilegeNotHeld
		}
	}
	return nil
}

func filetimeUnixPtr(ft syscall.Filetime) *int64 {
	if ft.HighDateTime == 0 && ft.LowDateTime == 0 {
		return nil
	}
	sec := ft.Nanoseconds() / 1e9
	return &sec
}

func regErrCode(err error) int {
	switch {
	case errors.Is(err, syscall.ERROR_ACCESS_DENIED), errors.Is(err, regErrPrivilegeNotHeld):
		return protocol.ListingErrDenied
	case errors.Is(err, syscall.ERROR_FILE_NOT_FOUND):
		return protocol.ListingErrNotFound
	default:
		return protocol.ListingErrOther
	}
}
