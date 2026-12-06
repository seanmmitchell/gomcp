//go:build windows

package tools

import "os/exec"

func setProcessGroup(*exec.Cmd) {}

// killProcessGroup kills the command itself; Windows has no process groups
// in the POSIX sense, so children it started may survive.
func killProcessGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}

func owner(any) string { return "" }

func isRoot() bool { return false }
