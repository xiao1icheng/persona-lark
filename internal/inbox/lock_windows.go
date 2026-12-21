//go:build windows

// Author: xiaolicheng
package inbox

import (
	"os"
	"syscall"
	"unsafe"
)

var (
	kernel32InboxLock = syscall.NewLazyDLL("kernel32.dll")
	procInboxLockFile = kernel32InboxLock.NewProc("LockFileEx")
)

const (
	winLockfileFailImmediately = 0x00000001
	winLockfileExclusiveLock   = 0x00000002
)

func tryLockExclusive(f *os.File) error {
	var ol syscall.Overlapped
	r1, _, err := procInboxLockFile.Call(
		f.Fd(),
		uintptr(winLockfileExclusiveLock|winLockfileFailImmediately),
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&ol)),
	)
	if r1 == 0 {
		return err
	}
	return nil
}
