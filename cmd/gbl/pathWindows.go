// Copyright 2026-present lutme. All rights reserved.
// Use of this source code is governed by a MIT style
// license that can be found in the LICENSE file.

//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

// extendPath operates on the raw user value, keeping existing %VARIABLE%
// references intact. The current process PATH also contains machine entries
// and must never be written back as the user's PATH.
func extendPath(current, bin string) (string, error) {
	if onPath(current, bin) {
		return current, nil
	}
	if strings.ContainsAny(bin, "%;\x00") {
		return "", fmt.Errorf("cannot represent %q in the user PATH", bin)
	}
	if current != "" && !strings.HasSuffix(current, ";") {
		current += ";"
	}
	return current + bin, nil
}

// addUserPath changes only HKCU and retains the registry string type.
// Notify Explorer so newly opened terminals can inherit the updated value.
func addUserPath(_ string, bin string) error {
	env, _ := syscall.UTF16PtrFromString("Environment")
	name, _ := syscall.UTF16PtrFromString("Path")
	var key syscall.Handle
	if err := syscall.RegOpenKeyEx(syscall.HKEY_CURRENT_USER, env, 0, syscall.KEY_QUERY_VALUE|syscall.KEY_SET_VALUE, &key); err != nil {
		return err
	}
	defer func() { _ = syscall.RegCloseKey(key) }()

	var buf [32768]uint16
	size := uint32(len(buf) * 2)
	var kind uint32
	err := syscall.RegQueryValueEx(key, name, nil, &kind, (*byte)(unsafe.Pointer(&buf[0])), &size)
	if errors.Is(err, syscall.ERROR_FILE_NOT_FOUND) {
		kind, size = syscall.REG_EXPAND_SZ, 0
	} else if err != nil {
		return err
	}
	if (kind != syscall.REG_SZ && kind != syscall.REG_EXPAND_SZ) || size%2 != 0 {
		return errors.New("unexpected registry format for the user PATH")
	}
	current := syscall.UTF16ToString(buf[:size/2])
	next, err := extendPath(current, bin)
	if err != nil || next == current {
		return err
	}
	value, err := syscall.UTF16FromString(next)
	if err != nil {
		return err
	}
	if len(value) > len(buf) {
		return errors.New("user PATH would exceed the Windows environment variable limit")
	}
	system := filepath.Join(os.Getenv("SystemRoot"), "System32")
	set := syscall.NewLazyDLL(filepath.Join(system, "advapi32.dll")).NewProc("RegSetValueExW")
	status, _, _ := set.Call(uintptr(key), uintptr(unsafe.Pointer(name)), 0, uintptr(kind),
		uintptr(unsafe.Pointer(&value[0])), uintptr(len(value)*2))
	if status != 0 {
		return syscall.Errno(status)
	}

	const hwndBroadcast, wmSettingChange, abortIfHung = 0xffff, 0x001a, 0x0002
	send := syscall.NewLazyDLL(filepath.Join(system, "user32.dll")).NewProc("SendMessageTimeoutW")
	// PATH is already persisted. A timed-out notification is the best effort.
	_, _, _ = send.Call(hwndBroadcast, wmSettingChange, 0, uintptr(unsafe.Pointer(env)), abortIfHung, 1000, 0)
	return nil
}
