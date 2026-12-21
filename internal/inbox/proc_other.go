//go:build !unix

package inbox

import "os/exec"

func configureBackgroundCmd(_ *exec.Cmd) {}
