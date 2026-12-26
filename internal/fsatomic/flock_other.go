//go:build !unix && !windows

// Author: xiaolicheng
package fsatomic

import "os"

func osLockFile(lockPath string, _ bool) (*os.File, error) {
	return os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
}

func osUnlockFile(f *os.File) {
	if f != nil {
		_ = f.Close()
	}
}

// TryLockExclusiveFile is a no-op fallback on unsupported platforms.
func TryLockExclusiveFile(_ *os.File) error {
	return nil
}
