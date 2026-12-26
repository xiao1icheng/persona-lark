//go:build unix

// Author: xiaolicheng
package fsatomic

import (
	"os"
	"syscall"
)

func osLockFile(lockPath string, exclusive bool) (*os.File, error) {
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_SH
	if exclusive {
		how = syscall.LOCK_EX
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func osUnlockFile(f *os.File) {
	if f == nil {
		return
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	_ = f.Close()
}

// TryLockExclusiveFile attempts a non-blocking exclusive OS file lock on an already-open file.
func TryLockExclusiveFile(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_NB|syscall.LOCK_EX)
}
