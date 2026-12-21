//go:build windows

// Author: xiaolicheng
package kbsync

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

var (
	kernel32KBLock = syscall.NewLazyDLL("kernel32.dll")
	procKBLockEx   = kernel32KBLock.NewProc("LockFileEx")
	procKBUnlockEx = kernel32KBLock.NewProc("UnlockFileEx")
)

const winKBLockExclusive = 0x00000002

func lockFile(lockPath string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, err
	}
	if isSymlink(lockPath) {
		return nil, errors.New("refusing symlink lock file")
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	var ol syscall.Overlapped
	r1, _, callErr := procKBLockEx.Call(f.Fd(), winKBLockExclusive, 0, 1, 0, uintptr(unsafe.Pointer(&ol)))
	if r1 == 0 {
		_ = f.Close()
		return nil, callErr
	}
	return f, nil
}

func unlockFile(f *os.File) {
	if f == nil {
		return
	}
	var ol syscall.Overlapped
	_, _, _ = procKBUnlockEx.Call(f.Fd(), 0, 1, 0, uintptr(unsafe.Pointer(&ol)))
	_ = f.Close()
}
