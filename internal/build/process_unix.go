//go:build unix

package build

import (
	"os/exec"
	"syscall"
)

// configureGitProcessGroup puts git and any child helpers (such as
// git-remote-https) in their own process group so cancellation kills the whole
// tree instead of leaving a child holding the output pipe open.
func configureGitProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
