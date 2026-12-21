//go:build windows

// Author: xiaolicheng
package standalone

import "os/exec"

func configureCmd(_ *exec.Cmd) {}

func killProcessTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}

func applyLowPriority(_ *exec.Cmd) {}
