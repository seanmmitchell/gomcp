//go:build !unix && !windows

package tools

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

func drainIdentity(context.Context, jobMeta) []byte { return nil }
func signalDrain(jobMeta, []byte, string) error     { return errors.New("process groups are unavailable") }

func setProcessGroup(*exec.Cmd) {}

func killProcessGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}

// stopProcessGroup kills the command at once: there is no SIGTERM to ask
// first. release has nothing to cancel.
func stopProcessGroup(cmd *exec.Cmd, _ time.Duration) (release func(), err error) {
	return func() {}, killProcessGroup(cmd)
}

func owner(any) string { return "" }

func isRoot() bool { return false }

// signalGroup can only kill on this platform: every signal ends the process.
func signalGroup(pid int, _ string) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}

// groupAlive is false: there are no process groups to outlive a leader.
func groupAlive(int) bool { return false }

// processAlive reports whether pid exists.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	// On Windows FindProcess opens a handle and fails for a dead process.
	_ = p.Release()
	return runtime.GOOS == "windows"
}

// processStartID is not available on this platform.
func processStartID(int) (string, bool) { return "", false }

// connRefused reports whether a dial failed because nothing listens there.
func connRefused(err error) bool {
	return err != nil && strings.Contains(err.Error(), "connection refused")
}

// quoteArgs does nothing here (see the Windows version).
func quoteArgs(*exec.Cmd) {}
