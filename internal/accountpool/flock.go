// Author: xiaolicheng
package accountpool

import "github.com/xiao1icheng/persona-lark/internal/fsatomic"

func lockFile(lockPath string, exclusive bool) (*fsatomic.FileLock, error) {
	return fsatomic.Lock(lockPath, exclusive)
}

func unlockFile(f *fsatomic.FileLock) {
	if f != nil {
		f.Unlock()
	}
}
