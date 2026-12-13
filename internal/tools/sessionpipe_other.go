//go:build !windows

package tools

import (
	"context"
	"os"
	"os/exec"
)

func startSessionPipe(cmd *exec.Cmd, log *os.File) (startedPipe, error) {
	return startPipeCommand(cmd, log)
}

func (m *jobManager) startManagedPipe(_ context.Context, cmd *exec.Cmd, _ *os.File) (startedPipe, error) {
	return startManagedCommand(cmd)
}

func openManagedLog(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
}

func signalJobGroup(_ jobMeta, pid int, sig string) error {
	return signalGroup(pid, sig)
}
