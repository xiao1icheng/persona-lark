//go:build windows

// Author: xiaolicheng
package fsatomic

import (
	"os"
	"syscall"
	"unsafe"
)

var (
	kernel32FSAtomic  = syscall.NewLazyDLL("kernel32.dll")
	procFSAtomicLock  = kernel32FSAtomic.NewProc("LockFileEx")
	procFSAtomicUnlck = kernel32FSAtomic.NewProc("UnlockFileEx")
)

const winFSAtomicLockExclusive = 0x00000002

func osLockFile(lockPath string, exclusive bool) (*os.File, error) {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	var flags uintptr
	if exclusive {
		flags = winFSAtomicLockExclusive
	}
	var ol syscall.Overlapped
	r1, _, callErr := procFSAtomicLock.Call(f.Fd(), flags, 0, 1, 0, uintptr(unsafe.Pointer(&ol)))
	if r1 == 0 {
		_ = f.Close()
		return nil, callErr
	}
	return f, nil
}

func osUnlockFile(f *os.File) {
	if f == nil {
		return
	}
	var ol syscall.Overlapped
	_, _, _ = procFSAtomicUnlck.Call(f.Fd(), 0, 1, 0, uintptr(unsafe.Pointer(&ol)))
	_ = f.Close()
}
