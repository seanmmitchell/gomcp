package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// otherProcess starts a live process that is not a job (a copy of the test
// binary that only sleeps) and returns its PID. It stands in for a program
// that reused a job's PID; using the test's own PID instead would make a
// regression signal the test itself.
func otherProcess(t *testing.T) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperSleep$")
	cmd.Env = append(os.Environ(), "GOMCP_TEST_SLEEP=1")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd.Process.Pid
}

// TestHelperSleep is the process otherProcess starts.
func TestHelperSleep(t *testing.T) {
	if os.Getenv("GOMCP_TEST_SLEEP") == "" {
		t.Skip("helper process for other tests")
	}
	time.Sleep(5 * time.Minute)
}

// startID returns pid's start id. On the systems gomcp supports it must be
// available: a missing one would turn every pipe job of an earlier gomcp
// process into an unknown one.
func startID(t *testing.T, pid int) string {
	t.Helper()
	id, ok := processStartID(pid)
	if !ok {
		switch runtime.GOOS {
		case "linux", "darwin", "windows":
			t.Fatalf("no start id for process %d on %s", pid, runtime.GOOS)
		}
		t.Skipf("process start times are not available on %s", runtime.GOOS)
	}
	if again, _ := processStartID(pid); again != id {
		t.Fatalf("start id of process %d changed: %q, then %q", pid, id, again)
	}
	return id
}

// A pipe job started by a gomcp process that has exited is known only by
// its PID. Once that PID belongs to another program the job must not count
// as running, and job_kill must not signal that program.
func TestPipeJobFromAnotherProcess(t *testing.T) {
	m := newJobManager(t.TempDir(), "unused", "pipe", []string{"sh", "-c"})
	ctx := context.Background()
	other := otherProcess(t)
	otherID := startID(t, other)

	reused := jobMeta{ID: 1, Backend: "pipe", PID: other, StartID: "not-" + otherID, Started: time.Now()}
	if st := m.state(ctx, reused); st.Running || st.Unknown {
		t.Errorf("job whose PID was reused: %+v, want ended", st)
	}
	unverifiable := jobMeta{ID: 2, Backend: "pipe", PID: other, Started: time.Now()} // older metadata
	st := m.state(ctx, unverifiable)
	if st.Running || !st.Unknown {
		t.Errorf("job without a start id: %+v, want unknown", st)
	}
	if _, err := m.kill(ctx, unverifiable, "TERM", false); err == nil {
		t.Error("kill signalled a process it could not verify")
	}
	// Its record can be removed, without touching the process.
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := m.save(unverifiable); err != nil {
		t.Fatal(err)
	}
	if _, err := m.kill(ctx, unverifiable, "TERM", true); err != nil {
		t.Errorf("removing an unverifiable job: %v", err)
	}
	if _, err := m.load(2); err == nil {
		t.Error("the unverifiable job was not removed")
	}
	if !processAlive(other) {
		t.Fatal("the process of an unverifiable job was signalled")
	}
	same := jobMeta{ID: 3, Backend: "pipe", PID: other, StartID: otherID, Started: time.Now()}
	if st := m.state(ctx, same); !st.Running || st.PID != other {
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
	for _, j := range []jobMeta{
		{ID: 1, Backend: "pipe", PID: otherProcess(t)}, // cannot be verified: unknown
		{ID: 2, Backend: "pipe", PID: -1},              // ended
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

// Waiting for output must not take an unknown state for the job's end.
func TestOutputWaitsOnUnknownJob(t *testing.T) {
	m := newJobManager(t.TempDir(), "unused", "pipe", []string{"sh", "-c"})
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	j := jobMeta{ID: 1, Backend: "pipe", PID: otherProcess(t), Started: time.Now()}
	if err := m.save(j); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	out, err := m.output(context.Background(), j, outputOpts{Wait: time.Second, Max: 1000})
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < 900*time.Millisecond {
		t.Errorf("output returned after %s instead of waiting: unknown taken for ended", d)
	}
	contains(t, out, "unknown")
}

// job_input with keys alone must not press Enter first: C-d at a prompt
// must reach it as end of input, not as an empty answer.
func TestJobInputKeysWithoutEnter(t *testing.T) {
	if !have("bash") {
		t.Skip("bash not installed")
	}
	cs := connect(t, Config{JobBackend: "pipe"})
	id := jobID(t, ok(t, cs, "bash", map[string]any{"command": `echo ready; if read -r a; then echo "got:[$a]"; else echo got-eof; fi; sleep 30`, "background": true}))
	// Registered after connect, so it runs before the session closes, and
	// even when a check below fails.
	t.Cleanup(func() { _, _ = call(t, cs, "job_kill", map[string]any{"id": id, "signal": "KILL"}) })
	// offset 0: bash may already have returned "ready" with the job's start.
	ok(t, cs, "job_output", map[string]any{"id": id, "offset": 0, "wait_for": "ready", "wait": 10})
	got := ok(t, cs, "job_input", map[string]any{"id": id, "keys": []string{"C-d"}, "wait_for": "got", "wait": 10})
	contains(t, got, "got-eof")
	if strings.Contains(got, "got:[") {
		t.Errorf("Enter was pressed before the keys: %q", got)
	}
}

func TestTmuxNoSession(t *testing.T) {
	for _, c := range []struct {
		msg  string
		want bool
	}{
		{"tmux exited with status 1: error connecting to /tmp/tmux-1000/gomcp (No such file or directory)", true},
		{"tmux exited with status 1: error connecting to /tmp/tmux-1000/gomcp (Connection refused)", true},
		{"tmux exited with status 1: no server running on /tmp/tmux-1000/gomcp", true},
		{"tmux exited with status 1: can't find session: =gomcp-1", true},
		{"tmux exited with status 1: can't find pane: %99", true},
		{"tmux is not installed (not found in PATH)", false},
		{"tmux exited with status 1: error connecting to /tmp/tmux-1000/gomcp (Permission denied)", false},
		{"tmux timed out after 10s", false},
		{"context canceled", false},
		{"tmux exited with status 1: lost server", false},
	} {
		if got := tmuxNoSession(errors.New(c.msg)); got != c.want {
			t.Errorf("tmuxNoSession(%q) = %v, want %v", c.msg, got, c.want)
		}
	}
}

// tmuxManager returns a job manager on a tmux server of its own, and a
// function that runs tmux commands on that server.
func tmuxManager(t *testing.T, name string) (*jobManager, func(args ...string) (string, error)) {
	t.Helper()
	if runtime.GOOS == "windows" || !have("tmux") || !have("sh") {
		t.Skip("needs tmux")
	}
	socket := fmt.Sprintf("gomcp-test-%s-%d", name, os.Getpid())
	killTmuxServer(t, socket)
	m := newJobManager(t.TempDir(), socket, "tmux", []string{"sh", "-c"})
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return m, func(args ...string) (string, error) { return m.tmuxCmd(context.Background(), jobMeta{}, args...) }
}

// tmux matches a bare session name by prefix, so once gomcp-1 is gone a
// bare "-t gomcp-1" reaches gomcp-10. Targets must be exact.
func TestTmuxTargetsAreExact(t *testing.T) {
	m, _ := tmuxManager(t, "exact")
	ctx := context.Background()
	if err := os.WriteFile(m.dir+"/next", []byte("10"), 0o600); err != nil {
		t.Fatal(err)
	}
	live, err := m.start(ctx, "sleep 60", t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if live.Session != "gomcp-10" {
		t.Fatalf("session %q, want gomcp-10", live.Session)
	}
	// Job 1's session is gone (say, after a restart), but its metadata is
	// still there, with a stale PID.
	gone := jobMeta{ID: 1, Backend: "tmux", Session: "gomcp-1", PID: otherProcess(t), Started: time.Now()}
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

// A pane split off the job's window (from an attached terminal, say)
// becomes the active pane: the job's state and signals must still be about
// the job's own pane.
func TestTmuxJobPane(t *testing.T) {
	m, tm := tmuxManager(t, "pane")
	ctx := context.Background()
	j, err := m.start(ctx, "sleep 60", t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(j.Pane, "%") || j.PID <= 0 {
		t.Fatalf("job pane %q, pid %d", j.Pane, j.PID)
	}
	out, err := tm("split-window", "-t", tmuxPane(j.Session), "-P", "-F", "#{pane_id} #{pane_pid}", "sleep 300")
	if err != nil {
		t.Fatal(err)
	}
	f := strings.Fields(out)
	if len(f) != 2 || f[0] == j.Pane {
		t.Fatalf("split-window: %q", out)
	}
	other, _ := strconv.Atoi(f[1])
	if st := m.state(ctx, j); !st.Running || st.PID != j.PID {
		t.Fatalf("state %+v, want running with the job's PID %d (not %d)", st, j.PID, other)
	}
	if _, err := m.kill(ctx, j, "KILL", false); err != nil {
		t.Fatal(err)
	}
	if st := m.state(ctx, j); st.Running {
		t.Errorf("job still running after KILL: %+v", st)
	}
	if !processAlive(other) {
		t.Error("job_kill signalled the other pane")
	}
}

// A new job whose session name is taken (by another gomcp with its own data
// directory on the same tmux socket) must fail without killing that session.
func TestTmuxDuplicateSession(t *testing.T) {
	m, tm := tmuxManager(t, "dup")
	if _, err := tm("-f", os.DevNull, "new-session", "-d", "-s", "gomcp-1", "sleep 300"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.start(context.Background(), "sleep 60", t.TempDir(), 0); err == nil || !strings.Contains(err.Error(), "duplicate session") {
		t.Fatalf("starting job 1 over another gomcp's session: %v", err)
	}
	if _, err := tm("has-session", "-t", "=gomcp-1"); err != nil {
		t.Errorf("the other gomcp's session was killed: %v", err)
	}
	// A start that fails before tmux answers (here: the request was already
	// cancelled) must not end a session of that name either.
	for _, s := range []string{"gomcp-2", "gomcp-3"} {
		if _, err := tm("new-session", "-d", "-s", s, "sleep 300"); err != nil {
			t.Fatal(err)
		}
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.start(cancelled, "sleep 60", t.TempDir(), 0); err == nil {
		t.Fatal("a start with a cancelled request succeeded")
	}
	if b, _ := os.ReadFile(m.dir + "/next"); strings.TrimSpace(string(b)) != "3" {
		t.Fatalf("next job id %q, want 3: the failed start was not job 2", b)
	}
	for _, s := range []string{"=gomcp-1", "=gomcp-2", "=gomcp-3"} {
		if _, err := tm("has-session", "-t", s); err != nil {
			t.Errorf("a failed start killed the other gomcp's session %s: %v", s, err)
		}
	}
}

// A data directory and a cwd with non-ASCII characters, "#" (a tmux format),
// "%" (which strftime rewrites in a format) and a trailing ";" (a tmux
// command separator), without a UTF-8 locale (in which tmux prints each
// non-ASCII byte as "_"): the job runs where it was asked to, its output is
// recorded, and its session is known as its own.
func TestTmuxOddPaths(t *testing.T) {
	for name, dir := range map[string]string{"hash": "jösé #P #{pane_id};", "pct": "pct%d %%x;"} {
		t.Run(name, func(t *testing.T) { testTmuxOddPath(t, name, dir) })
	}
}

func testTmuxOddPath(t *testing.T, name, dir string) {
	m, tm := tmuxManager(t, "odd-"+name)
	t.Setenv("LC_ALL", "C")
	t.Setenv("LC_CTYPE", "")
	t.Setenv("LANG", "")
	ctx := context.Background()
	m.dir = filepath.Join(t.TempDir(), dir, "jobs")
	cwd := filepath.Join(t.TempDir(), "C#Projects #S x;")
	if err := os.MkdirAll(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	j, err := m.start(ctx, "pwd; echo out-ok", cwd, 0)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); m.state(ctx, j).Exit == nil; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the job did not exit")
		}
	}
	zero := int64(0)
	out, err := m.output(ctx, j, outputOpts{Offset: &zero, Max: 10000})
	if err != nil {
		t.Fatal(err)
	}
	contains(t, out, "exited 0", cwd+"\n", "out-ok")
	if !m.ownSession(ctx, j) {
		t.Error("the job's session is not known as its own")
	}
	if _, err := m.kill(ctx, j, "TERM", true); err != nil {
		t.Fatal(err)
	}
	if _, err := tm("has-session", "-t", tmuxSession(j.Session)); err == nil {
		t.Error("removing the job left its session")
	}
}

// A relative data directory (--data-dir state) must still work once the job
// has changed to its own directory: its exit code is recorded.
func TestTmuxRelativeDataDir(t *testing.T) {
	base, _ := tmuxManager(t, "rel") // for the skip and the server's cleanup
	t.Chdir(t.TempDir())
	m := newJobManager(filepath.Join("state", "jobs"), base.socket, "tmux", []string{"sh", "-c"})
	ctx := context.Background()
	j, err := m.start(ctx, "echo rel-ok; exit 3", t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		st := m.state(ctx, j)
		if st.Exit != nil {
			if *st.Exit != 3 {
				t.Fatalf("exit code %d, want 3", *st.Exit)
			}
			break
		}
		if !st.Running || time.Now().After(deadline) {
			t.Fatalf("the job's exit code was not recorded: %+v", st)
		}
	}
	zero := int64(0)
	out, err := m.output(ctx, j, outputOpts{Offset: &zero, Max: 1000})
	if err != nil {
		t.Fatal(err)
	}
	contains(t, out, "rel-ok")
	_, _ = m.kill(ctx, j, "KILL", true)
	// Two gomcp processes given the same relative data directory from
	// different places must not share session marks.
	if !filepath.IsAbs(m.dir) {
		t.Errorf("data directory %q is not absolute", m.dir)
	}
}

// Removing a job can end the tmux server (its last session), and a start
// that reaches the server as it exits must still succeed.
func TestTmuxStartAfterLastSessionRemoved(t *testing.T) {
	m, tm := tmuxManager(t, "last")
	ctx := context.Background()
	cwd := t.TempDir()
	// The window is a few milliseconds wide: sweep across it.
	for i := 0; i < 40; i++ {
		j, err := m.start(ctx, "sleep 30", cwd, 0)
		if err != nil {
			t.Fatalf("start %d: %v", i, err)
		}
		if _, err := tm("kill-session", "-t", tmuxSession(j.Session)); err != nil {
			t.Fatal(err)
		}
		m.removeFiles(j)
		time.Sleep(time.Duration(i%5) * time.Millisecond)
	}
}

// A person may split the job's window and close the job's pane: the
// session, with the pane they added, is still the job's and is ended when
// the job is removed.
func TestTmuxRemoveAfterJobPaneClosed(t *testing.T) {
	m, tm := tmuxManager(t, "closed")
	ctx := context.Background()
	j, err := m.start(ctx, "sleep 60", t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tm("split-window", "-t", tmuxPane(j.Session), "sleep 300"); err != nil {
		t.Fatal(err)
	}
	if _, err := tm("kill-pane", "-t", j.Pane); err != nil {
		t.Fatal(err)
	}
	if st := m.state(ctx, j); st.Running || st.Unknown {
		t.Fatalf("state %+v, want gone", st)
	}
	if _, err := m.kill(ctx, j, "TERM", true); err != nil {
		t.Fatal(err)
	}
	if _, err := tm("has-session", "-t", tmuxSession(j.Session)); err == nil {
		t.Error("removing the job left its session")
	}
}

// After a tmux server restart another gomcp on the same socket may own a
// session with the job's name, even a pane with the job's pane id. That
// session is not the job's: it must not be signalled, killed or pruned.
func TestTmuxSameNameOtherGomcp(t *testing.T) {
	m, tm := tmuxManager(t, "other")
	ctx := context.Background()
	out, err := tm("-f", os.DevNull, "new-session", "-d", "-s", "gomcp-4", "-P", "-F", "#{pane_id} #{pane_pid}", "sleep 300")
	if err != nil {
		t.Fatal(err)
	}
	f := strings.Fields(out)
	if len(f) != 2 {
		t.Fatalf("new-session: %q", out)
	}
	theirs, _ := strconv.Atoi(f[1])
	// This gomcp's job 4, from the earlier server: same pane id, but its
	// process was another.
	m.keep = 0 // prune removes every finished or gone job
	old := jobMeta{ID: 4, Backend: "tmux", Session: "gomcp-4", Pane: f[0], PID: theirs + 1, Started: time.Now()}
	if err := m.save(old); err != nil {
		t.Fatal(err)
	}
	if st := m.state(ctx, old); st.Running || st.Unknown {
		t.Fatalf("state %+v, want gone", st)
	}
	if _, err := m.output(ctx, old, outputOpts{Screen: true, Max: 1000}); err == nil {
		t.Error("screen of the old job showed the other gomcp's pane")
	}
	m.prune(ctx)
	m.keep = 50 // so the job started below is not pruned once it exits
	if _, err := m.load(4); err == nil {
		t.Error("prune kept a gone job")
	}
	if _, err := tm("has-session", "-t", "=gomcp-4"); err != nil || !processAlive(theirs) {
		t.Fatalf("pruning the old job killed the other gomcp's session: %v", err)
	}

	// Jobs recorded before pane ids were kept are matched by session name,
	// unless the session is marked as another job's.
	if _, err := tm("new-session", "-d", "-s", "gomcp-5", "sleep 300", ";", "set-option", "-t", "=gomcp-5:", tmuxOwner, "another-gomcp"); err != nil {
		t.Fatal(err)
	}
	if _, err := tm("new-session", "-d", "-s", "gomcp-6", "sleep 300"); err != nil { // from an older gomcp: unmarked
		t.Fatal(err)
	}
	marked := jobMeta{ID: 5, Backend: "tmux", Session: "gomcp-5", Started: time.Now()}
	if err := m.save(marked); err != nil {
		t.Fatal(err)
	}
	if st := m.state(ctx, marked); st.Running || st.Unknown {
		t.Errorf("older job in another gomcp's marked session: %+v, want gone", st)
	}
	if _, err := m.kill(ctx, marked, "KILL", true); err != nil {
		t.Fatal(err)
	}
	if _, err := tm("has-session", "-t", "=gomcp-5"); err != nil {
		t.Errorf("removing an older job killed another gomcp's marked session: %v", err)
	}
	unmarked := jobMeta{ID: 6, Backend: "tmux", Session: "gomcp-6", Started: time.Now()}
	if st := m.state(ctx, unmarked); !st.Running {
		t.Errorf("older job in its unmarked session: %+v, want running", st)
	}

	// A job of this gomcp that has exited keeps its (dead) pane, which
	// still counts as the job's, so removing the job ends its session.
	j, err := m.start(ctx, "true", t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); m.state(ctx, j).Exit == nil; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the job did not exit")
		}
	}
	if err := m.ownPane(ctx, j); err != nil {
		t.Fatalf("the exited job's pane: %v", err)
	}
	if _, err := m.kill(ctx, j, "TERM", true); err != nil {
		t.Fatal(err)
	}
	if _, err := tm("has-session", "-t", tmuxSession(j.Session)); err == nil {
		t.Error("removing the exited job left its session")
	}
}

// When tmux cannot be asked (here: a cancelled request) the job's state is
// unknown, not gone: it is neither signalled, removed nor sent input.
func TestTmuxUnknownState(t *testing.T) {
	m, _ := tmuxManager(t, "unknown")
	ctx := context.Background()
	j, err := m.start(ctx, "sleep 60", t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if st := m.state(cancelled, j); st.Running || !st.Unknown {
		t.Fatalf("state with a cancelled request = %+v, want unknown", st)
	}
	if _, err := m.kill(cancelled, j, "KILL", true); err == nil {
		t.Error("kill and remove of a job in an unknown state succeeded")
	}
	if err := m.input(cancelled, j, "x", true, nil); err == nil || !strings.Contains(err.Error(), "may still be running") {
		t.Errorf("input in an unknown state: %v", err)
	}
	if _, err := m.load(j.ID); err != nil {
		t.Errorf("the job's record was removed: %v", err)
	}
	if st := m.state(ctx, j); !st.Running {
		t.Errorf("the job was stopped: %+v", st)
	}
}

// wait_for job must not take an unknown state for the job's end.
func TestWaitForUnknownJob(t *testing.T) {
	dir := t.TempDir()
	m := newJobManager(dir+"/jobs", "unused", "pipe", []string{"sh", "-c"})
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// From an older gomcp: no start id, and its PID is alive.
	if err := m.save(jobMeta{ID: 1, Backend: "pipe", PID: otherProcess(t), Started: time.Now()}); err != nil {
		t.Fatal(err)
	}
	cs := connect(t, Config{DataDir: dir, JobBackend: "pipe"})
	fails(t, cs, "wait_for", map[string]any{"job": 1, "timeout": 1}, "unknown")
}

// A job that records its exit code and ends between state's read of the exit
// file and its look at the process must still report that exit code, not
// "ended" without one.
func TestStateJobEndsDuringCheck(t *testing.T) {
	check := func(t *testing.T, m *jobManager) {
		ctx := context.Background()
		gate := filepath.Join(t.TempDir(), "go")
		j, err := m.start(ctx, "while [ ! -e '"+gate+"' ]; do sleep 0.02; done; exit 3", t.TempDir(), 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = m.kill(context.Background(), j, "KILL", true) })
		m.afterExitRead = func() {
			m.afterExitRead = nil
			if err := os.WriteFile(gate, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			for deadline := time.Now().Add(10 * time.Second); m.liveState(ctx, j).Running; time.Sleep(20 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the job did not end")
				}
			}
		}
		st := m.state(ctx, j)
		if st.Exit == nil || *st.Exit != 3 {
			t.Fatalf("state of a job that ended during the check: %+v, want exited 3", st)
		}
	}
	t.Run("tmux", func(t *testing.T) {
		m, _ := tmuxManager(t, "endcheck")
		check(t, m)
	})
	t.Run("pipe", func(t *testing.T) {
		if !have("sh") {
			t.Skip("needs sh")
		}
		check(t, newJobManager(t.TempDir(), "unused", "pipe", []string{"sh", "-c"}))
	})
}

// A job whose exit code is recorded while tmux cannot be asked (here, the
// request is cancelled) has that exit code, not an unknown state.
func TestStateExitRecordedWhenTmuxFails(t *testing.T) {
	m := newJobManager(t.TempDir(), "gomcp-test-unused", "tmux", []string{"sh", "-c"})
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	j := jobMeta{ID: 1, Backend: "tmux", Session: "gomcp-1", Pane: "%1", PID: 1, Started: time.Now()}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if st := m.state(ctx, j); !st.Unknown {
		t.Fatalf("state with tmux unreachable: %+v, want unknown", st)
	}
	m.afterExitRead = func() {
		m.afterExitRead = nil
		if err := os.WriteFile(m.path(j.ID, ".exit"), []byte("5\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if st := m.state(ctx, j); st.Exit == nil || *st.Exit != 5 {
		t.Fatalf("state of a job that recorded its exit code: %+v, want exited 5", st)
	}
}

// A cleanup interrupted before it can unlink the public reservation must
// leave its launch decision available to the next server.
func TestDurableDecisionOutlivesReservation(t *testing.T) {
	m := newJobManager(t.TempDir(), "unused", "pipe", nil)
	j := jobMeta{Durable: true, Launcher: &launchOwner{PID: os.Getpid()}, Started: time.Now()}
	if _, err := m.allocate(&j); err != nil {
		t.Fatal(err)
	}
	committed := j
	committed.Launcher, committed.Pane = nil, "%1"
	if err := publishNew(m.launchPath(j), committed); err != nil {
		t.Fatal(err)
	}
	record := m.path(j.ID, ".json")
	// Keep the record readable while blocking the actual unlink. Windows
	// denies deleting an open file; on Unix unlink needs a writable directory.
	var unblock func() error
	if runtime.GOOS == "windows" {
		f, err := os.Open(record)
		if err != nil {
			t.Fatal(err)
		}
		unblock = f.Close
	} else {
		if err := os.Chmod(m.dir, 0500); err != nil {
			t.Fatal(err)
		}
		unblock = func() error { return os.Chmod(m.dir, 0700) }
	}
	defer func() {
		if unblock != nil {
			_ = unblock()
		}
	}()
	if err := os.Remove(record); err == nil {
		t.Skip("this account can unlink the protected reservation")
	}
	if _, err := readJobRecord(record); err != nil {
		t.Fatalf("reservation must remain readable: %v", err)
	}
	if err := os.Remove(m.launchPath(j) + ".pending"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cleanup must get past the pending-file check: %v", err)
	}
	if err := m.removeFiles(committed); err == nil {
		t.Fatal("removal reported success with the reservation still locked")
	}
	if got, err := m.load(j.ID); err != nil || got.Pane != committed.Pane || got.Launcher != nil {
		t.Fatalf("after failed unlink, got %+v, %v", got, err)
	}
	if err := unblock(); err != nil {
		t.Fatal(err)
	}
	unblock = nil
	if err := m.removeFiles(committed); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{record, m.launchPath(j)} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("after retry, stat %s: %v", path, err)
		}
	}
}

// job_kill must not acknowledge removal before the files are gone.
func TestJobKillReportsRemovalFailure(t *testing.T) {
	m := newJobManager(t.TempDir(), "unused", "pipe", nil)
	j := jobMeta{ID: 1, Backend: "pipe", Started: time.Now()}
	if err := m.save(j); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.path(j.ID, ".exit"), []byte("0"), 0600); err != nil {
		t.Fatal(err)
	}
	// A nonempty directory makes deleting this artifact fail on every OS.
	logPath := m.path(j.ID, ".log")
	if err := os.Mkdir(logPath, 0700); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(logPath, "blocker")
	if err := os.WriteFile(blocker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if msg, err := m.kill(t.Context(), j, "", true); err == nil || !strings.Contains(err.Error(), logPath) {
		t.Fatalf("failed removal returned %q, %v", msg, err)
	}
	if got, err := m.load(j.ID); err != nil || !got.Started.Equal(j.Started) {
		t.Fatalf("lost the record needed to retry: %+v, %v", got, err)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if _, err := m.kill(t.Context(), j, "", true); err != nil {
		t.Fatal(err)
	}
	if _, err := m.load(j.ID); !errors.Is(err, errNoJob) {
		t.Fatalf("after successful removal: %v", err)
	}
}

func TestWaitForRemovedDurableReservation(t *testing.T) {
	m := newJobManager(t.TempDir(), "unused", "pipe", nil)
	j := jobMeta{Durable: true, Launcher: &launchOwner{PID: os.Getpid()}, Started: time.Now()}
	if _, err := m.allocate(&j); err != nil {
		t.Fatal(err)
	}
	r := registry{jobs: m}
	check, _, err := r.waitJob(waitIn{Job: j.ID})
	if err != nil {
		t.Fatal(err)
	}
	// An unreadable record is still uncertain. Only absence ends this wait.
	path := m.path(j.ID, ".json")
	for _, invalid := range []string{"{", "{}", `{"id":99}`, fmt.Sprintf(`{"id":%d}`, j.ID)} {
		if err := os.WriteFile(path, []byte(invalid), 0600); err != nil {
			t.Fatal(err)
		}
		if done, _, err := check(t.Context()); done || err != nil {
			t.Fatalf("unreadable reservation %q: done=%t err=%v", invalid, done, err)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if done, seen, err := check(t.Context()); !done || seen != fmt.Sprintf("job %d removed", j.ID) || err != nil {
		t.Fatalf("removed reservation: done=%t seen=%q err=%v", done, seen, err)
	}
}

func TestDurableRecordCompatibility(t *testing.T) {
	m := newJobManager(t.TempDir(), "unused", "pipe", nil)
	j := jobMeta{Durable: true, Launcher: &launchOwner{PID: os.Getpid()}, Started: time.Now()}
	if _, err := m.allocate(&j); err != nil {
		t.Fatal(err)
	}
	// A pre-durability server accepts a record only if its top-level ID
	// matches the filename. It must skip this job even after publication.
	b, err := os.ReadFile(m.path(j.ID, ".json"))
	if err != nil {
		t.Fatal(err)
	}
	var legacy struct{ ID int }
	if err := json.Unmarshal(b, &legacy); err != nil || legacy.ID == j.ID {
		t.Fatalf("legacy reader accepts durable reservation: %+v, %v", legacy, err)
	}
	committed := j
	committed.Launcher, committed.Pane = nil, "%1"
	if err := publishNew(m.launchPath(j), committed); err != nil {
		t.Fatal(err)
	}
	check := func() {
		t.Helper()
		got, err := m.load(j.ID)
		if err != nil || !got.Durable || got.Pane != committed.Pane || got.Launcher != nil {
			t.Fatalf("loading committed durable job: %+v, %v", got, err)
		}
	}
	check()
	// Earlier durable versions wrote either the reservation or the
	// committed metadata at the top level.
	if err := m.save(j); err != nil {
		t.Fatal(err)
	}
	check()
	if err := m.save(committed); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(m.launchPath(j)); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestDurableMissingTmuxClient(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	m := newJobManager(t.TempDir(), "unused", "pipe", nil)
	j := jobMeta{ID: 1, Durable: true, Backend: "tmux", Started: time.Now()}
	if err := m.save(j); err != nil {
		t.Fatal(err)
	}
	if st := m.state(t.Context(), j); !st.Unknown {
		t.Fatalf("without the worker's client: %+v", st)
	}
	if _, err := m.kill(t.Context(), j, "", true); err == nil {
		t.Fatal("removed a job while the worker was unreachable")
	}
	m.keep = 0
	m.prune(t.Context())
	if _, err := m.load(j.ID); err != nil {
		t.Fatal(err)
	}
	check, _, err := (&registry{jobs: m}).waitJob(waitIn{Job: j.ID})
	if err != nil {
		t.Fatal(err)
	}
	if done, _, err := check(t.Context()); done || err != nil {
		t.Fatalf("waiting with client missing: done=%t, err=%v", done, err)
	}
	if err := os.WriteFile(m.path(j.ID, ".exit"), []byte("17"), 0600); err != nil {
		t.Fatal(err)
	}
	if st := m.state(t.Context(), j); st.Exit == nil || *st.Exit != 17 {
		t.Fatalf("recorded exit without the client: %+v", st)
	}
	if _, err := m.kill(t.Context(), j, "", true); !errors.Is(err, errNotInstalled) {
		t.Fatalf("removing with client missing: %v", err)
	}
	m.prune(t.Context())
	if _, err := m.load(j.ID); err != nil {
		t.Fatalf("lost record while unable to clean up the worker: %v", err)
	}
	// A peer with a working tmux client removes the files between polls.
	if err := m.removeFiles(j); err != nil {
		t.Fatal(err)
	}
	assertRemoved := func() {
		t.Helper()
		if done, seen, err := check(t.Context()); !done || seen != "job 1 removed" || err != nil {
			t.Fatalf("after removal: done=%t, seen=%q, err=%v", done, seen, err)
		}
	}
	assertRemoved()
	next := j
	next.Started = j.Started.Add(time.Hour)
	if err := m.save(next); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.path(j.ID, ".exit"), []byte("9"), 0600); err != nil {
		t.Fatal(err)
	}
	assertRemoved()
}

func TestDurableOutputDuringIDReuse(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	m := newJobManager(t.TempDir(), "unused", "pipe", nil)
	old := jobMeta{ID: 1, Durable: true, Backend: "tmux", Started: time.Now()}
	next := old
	next.Started = old.Started.Add(time.Hour)
	if err := m.save(old); err != nil {
		t.Fatal(err)
	}
	m.afterExitRead = func() {
		m.afterExitRead = nil
		if err := m.removeFiles(old); err != nil {
			t.Fatal(err)
		}
		if err := m.save(next); err != nil {
			t.Fatal(err)
		}
		for ext, value := range map[string]string{".exit": "77", ".log": "replacement output"} {
			if err := os.WriteFile(m.path(next.ID, ext), []byte(value), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	if out, err := m.output(t.Context(), old, outputOpts{Max: 1024}); !errors.Is(err, errJobRemoved) || out != "" {
		t.Fatalf("stale job output returned %q, %v", out, err)
	}
	if err := m.advanceMark(old, 0, 19); !errors.Is(err, errJobRemoved) {
		t.Fatalf("stale cursor update: %v", err)
	}
	if mark, err := m.readMark(next); mark != 0 || err != nil {
		t.Fatalf("replacement cursor = %d, %v", mark, err)
	}
	if out, err := m.output(t.Context(), next, outputOpts{Max: 1024}); err != nil || !strings.Contains(out, "replacement output") {
		t.Fatalf("replacement first read returned %q, %v", out, err)
	}
}

func TestDurableLegacyCursor(t *testing.T) {
	m := newJobManager(t.TempDir(), "unused", "pipe", nil)
	j := jobMeta{ID: 1, Durable: true, Backend: "tmux", Started: time.Now()}
	if err := m.save(j); err != nil {
		t.Fatal(err)
	}
	for ext, value := range map[string]string{".read": "4", ".log": "old\nnew\n", ".exit": "0"} {
		if err := os.WriteFile(m.path(j.ID, ext), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := m.output(t.Context(), j, outputOpts{Max: 1024}); err != nil || !strings.HasSuffix(out, "\nnew") {
		t.Fatalf("first read after upgrade: %q, %v", out, err)
	}
	if b, err := os.ReadFile(m.markPath(j)); err != nil || string(b) != "8" {
		t.Fatalf("generation cursor = %q, %v", b, err)
	}
}

func TestDurableOrphanDecisionRecovery(t *testing.T) {
	m := newJobManager(t.TempDir(), "unused", "pipe", nil)
	current := jobMeta{ID: 2, Durable: true, Started: time.Now()}
	old := current
	old.Started = old.Started.Add(-time.Hour)
	removed := current
	removed.ID = 1
	aborted := current
	aborted.ID, aborted.Launcher = 3, &launchOwner{PID: os.Getpid()}
	if err := m.save(current); err != nil {
		t.Fatal(err)
	}
	for _, j := range []jobMeta{current, old, removed, aborted} {
		if err := publishNew(m.launchPath(j), j); err != nil {
			t.Fatal(err)
		}
	}
	for _, j := range []jobMeta{current, old, removed} {
		for _, path := range []string{m.markPath(j), m.markPath(j) + ".123.tmp"} {
			if err := os.WriteFile(path, []byte("8"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	m.reapOrphanDecisions()
	m.reapOrphanDecisions()
	for _, j := range []jobMeta{removed, old} {
		if _, err := os.Stat(m.launchPath(j)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("orphan decision for job %d: %v", j.ID, err)
		}
	}
	for _, j := range []jobMeta{current, aborted} {
		if _, err := os.Stat(m.launchPath(j)); err != nil {
			t.Errorf("lost decision for job %d: %v", j.ID, err)
		}
	}
	for _, j := range []jobMeta{current, old, removed} {
		for _, path := range []string{m.markPath(j), m.markPath(j) + ".123.tmp"} {
			_, err := os.Stat(path)
			if j == current && err != nil || j != current && !errors.Is(err, os.ErrNotExist) {
				t.Errorf("after cursor cleanup, stat %s: %v", path, err)
			}
		}
	}
	// Even a stale cleanup from the old launch must leave the newer
	// generation intact.
	m.removeFiles(old)
	if _, err := m.load(current.ID); err != nil {
		t.Fatal(err)
	}
}
