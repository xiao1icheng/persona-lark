// Author: xiaolicheng
//go:build !unix

package studio

import "os/exec"

func configureOAuthCmd(cmd *exec.Cmd) {}

func killOAuthCmdTree(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}
