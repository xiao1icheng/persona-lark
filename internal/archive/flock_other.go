//go:build windows

// Author: xiaolicheng
package archive

import "os"

func lockFile(_ string, _ bool) (*os.File, error) { return nil, nil }
func unlockFile(_ *os.File)                       {}
