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
