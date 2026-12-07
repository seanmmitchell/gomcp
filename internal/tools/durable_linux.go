package tools

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"syscall"
	"time"
)

var errPIDNamespace = errors.New("the durable worker and MCP server must share a PID namespace")

// workerPIDNamespace identifies the tmux listener from its kernel credentials.
// The peer PID is translated into our namespace (zero for an invisible peer).
// Comparing namespace identities also rejects a visible peer in a child namespace.
func workerPIDNamespace(ctx context.Context, socket string) (string, error) {
	conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", socket)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	raw, err := conn.(*net.UnixConn).SyscallConn()
	if err != nil {
		return "", err
	}
	var cred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return "", err
	}
	if credErr != nil {
		return "", credErr
	}
	if cred.Pid <= 0 {
		return "", errPIDNamespace
	}
	ns, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/pid", cred.Pid))
	if err != nil {
		return "", err
	}
	return ns, checkPIDNamespace(ns)
}

func checkPIDNamespace(worker string) error {
	self, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		return err
	}
	if self != worker {
		return errPIDNamespace
	}
	// /proc/<pid> must use the same numbering as SO_PEERCRED.
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return err
	}
	_, ids, ok := strings.Cut(string(status), "\nNStgid:")
	if ok {
		line, _, _ := strings.Cut(ids, "\n")
		if len(strings.Fields(line)) != 1 {
			return fmt.Errorf("%w (procfs uses a different PID namespace)", errPIDNamespace)
		}
	} else {
		// Kernels before 4.1 omit NStgid. PID 1 belongs to procfs's namespace.
		initNS, err := os.Readlink("/proc/1/ns/pid")
		if err != nil {
			return err
		}
		if initNS != self {
			return fmt.Errorf("%w (procfs uses a different PID namespace)", errPIDNamespace)
		}
	}
	return nil
}

func (m *jobManager) checkJobNamespace(ctx context.Context, j jobMeta) error {
	if !j.Durable {
		return nil
	}
	if j.PIDNamespace != "" {
		return checkPIDNamespace(j.PIDNamespace)
	}
	// Earlier records have no namespace. Verify their current worker
	// before using a recorded PID from one of those jobs.
	_, err := workerPIDNamespace(ctx, m.workerSocket())
	return err
}
