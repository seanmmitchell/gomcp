//go:build !unix

package serve

// commandRunning cannot tell: the pid a shell prints here (Git Bash on
// Windows) is its own, not the system's. It reports false.
func commandRunning(int) bool { return false }
