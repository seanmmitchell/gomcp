//go:build windows

package tools

import (
	"os"
	"os/exec"
	"strconv"
)

func setProcessGroup(*exec.Cmd) {}

// killProcessGroup ends the command and every process it started.
func killProcessGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return killTree(cmd.Process.Pid)
}

// killTree ends pid and its descendants with taskkill /T, falling back to
// the process alone. Windows has no POSIX process groups or signals.
func killTree(pid int) error {
	if err := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid)).Run(); err == nil {
		return nil
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}

func owner(any) string { return "" }

func isRoot() bool { return false }

// signalGroup can only kill on Windows: every signal ends the process tree.
func signalGroup(pid int, _ string) error { return killTree(pid) }

// processAlive reports whether pid exists: on Windows FindProcess opens a
// handle, which fails for a process that has exited.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	_ = p.Release()
	return true
}
