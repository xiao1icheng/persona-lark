//go:build windows

// Author: xiaolicheng
package codexpool

import (
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

var (
	kernel32PoolLock = syscall.NewLazyDLL("kernel32.dll")
	procPoolLockEx   = kernel32PoolLock.NewProc("LockFileEx")
	procPoolUnlockEx = kernel32PoolLock.NewProc("UnlockFileEx")
)

const winPoolLockExclusive = 0x00000002

func lockFile(lockPath string, exclusive bool) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	var flags uintptr
	if exclusive {
		flags = winPoolLockExclusive
	}
	var ol syscall.Overlapped
	r1, _, callErr := procPoolLockEx.Call(f.Fd(), flags, 0, 1, 0, uintptr(unsafe.Pointer(&ol)))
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
	_, _, _ = procPoolUnlockEx.Call(f.Fd(), 0, 1, 0, uintptr(unsafe.Pointer(&ol)))
	_ = f.Close()
}
