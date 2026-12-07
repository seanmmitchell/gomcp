//go:build unix

package tools

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Keep the child unreaped until the replacement server has classified its
// reservation. There is no tmux pane to publish an abort at this boundary.
func TestDurableUnreapedLauncher(t *testing.T) {
	cmd := exec.Command("sh", "-c", "read line")
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = input.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	owner := &launchOwner{PID: cmd.Process.Pid}
	owner.StartID, _ = processStartID(owner.PID)
	j := jobMeta{Durable: true, Launcher: owner, Started: time.Now()}
	if runtime.GOOS == "linux" {
		j.PIDNamespace, err = os.Readlink("/proc/self/ns/pid")
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	m := newJobManager(dir, "unused", "pipe", nil)
	if _, err := m.allocate(&j); err != nil {
		t.Fatal(err)
	}
	replacement := newJobManager(dir, "unused", "pipe", nil)
	if st := replacement.state(t.Context(), j); !st.Unknown || !strings.HasPrefix(st.Text, "starting") {
		t.Fatalf("live launcher: %+v", st)
	}
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		st := replacement.state(t.Context(), j)
		if !st.Unknown && strings.HasPrefix(st.Text, "interrupted during startup") {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("unreaped launcher: %+v", st)
		}
	}
	if owner.alive() {
		t.Fatal("exited launcher still alive")
	}
	owner.StartID = ""
	if owner.alive() {
		t.Fatal("unreaped launcher with no recorded start ID still alive")
	}
}
