//go:build unix

package serve

import "syscall"

// commandRunning reports whether the process with this pid exists.
func commandRunning(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}
