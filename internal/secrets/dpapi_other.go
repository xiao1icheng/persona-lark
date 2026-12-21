//go:build !windows

// Author: xiaolicheng
package secrets

import "errors"

func dpapiAvailable() bool { return false }

func dpapiProtect(_ []byte) ([]byte, error) {
	return nil, errors.New("DPAPI is only supported on Windows")
}

func dpapiUnprotect(_ []byte) ([]byte, error) {
	return nil, errors.New("DPAPI is only supported on Windows")
}
