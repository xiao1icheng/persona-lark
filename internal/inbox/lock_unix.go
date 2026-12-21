//go:build !windows

// Author: xiaolicheng
package inbox

import (
	"os"
	"syscall"
)

func tryLockExclusive(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_NB|syscall.LOCK_EX)
}
