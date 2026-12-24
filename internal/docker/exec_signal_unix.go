//go:build unix

package docker

import "syscall"

// signalExecProcess sends SIGTERM to a container exec's host PID if permitted.
func signalExecProcess(pid int) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(pid, syscall.SIGTERM) == nil
}
