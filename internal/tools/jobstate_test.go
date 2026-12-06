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

// A pipe job started by a gomcp process that has exited is known only by
// its PID. Once that PID belongs to another program the job must not count
// as running, and job_kill must not signal that program.
func TestPipeJobFromAnotherProcess(t *testing.T) {
	m := newJobManager(t.TempDir(), "unused", "pipe", []string{"sh", "-c"})
	ctx := context.Background()
	self := os.Getpid() // a live process that is not the job
	selfID, ok := processStartID(self)
	if !ok {
		t.Skip("process start times are not available here")
	}

	reused := jobMeta{ID: 1, Backend: "pipe", PID: self, StartID: "not-" + selfID, Started: time.Now()}
	if st := m.state(ctx, reused); st.Running || st.Unknown {
		t.Errorf("job whose PID was reused: %+v, want ended", st)
	}
	unverifiable := jobMeta{ID: 2, Backend: "pipe", PID: self, Started: time.Now()} // older metadata
	st := m.state(ctx, unverifiable)
	if st.Running || !st.Unknown {
		t.Errorf("job without a start id: %+v, want unknown", st)
	}
	if _, err := m.kill(ctx, unverifiable, "TERM", false); err == nil {
		t.Error("kill signalled a process it could not verify")
	}
	// Its record can be removed, without touching the process.
	if err := m.save(unverifiable); err != nil {
		t.Fatal(err)
	}
	if _, err := m.kill(ctx, unverifiable, "TERM", true); err != nil {
		t.Errorf("removing an unverifiable job: %v", err)
	}
	if _, err := m.load(2); err == nil {
		t.Error("the unverifiable job was not removed")
	}
	same := jobMeta{ID: 3, Backend: "pipe", PID: self, StartID: selfID, Started: time.Now()}
	if st := m.state(ctx, same); !st.Running || st.PID != self {
		t.Errorf("job whose process is unchanged: %+v, want running", st)
	}
}

// prune must only remove jobs known to have finished, and nothing when the
// request was cancelled.
func TestPruneKeepsUnknownJobs(t *testing.T) {
	m := newJobManager(t.TempDir(), "unused", "pipe", []string{"sh", "-c"})
	m.keep = 0
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	self := os.Getpid()
	for _, j := range []jobMeta{
		{ID: 1, Backend: "pipe", PID: self}, // cannot be verified: unknown
		{ID: 2, Backend: "pipe", PID: -1},   // ended
	} {
		if err := m.save(j); err != nil {
			t.Fatal(err)
		}
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	m.prune(cancelled)
	if len(m.list()) != 2 {
		t.Fatalf("prune with a cancelled request removed jobs: %d left", len(m.list()))
	}
	m.prune(context.Background())
	left := m.list()
	if len(left) != 1 || left[0].ID != 1 {
		t.Fatalf("after prune: %+v, want only job 1 (unknown state)", left)
	}
}

// job_input with keys alone must not press Enter first: C-d at a prompt
// must reach it as end of input, not as an empty answer.
func TestJobInputKeysWithoutEnter(t *testing.T) {
	if !have("bash") {
		t.Skip("bash not installed")
	}
	cs := connect(t, Config{JobBackend: "pipe"})
	id := jobID(t, ok(t, cs, "bash", map[string]any{"command": `echo ready; if read -r a; then echo "got:[$a]"; else echo got-eof; fi; sleep 30`, "background": true}))
	// offset 0: bash may already have returned "ready" with the job's start.
	ok(t, cs, "job_output", map[string]any{"id": id, "offset": 0, "wait_for": "ready", "wait": 10})
	got := ok(t, cs, "job_input", map[string]any{"id": id, "keys": []string{"C-d"}, "wait_for": "got", "wait": 10})
	contains(t, got, "got-eof")
	if strings.Contains(got, "got:[") {
		t.Errorf("Enter was pressed before the keys: %q", got)
	}
	ok(t, cs, "job_kill", map[string]any{"id": id, "signal": "KILL"})
}

// tmux matches a bare session name by prefix, so once gomcp-1 is gone a
// bare "-t gomcp-1" reaches gomcp-10. Targets must be exact.
func TestTmuxTargetsAreExact(t *testing.T) {
	if runtime.GOOS == "windows" || !have("tmux") || !have("sh") {
		t.Skip("needs tmux")
	}
	socket := fmt.Sprintf("gomcp-test-exact-%d", os.Getpid())
	t.Cleanup(func() { _ = exec.Command("tmux", "-L", socket, "kill-server").Run() })
	m := newJobManager(t.TempDir(), socket, "tmux", []string{"sh", "-c"})
	ctx := context.Background()
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.dir+"/next", []byte("10"), 0o600); err != nil {
		t.Fatal(err)
	}
	live, err := m.start(ctx, "sleep 60", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if live.Session != "gomcp-10" {
		t.Fatalf("session %q, want gomcp-10", live.Session)
	}
	// Job 1's session is gone (say, after a restart), but its metadata is
	// still there, with a stale PID.
	gone := jobMeta{ID: 1, Backend: "tmux", Session: "gomcp-1", PID: os.Getpid(), Started: time.Now()}
	if err := m.save(gone); err != nil {
		t.Fatal(err)
	}
	if st := m.state(ctx, gone); st.Running || st.Unknown || !strings.HasPrefix(st.Text, "gone") {
		t.Fatalf("job 1 state = %+v, want gone", st)
	}
	if err := m.input(ctx, gone, "x", true, nil); err == nil {
		t.Error("input to job 1 succeeded (reached job 10?)")
	}
	if _, err := m.output(ctx, gone, outputOpts{Screen: true, Max: 1000}); err == nil {
		t.Error("screen of job 1 succeeded (showed job 10?)")
	}
	if _, err := m.kill(ctx, gone, "TERM", true); err != nil {
		t.Fatal(err)
	}
	if st := m.state(ctx, live); !st.Running {
		t.Fatalf("removing job 1 hit job 10: %+v", st)
	}
	_, _ = m.kill(ctx, live, "KILL", true)
}

// wait_for job must not take an unknown state for the job's end.
func TestWaitForUnknownJob(t *testing.T) {
	dir := t.TempDir()
	m := newJobManager(dir+"/jobs", "unused", "pipe", []string{"sh", "-c"})
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// From an older gomcp: no start id, and its PID is alive.
	if err := m.save(jobMeta{ID: 1, Backend: "pipe", PID: os.Getpid(), Started: time.Now()}); err != nil {
		t.Fatal(err)
	}
	cs := connect(t, Config{DataDir: dir, JobBackend: "pipe"})
	fails(t, cs, "wait_for", map[string]any{"job": 1, "timeout": 1}, "unknown")
}
