//go:build windows

// Author: xiaolicheng
package teamcollab

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

var (
	kernel32TeamLock = syscall.NewLazyDLL("kernel32.dll")
	procTeamLockEx   = kernel32TeamLock.NewProc("LockFileEx")
	procTeamUnlockEx = kernel32TeamLock.NewProc("UnlockFileEx")
)

const winTeamLockExclusive = 0x00000002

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
	r1, _, callErr := procTeamLockEx.Call(f.Fd(), winTeamLockExclusive, 0, 1, 0, uintptr(unsafe.Pointer(&ol)))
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
	_, _, _ = procTeamUnlockEx.Call(f.Fd(), 0, 1, 0, uintptr(unsafe.Pointer(&ol)))
	_ = f.Close()
}
