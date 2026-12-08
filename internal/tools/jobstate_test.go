package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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

func TestAttachHintQuotesRecordedSocket(t *testing.T) {
	m := newJobManager(t.TempDir(), "observer", "pipe", nil)
	j := jobMeta{Backend: "tmux", Session: "gomcp-1", TmuxSocket: "team's jobs"}
	if got := m.attachHint(j); got != `tmux -L 'team'\''s jobs' attach -t '=gomcp-1'` {
		t.Fatalf("attach hint: %s", got)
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

func TestHealthFindsStatelessJobOnOriginalTmuxSocket(t *testing.T) {
	m, _ := tmuxManager(t, "health")
	j, err := m.start(t.Context(), "sleep 60", t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	observer := newJobManager(m.dir, m.socket+"-other", "tmux", m.shell)
	check := func(running, unknown int) {
		t.Helper()
		got, unverified, err := observer.activity(t.Context())
		if err != nil || got != running || unverified != unknown {
			t.Fatalf("running=%d, unverified=%d, error=%v", got, unverified, err)
		}
	}
	check(1, 0)
	j.TmuxSocket = "" // records written by older stateless transports
	if err := m.save(j); err != nil {
		t.Fatal(err)
	}
	check(0, 1)
	r := &registry{jobs: observer}
	wait, _, err := r.waitJob(waitIn{Job: j.ID}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if finished, _, err := wait(t.Context()); err != nil || finished {
		t.Fatalf("wait reported an unverified job as finished: %v, %v", finished, err)
	}
	if _, err := observer.kill(t.Context(), j, "KILL", true); err == nil {
		t.Fatal("removed a legacy job whose original socket was unknown")
	}
	observer.keep = 0
	observer.prune(t.Context())
	if _, err := m.load(j.ID); err != nil {
		t.Fatalf("lost the unverified job: %v", err)
	}
}

// A replacement may use a different default socket, with its own job using
// the same session name and pane ID. Every operation must reach the original.
func TestRecoveredTmuxJobOperations(t *testing.T) {
	ctx := t.Context()
	original, tm := tmuxManager(t, "reconnect")
	other, _ := tmuxManager(t, "unrelated")
	work := t.TempDir()
	j, err := original.start(ctx, `read -r line; echo "received:$line"; sleep 60`, work, 0)
	if err != nil {
		t.Fatal(err)
	}
	unrelated, err := other.start(ctx, "sleep 60", work, 0)
	if err != nil {
		t.Fatal(err)
	}
	r := &registry{jobs: newJobManager(original.dir, other.socket, "pipe", original.shell)}
	check, _, err := r.waitJob(waitIn{Job: j.ID}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if finished, text, err := check(ctx); err != nil || finished {
		t.Fatalf("wait on original job: %s, %v", text, err)
	}
	list, err := r.jobList(ctx, jobListIn{})
	if err != nil || !strings.Contains(list, original.attachHint(j)) || strings.Contains(list, other.attachHint(unrelated)) {
		t.Fatalf("listing recovered job: %s, %v", list, err)
	}
	if err := r.jobs.input(ctx, j, "hello", true, nil); err != nil {
		t.Fatal(err)
	}
	zero := int64(0)
	out, err := r.jobs.output(ctx, j, outputOpts{Offset: &zero, Until: regexp.MustCompile("received:hello"), Wait: 5 * time.Second, Max: 4096})
	if err != nil || !strings.Contains(out, "received:hello") {
		t.Fatalf("original log after input: %s, %v", out, err)
	}
	out, err = r.jobs.output(ctx, j, outputOpts{Screen: true})
	if err != nil || !strings.Contains(out, "received:hello") {
		t.Fatalf("original screen: %s, %v", out, err)
	}
	if _, err := r.jobKill(ctx, jobKillIn{ID: j.ID, Signal: "KILL", Remove: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := tm("has-session", "-t", tmuxSession(j.Session)); err == nil {
		t.Fatal("the original tmux session still exists")
	}
	if st := other.state(ctx, unrelated); !st.Running {
		t.Fatalf("the unrelated job was affected: %+v", st)
	}

	short, err := original.start(ctx, "true", work, 0)
	if err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(10 * time.Second); r.jobs.state(ctx, short).Exit == nil; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("short job did not finish")
		}
	}
	list, err = r.jobList(ctx, jobListIn{})
	if err != nil || !strings.Contains(list, original.attachHint(short)) {
		t.Fatalf("listing the retained terminal of a finished job: %s, %v", list, err)
	}
	r.jobs.keep = 0
	r.jobs.prune(ctx)
	if _, err := tm("has-session", "-t", tmuxSession(short.Session)); err == nil {
		t.Fatal("pruning left the retained pane on the original socket")
	}
}

// An exit file and recorded socket cannot prove the old session still exists.
func TestJobListAttachSockets(t *testing.T) {
	m := newJobManager(t.TempDir(), "replacement", "pipe", nil)
	for i, name := range []string{"original one", "another'one", ""} {
		j := jobMeta{ID: i + 1, Backend: "tmux", Session: fmt.Sprintf("gomcp-%d", i+1), TmuxSocket: name}
		if err := m.save(j); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(m.path(j.ID, ".exit"), []byte("0"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	r := &registry{jobs: m}
	list, err := r.jobList(t.Context(), jobListIn{})
	if err != nil {
		t.Fatal(err)
	}
	contains(t, list, "ATTACH", "exited 0")
	if strings.Contains(list, "tmux -L") || strings.Contains(list, "[attach as ") {
		t.Fatalf("offered an unverified socket: %s", list)
	}
}

// Independent data directories allocate the same first job ID. An observer
// configured for the other server must use the socket in the loaded record
// for input, screen capture and removal, even when both targets exist.
func TestTmuxObserverRoutesOperationsToRecordedSocket(t *testing.T) {
	owner, ownerTmux := tmuxManager(t, "owner")
	other, _ := tmuxManager(t, "other")
	ctx := t.Context()
	const command = `IFS= read -r line; printf 'reply=%s\n' "$line"; sleep 60`
	job, err := owner.start(ctx, command, t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	decoy, err := other.start(ctx, command, t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if job.Session != decoy.Session {
		t.Fatalf("expected colliding tmux names: %s and %s", job.Session, decoy.Session)
	}
	observer := newJobManager(owner.dir, other.socket, "tmux", owner.shell)
	record, err := observer.load(job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := observer.input(ctx, record, "hello", true, nil); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		screen, err := observer.output(ctx, record, outputOpts{Screen: true, Max: 4096})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(screen, "reply=hello") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("missing reply on owner's screen: %s", screen)
		}
	}
	screen, err := other.output(ctx, decoy, outputOpts{Screen: true, Max: 4096})
	if err != nil || strings.Contains(screen, "hello") {
		t.Fatalf("decoy screen after input: %q, err=%v", screen, err)
	}
	if _, err := observer.kill(ctx, record, "KILL", true); err != nil {
		t.Fatal(err)
	}
	if _, err := ownerTmux("has-session", "-t", tmuxSession(job.Session)); err == nil {
		t.Error("owner's tmux session survived removal")
	}
	if st := other.state(ctx, decoy); !st.Running {
		t.Fatalf("removal affected decoy: %+v", st)
	}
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
	observer := newJobManager(m.dir, m.socket+"-other", "tmux", m.shell)
	record, err := observer.load(live.ID)
	if err != nil || !observer.state(ctx, record).Running {
		t.Fatalf("observer lost stateless job on socket %s: %+v, %v", m.socket, record, err)
	}
	// Job 1's session is gone (say, after a restart), but its metadata is
	// still there, with a stale PID.
	gone := jobMeta{ID: 1, Backend: "tmux", TmuxSocket: m.socket, Session: "gomcp-1", PID: otherProcess(t), Started: time.Now()}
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
	for name, dir := range map[string]string{"hash": "jÃ¶sÃ© #P #{pane_id};", "pct": "pct%d %%x;"} {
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
		m.removeFiles(j.ID)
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
	old := jobMeta{ID: 4, Backend: "tmux", TmuxSocket: m.socket, Session: "gomcp-4", Pane: f[0], PID: theirs + 1, Started: time.Now()}
	if err := m.save(old); err != nil {
		t.Fatal(err)
	}
	if st := m.state(ctx, old); st.Running || st.Unknown {
		t.Fatalf("state %+v, want gone", st)
	}
	if _, err := m.output(ctx, old, outputOpts{Screen: true, Max: 1000}); err == nil {
		t.Error("screen of the old job showed the other gomcp's pane")
	}
	r := &registry{jobs: m}
	checkListing := func() {
		t.Helper()
		list, err := r.jobList(ctx, jobListIn{})
		if err != nil || strings.Contains(list, m.attachHint(old)) {
			t.Fatalf("offered an unrelated session's attach command: %s, %v", list, err)
		}
	}
	checkListing()
	// The replacement job can also receive the same OS PID. Its owner
	// mark still distinguishes it from the old job on this socket.
	if _, err := tm("set-option", "-t", tmuxPane(old.Session), tmuxOwner, "another-gomcp"); err != nil {
		t.Fatal(err)
	}
	old.PID = theirs
	if err := m.save(old); err != nil {
		t.Fatal(err)
	}
	if st := m.state(ctx, old); st.Running || st.Unknown {
		t.Fatalf("reused pane and PID with a different owner: %+v", st)
	}
	if err := m.input(ctx, old, "hello", true, nil); err == nil {
		t.Fatal("input reached another owner's pane after PID reuse")
	}
	checkListing()
	if err := os.WriteFile(m.path(old.ID, ".exit"), []byte("0"), 0600); err != nil {
		t.Fatal(err)
	}
	checkListing()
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
	if st := m.state(ctx, marked); !st.Unknown {
		t.Errorf("older job in another gomcp's marked session: %+v, want unknown", st)
	}
	if _, err := m.kill(ctx, marked, "KILL", true); err == nil {
		t.Fatal("removed an unverified legacy job")
	}
	if _, err := tm("has-session", "-t", "=gomcp-5"); err != nil {
		t.Errorf("removing an older job killed another gomcp's marked session: %v", err)
	}
	unmarked := jobMeta{ID: 6, Backend: "tmux", Session: "gomcp-6", Started: time.Now()}
	if st := m.state(ctx, unmarked); !st.Unknown {
		t.Errorf("older job with only a session name: %+v, want unknown", st)
	}
	out, err = tm("display-message", "-p", "-t", tmuxPane(unmarked.Session), "#{pane_pid}")
	if err != nil {
		t.Fatal(err)
	}
	unmarked.PID, err = strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		t.Fatal(err)
	}
	if err := m.save(unmarked); err != nil {
		t.Fatal(err)
	}
	if st := m.state(ctx, unmarked); !st.Running {
		t.Errorf("older job in its original unmarked pane: %+v, want running", st)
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
	fails(t, cs, "wait_for", map[string]any{"job": 1, "pattern": "never printed", "timeout": 1}, "timed out after 1s")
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
