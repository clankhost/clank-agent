//go:build !unix

package docker

// signalExecProcess is a no-op on platforms where host-PID signaling of Linux
// container processes is unavailable.
func signalExecProcess(_ int) bool {
	return false
}
