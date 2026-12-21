//go:build windows

// Author: xiaolicheng
package diskgc

import (
	"syscall"
	"unsafe"
)

var (
	kernel32Disk          = syscall.NewLazyDLL("kernel32.dll")
	procGetDiskFreeSpaceW = kernel32Disk.NewProc("GetDiskFreeSpaceExW")
)

func diskSpaceBytes(target string) (freeBytes, totalBytes float64, ok bool) {
	ptr, err := syscall.UTF16PtrFromString(target)
	if err != nil {
		return 0, 0, false
	}
	var freeAvail, total, totalFree uint64
	r1, _, _ := procGetDiskFreeSpaceW.Call(
		uintptr(unsafe.Pointer(ptr)),
		uintptr(unsafe.Pointer(&freeAvail)),
		uintptr(unsafe.Pointer(&total)),
		uintptr(unsafe.Pointer(&totalFree)),
	)
	if r1 == 0 {
		return 0, 0, false
	}
	return float64(freeAvail), float64(total), true
}
