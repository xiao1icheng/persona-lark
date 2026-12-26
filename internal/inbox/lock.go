// Author: xiaolicheng
package inbox

import (
	"os"

	"github.com/xiao1icheng/persona-lark/internal/fsatomic"
)

func tryLockExclusive(f *os.File) error {
	return fsatomic.TryLockExclusiveFile(f)
}
