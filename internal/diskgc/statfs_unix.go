//go:build !windows

// Author: xiaolicheng
package diskgc

import "syscall"

func diskSpaceBytes(target string) (freeBytes, totalBytes float64, ok bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(target, &st); err != nil {
		return 0, 0, false
	}
	return float64(st.Bavail) * float64(st.Bsize), float64(st.Blocks) * float64(st.Bsize), true
}
