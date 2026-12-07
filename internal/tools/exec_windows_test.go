//go:build windows

package tools

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

// A process that has ended but is not yet waited for (as when taskkill /T
// ends a job's tree while a child exits mid-walk, and the job's goroutine
// has not reaped it) makes taskkill fail, and Kill fails with Access is
// denied. The tree has ended all the same: killTree succeeds.
func TestKillTreeEndedProcess(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	pid := cmd.Process.Pid
	for deadline := time.Now().Add(10 * time.Second); processAlive(pid); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the process did not exit")
		}
	}
	if err := killTree(pid); err != nil {
		t.Errorf("killTree on an ended process: %v", err)
	}
}

// A running process and what it started are still ended, and reported so.
func TestKillTreeRunning(t *testing.T) {
	pid := otherProcess(t)
	if err := killTree(pid); err != nil {
		t.Fatalf("killTree: %v", err)
	}
	if !processEnded(pid, 5*time.Second) {
		t.Errorf("process %d is still running", pid)
	}
}
