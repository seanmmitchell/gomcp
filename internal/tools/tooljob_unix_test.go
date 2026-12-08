//go:build unix

package tools

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"
)

func TestNativeJobKillStopsHelperGroup(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "writers")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	fd, err := syscall.Open(fifo, syscall.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fd)
	// Both the helper and its child hold the FIFO open. EOF proves that
	// both ended, including on hosts that briefly retain orphan zombies.
	ready := filepath.Join(dir, "started")
	t.Setenv("TEST_FIFO", fifo)
	t.Setenv("TEST_READY", ready)
	helper := "#!/bin/sh\nexec 3>\"$TEST_FIFO\"\nsleep 20 &\necho started >\"$TEST_READY\"\nwait\n"
	if err := os.WriteFile(filepath.Join(dir, "journalctl"), []byte(helper), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	cfg := Config{DataDir: t.TempDir(), JobBackend: "pipe"}
	id := jobID(t, ok(t, connect(t, cfg), "journal", map[string]any{"background": true}))
	other := connect(t, cfg)
	ok(t, other, "wait_for", map[string]any{"file": ready, "timeout": 10})
	var b [1]byte
	if _, err := syscall.Read(fd, b[:]); !errors.Is(err, syscall.EAGAIN) {
		t.Fatalf("helper never held the FIFO open: %v", err)
	}
	contains(t, ok(t, other, "job_kill", map[string]any{"id": id, "signal": "KILL"}), "SIGKILL")
	for until := time.Now().Add(3 * time.Second); ; {
		n, err := syscall.Read(fd, b[:])
		if n == 0 && err == nil {
			break
		}
		if !errors.Is(err, syscall.EAGAIN) || time.Now().After(until) {
			t.Fatalf("native helper or descendant survived KILL: read %d, %v", n, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestNativeForegroundTimeoutReportsPartialResult(t *testing.T) {
	dir := t.TempDir()
	name := "netstat"
	if runtime.GOOS == "linux" {
		name = "ip"
	}
	// network_info normally omits a section whose helper failed and still
	// returns the available interface data. A call deadline is an error.
	started := filepath.Join(dir, "started")
	t.Setenv("TEST_STARTED", started)
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n: >\"$TEST_STARTED\"\nexec sleep 10\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	fails(t, connect(t, Config{}), "network_info", map[string]any{"timeout": 1, "sockets": "none"}, "deadline exceeded")
	if _, err := os.Stat(started); err != nil {
		t.Fatal("route helper did not start:", err)
	}
}
