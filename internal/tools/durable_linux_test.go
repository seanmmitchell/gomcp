package tools

import (
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestDurableWorkerPIDNamespace(t *testing.T) {
	// In the child the listener is outside its PID namespace.
	const peerSocket = "GOMCP_TEST_PARENT_WORKER_SOCKET"
	if socket := os.Getenv(peerSocket); socket != "" {
		if _, err := workerPIDNamespace(t.Context(), socket); !errors.Is(err, errPIDNamespace) {
			t.Fatalf("worker outside the PID namespace: %v", err)
		}
		return
	}
	// Unix socket paths have a short byte limit.
	dir, err := os.MkdirTemp("/tmp", "gomcp-ns-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	m := newJobManager(filepath.Join(dir, "jobs"), "unused", "pipe", nil)
	listener, err := net.Listen("unix", m.workerSocket())
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	want, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		t.Fatal(err)
	}
	got, err := workerPIDNamespace(t.Context(), m.workerSocket())
	if err != nil || got != want {
		t.Fatalf("worker namespace = %q, %v; want %q", got, err, want)
	}
	if err := m.checkJobNamespace(t.Context(), jobMeta{Durable: true}); err != nil {
		t.Fatalf("checking an older job through its worker: %v", err)
	}
	t.Run("separate PID namespaces", func(t *testing.T) {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDurableWorkerPIDNamespace$")
		cmd.Env = append(os.Environ(), peerSocket+"="+m.workerSocket())
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWPID,
			UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
			GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
		}
		out, err := cmd.CombinedOutput()
		if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOSYS) {
			t.Skipf("host disallows unprivileged PID namespaces: %v", err)
		}
		if err != nil {
			t.Fatalf("child namespace: %v: %s", err, out)
		}
	})
	j := jobMeta{Durable: true, PIDNamespace: "pid:[different]", Launcher: &launchOwner{PID: os.Getpid()}, Started: time.Now()}
	if _, err := m.allocate(&j); err != nil {
		t.Fatal(err)
	}
	if err := m.checkJobNamespace(t.Context(), j); !errors.Is(err, errPIDNamespace) {
		t.Fatal(err)
	}
	if st := m.state(t.Context(), j); !st.Unknown || !strings.Contains(st.Text, errPIDNamespace.Error()) {
		t.Fatalf("foreign reservation: %+v", st)
	}
	if _, err := m.kill(t.Context(), j, "", true); err == nil {
		t.Fatal("removed a reservation from a different PID namespace")
	}
	// Simulate the worker reporting an owned, live pane across a restart.
	// Use an impossible PID so even a regression cannot signal a process.
	shim := filepath.Join(dir, "tmux")
	if err := os.WriteFile(shim, []byte("#!/bin/sh\necho '"+j.Session+" 0 2147483647 g'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	j.Launcher, j.Pane, j.PID = nil, "%1", 2147483647
	due := time.Now().Add(-time.Minute)
	j.Deadline = &due
	if err := publishNew(m.launchPath(j), j); err != nil {
		t.Fatal(err)
	}
	if st := m.state(t.Context(), j); !st.Unknown || st.PID != 0 || !strings.Contains(st.Text, errPIDNamespace.Error()) {
		t.Fatalf("foreign running job: %+v", st)
	}
	if _, err := m.kill(t.Context(), j, "TERM", false); err == nil || !strings.Contains(err.Error(), errPIDNamespace.Error()) {
		t.Fatalf("signalling a foreign job: %v", err)
	}
	if stopped := m.expire(t.Context()); len(stopped) != 0 {
		t.Fatalf("expired a job in a different namespace: %+v", stopped)
	}
}
