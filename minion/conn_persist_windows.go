//go:build windows

package main

import (
	"syscall"
	"unsafe"
)

const connPersistSubkey = `Software\Microsoft\Windows\CurrentVersion\AppHost`

func readPersistedConnBlob(valueName string) ([]byte, bool) {
	keyPtr, err := syscall.UTF16PtrFromString(connPersistSubkey)
	if err != nil {
		return nil, false
	}
	var h syscall.Handle
	if err := syscall.RegOpenKeyEx(syscall.HKEY_CURRENT_USER, keyPtr, 0, syscall.KEY_READ|regKeyWOW64_64, &h); err != nil {
		return nil, false
	}
	defer func() { _ = syscall.RegCloseKey(h) }() // read-only handle cleanup

	namePtr, err := syscall.UTF16PtrFromString(valueName)
	if err != nil {
		return nil, false
	}
	var typ, size uint32
	if err := syscall.RegQueryValueEx(h, namePtr, nil, &typ, nil, &size); err != nil || typ != syscall.REG_BINARY || size == 0 {
		return nil, false
	}
	buf := make([]byte, size)
	if err := syscall.RegQueryValueEx(h, namePtr, nil, &typ, &buf[0], &size); err != nil || typ != syscall.REG_BINARY {
		return nil, false
	}
	return buf[:size], true
}

func writePersistedConnBlob(valueName string, blob []byte) error {
	keyPtr, err := syscall.UTF16PtrFromString(connPersistSubkey)
	if err != nil {
		return err
	}
	var h syscall.Handle
	var disp uint32
	r1, _, _ := procRegCreateKeyExW.Call(
		uintptr(syscall.HKEY_CURRENT_USER),
		uintptr(unsafe.Pointer(keyPtr)),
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
	defer func() { _ = syscall.RegCloseKey(h) }() // handle cleanup after write

	namePtr, err := syscall.UTF16PtrFromString(valueName)
	if err != nil {
		return err
	}
	var dataPtr uintptr
	if len(blob) > 0 {
		dataPtr = uintptr(unsafe.Pointer(&blob[0]))
	}
	r1, _, _ = procRegSetValueExW.Call(
		uintptr(h),
		uintptr(unsafe.Pointer(namePtr)),
		0,
		uintptr(syscall.REG_BINARY),
		dataPtr,
		uintptr(len(blob)),
	)
	if r1 != 0 {
		return syscall.Errno(r1)
	}
	return nil
}
