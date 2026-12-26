// Author: xiaolicheng
package teamcollab

import "github.com/xiao1icheng/persona-lark/internal/fsatomic"

func lockFile(lockPath string) (*fsatomic.FileLock, error) {
	return fsatomic.Lock(lockPath, true)
}

func unlockFile(f *fsatomic.FileLock) {
	if f != nil {
		f.Unlock()
	}
}
