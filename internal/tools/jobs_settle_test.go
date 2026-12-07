package tools

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

// A tmux job's last output reaches its log after the command has exited:
// reading the output as the job ends must still return all of it. On Linux
// tmux could close the pane's terminal before that output was read, and it
// was lost; the wrapper now waits for its end mark to reach the log.
func TestTmuxJobFinalOutput(t *testing.T) {
	if runtime.GOOS == "windows" || !have("tmux") {
		t.Skip("needs tmux")
	}
	socket := fmt.Sprintf("gomcp-test-settle-%d", os.Getpid())
	t.Cleanup(func() { _ = exec.Command("tmux", "-L", socket, "kill-server").Run() })
	cs := connect(t, Config{JobBackend: "tmux", TmuxSocket: socket})
	for i := 0; i < 5; i++ {
		started := ok(t, cs, "bash", map[string]any{"command": "seq 1 20000; echo BUILD-RESULT=$?", "background": true})
		id := jobID(t, started)
		var all strings.Builder
		all.WriteString(started)
		deadline := time.Now().Add(30 * time.Second)
		for {
			out := ok(t, cs, "job_output", map[string]any{"id": id, "wait": 1})
			all.WriteString(out)
			if strings.Contains(out, "exited 0") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("job %d did not end:\n%s", id, out)
			}
		}
		if !strings.Contains(all.String(), "BUILD-RESULT=0") {
			t.Fatalf("job %d reported exited without its last line", id)
		}
		if strings.Contains(all.String(), "gomcp-end") {
			t.Fatalf("job %d's output shows its end mark", id)
		}
	}
}

// settleLog returns as soon as the job's end mark is in its log, and
// otherwise waits for the log and exit file to be quiet.
func TestSettleLogEndMark(t *testing.T) {
	m := newJobManager(t.TempDir(), "gomcp-test-unused", "tmux", []string{"sh", "-c"})
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	j := jobMeta{ID: 1, Backend: "tmux", EndMark: "gomcp-end-TEST"}
	write := func(log string) {
		t.Helper()
		if err := os.WriteFile(m.path(j.ID, ".log"), []byte(log), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(m.path(j.ID, ".exit"), []byte("0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// An exit file from the future never reads as quiet: only the
		// mark can end the wait.
		future := time.Now().Add(time.Hour)
		if err := os.Chtimes(m.path(j.ID, ".exit"), future, future); err != nil {
			t.Fatal(err)
		}
	}
	settle := func() time.Duration {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		start := time.Now()
		m.settleLog(ctx, j)
		return time.Since(start)
	}

	write("last line\r\n")
	if d := settle(); d < 400*time.Millisecond {
		t.Fatalf("settleLog returned after %s without the end mark in the log", d)
	}
	write("last line\r\n\x1b]" + j.EndMark + "\x07")
	if d := settle(); d >= 400*time.Millisecond {
		t.Fatalf("settleLog waited %s with the end mark in the log", d)
	}
	if got := cleanTerminal([]byte("last line\r\n\x1b]" + j.EndMark + "\x07")); got != "last line\n" {
		t.Fatalf("cleanTerminal kept the end mark: %q", got)
	}
}
