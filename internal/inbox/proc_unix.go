//go:build unix

package inbox

import (
	"os/exec"
	"syscall"
	"time"
)

// configureBackgroundCmd isolates model drafter subprocesses in their own process group
// so context cancellation reaps the entire child tree without leaving orphan processes.
func configureBackgroundCmd(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 3 * time.Second
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
}
