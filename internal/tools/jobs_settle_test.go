package tools

import (
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"
)

// A tmux job's exit file is written before its last output has made it
// through tmux into the log: reading the output as the job ends must still
// return all of it.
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
	}
}
