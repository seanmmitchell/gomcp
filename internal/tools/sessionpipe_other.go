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

func (m *jobManager) startManagedPipe(ctx context.Context, cmd *exec.Cmd, _ *os.File) (startedPipe, error) {
	p, err := startManagedCommand(cmd)
	if err != nil || cmd.Stdin != nil {
		return p, err
	}
	// CommandContext stops watching at Wait. If the shell left members
	// of its group behind, keep Stop connected while they hold the pipe.
	wait, pid := p.wait, p.pid
	var disarm func() bool
	stopped := make(chan struct{})
	p.wait = func() (int, int) {
		code, signal := wait()
		if ctx.Err() == nil && groupAlive(pid) {
			disarm = context.AfterFunc(ctx, func() {
				defer close(stopped)
				// The original leader was reaped. A live leader here
				// would mean a different group now owns the same ID.
				if !processAlive(pid) && groupAlive(pid) {
					release, _ := stopProcessGroup(cmd, killGrace)
					release()
				}
			})
		}
		return code, signal
	}
	p.releaseGroup = func() {
		if disarm != nil && !disarm() {
			<-stopped
		}
	}
	return p, nil
}

func openManagedLog(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
}

func signalJobGroup(_ jobMeta, pid int, sig string) error {
	return signalGroup(pid, sig)
}
