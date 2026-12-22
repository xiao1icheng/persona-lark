//go:build !unix

// Author: xiaolicheng
package accountpool

import "os"

func lockFile(_ string, _ bool) (*os.File, error) {
	return nil, nil
}

func unlockFile(_ *os.File) {}
