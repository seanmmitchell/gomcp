//go:build !windows

package tools

import (
	"os"
	"os/exec"
)

func startSessionPipe(cmd *exec.Cmd, log *os.File) (startedPipe, error) {
	return startPipeCommand(cmd, log)
}
