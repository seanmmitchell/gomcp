package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Signal when output has observed a live request after reading the log.
// The test holds the cursor lock so cancellation precedes any update.
type markContext struct {
	context.Context
	checked chan struct{}
	once    sync.Once
}

func (c *markContext) Err() error {
	err := c.Context.Err()
	c.once.Do(func() { close(c.checked) })
	return err
}

func TestOutputCancelledAtCommit(t *testing.T) {
	m := newJobManager(t.TempDir(), "unused", "pipe", nil)
	j := jobMeta{ID: 1, Backend: "pipe", Started: time.Now()}
	m.pipes[j.ID] = &pipeJob{}
	if err := m.save(j); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.path(j.ID, ".log"), []byte("unread\n"), 0600); err != nil {
		t.Fatal(err)
	}
	parent, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx := &markContext{Context: parent, checked: make(chan struct{})}
	locked := make(chan struct{})
	m.afterExitRead = func() { m.marks.Lock(); close(locked) }
	done := make(chan error, 1)
	go func() {
		_, err := m.output(ctx, j, outputOpts{Max: 1000, Until: regexp.MustCompile("unread")})
		done <- err
	}()
	<-locked
	select {
	case <-ctx.checked:
	case <-time.After(5 * time.Second):
		m.marks.Unlock()
		t.Fatal("read never checked cancellation")
	}
	cancel()
	m.marks.Unlock()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled read returned %v", err)
	}
	m.afterExitRead = nil
	out, err := m.output(t.Context(), j, outputOpts{Max: 1000})
	if err != nil {
		t.Fatal(err)
	}
	contains(t, out, "output bytes 0-7", "unread")
}

func TestCompactJobReads(t *testing.T) {
	cfg := Config{MaxOutput: 23, DataDir: t.TempDir(), JobBackend: "pipe"}
	cs := connect(t, cfg)
	m := newRegistry(nil, cfg).jobs
	if err := os.MkdirAll(m.dir, 0700); err != nil {
		t.Fatal(err)
	}
	j := jobMeta{ID: 100, Backend: "pipe", Started: time.Now()}
	if err := m.save(j); err != nil {
		t.Fatal(err)
	}
	write := func(ext, value string) {
		if err := os.WriteFile(m.path(j.ID, ext), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(".log", "OK\n")
	write(".exit", "127")
	// A match at the end of the log can leave room for just the status.
	// Even with an explicit offset it must not consume unseen bytes.
	contains(t, ok(t, cs, "job_output", map[string]any{"id": j.ID, "offset": 3, "wait_for": "^$"}), "exited 127", "matched")
	for _, args := range []map[string]any{{"id": j.ID}, {"id": j.ID, "offset": 0}} {
		contains(t, ok(t, cs, "job_output", args), "exited 127", "OK")
	}
	write(".logerr", "short write")
	contains(t, ok(t, cs, "job_output", map[string]any{"id": j.ID, "offset": 0, "wait_for": "OK"}), "output incomplete", "OK")
}

func TestCompactInputWait(t *testing.T) {
	needShell(t)
	cfg := Config{MaxOutput: 64, DataDir: t.TempDir(), Shell: []string{"bash", "-c"}, JobBackend: "pipe"}
	cs := connect(t, cfg)
	out := ok(t, cs, "bash", map[string]any{
		"command": "echo READY; read value; echo IMPORTANT; sleep 10",
		"title":   strings.Repeat("x", 90), "background": true,
	})
	id := jobID(t, out)
	defer call(t, cs, "job_kill", map[string]any{"id": id, "signal": "KILL"})
	read := ok(t, cs, "job_input", map[string]any{"id": id, "input": "hello", "wait": 1, "wait_for": "absent"})
	contains(t, read, "running", "wait expired", "IMPORTANT")
}

func TestCompactWaitKeepsUnread(t *testing.T) {
	needShell(t)
	cfg := Config{MaxOutput: 23, DataDir: t.TempDir(), Shell: []string{"bash", "-c"}, BashYieldAfter: 100 * time.Millisecond}
	cs := connect(t, cfg)
	out := ok(t, cs, "bash", map[string]any{"command": "echo IMPORTANT; sleep 10"})
	id := jobID(t, out)
	defer call(t, cs, "job_kill", map[string]any{"id": id, "signal": "KILL"})
	read := ok(t, cs, "job_output", map[string]any{"id": id, "wait": 1, "wait_for": "absent"})
	contains(t, read, "running", "wait expired")
	retry := ok(t, cs, "job_output", map[string]any{"id": id})
	contains(t, retry, "running", "IMPORTANT")
}

func TestCompactListKeepsOlderID(t *testing.T) {
	cfg := Config{MaxOutput: 23, DataDir: t.TempDir(), JobBackend: "pipe"}
	cs := connect(t, cfg)
	m := newRegistry(nil, cfg).jobs
	for range 2 {
		id, err := m.allocate("")
		if err != nil {
			t.Fatal(err)
		}
		if err := m.save(jobMeta{ID: id, Backend: "pipe", Started: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(m.path(id, ".exit"), []byte("0"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	contains(t, ok(t, cs, "job_list", nil), "job 2 exited 0", "job 1")
}

// waitFileHas waits until the file at path holds want.
func waitFileHas(t *testing.T, path, want string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if b, _ := os.ReadFile(path); strings.Contains(string(b), want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never held %q", path, want)
		}
	}
}

// pipeManager returns a job manager with the pipe backend.
func pipeManager(t *testing.T) *jobManager {
	t.Helper()
	if !have("sh") {
		t.Skip("needs sh")
	}
	return newJobManager(t.TempDir(), "unused", "pipe", []string{"sh", "-c"})
}

// startJob starts command in cwd and kills it when the test ends.
func startJob(t *testing.T, m *jobManager, command, cwd string) jobMeta {
	t.Helper()
	j, err := m.start(context.Background(), command, cwd, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = m.kill(context.Background(), j, "KILL", true)
		// A tmux job's group can outlive its wrapper: should a regression
		// take the job for ended while it runs, still leave nothing behind.
		if j.Backend == "tmux" {
			_ = signalGroup(j.PID, "KILL")
		}
	})
	return j
}

// A read that is cancelled (a client timeout or interrupt) never delivers its
// reply, so it must not move the read mark: the next read returns that output.
func TestOutputCancelledKeepsMark(t *testing.T) {
	m := pipeManager(t)
	ctx := context.Background()
	j := startJob(t, m, "echo IMPORTANT-LINE; sleep 30", t.TempDir())
	waitFileHas(t, m.path(j.ID, ".log"), "IMPORTANT-LINE")
	cctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if out, err := m.output(cctx, j, outputOpts{Wait: 10 * time.Second, Until: regexp.MustCompile("NEVER"), Max: 1000}); err == nil {
		t.Fatalf("a cancelled read succeeded: %q", out)
	}
	out, err := m.output(ctx, j, outputOpts{Max: 1000})
	if err != nil {
		t.Fatal(err)
	}
	contains(t, out, "output bytes 0-", "IMPORTANT-LINE")
}

// A read that outlives its client (an abandoned HTTP call, which is not
// cancelled) must not move the read mark over output that a later read has
// not returned yet.
func TestOutputAbandonedKeepsLaterOutput(t *testing.T) {
	m := pipeManager(t)
	ctx := context.Background()
	cwd := t.TempDir()
	j := startJob(t, m, "echo first; while [ ! -e gate ]; do sleep 0.05; done; echo second; sleep 30", cwd)
	logPath := m.path(j.ID, ".log")
	waitFileHas(t, logPath, "first")
	abandoned := make(chan error, 1)
	go func() {
		_, err := m.output(ctx, j, outputOpts{Wait: 3 * time.Second, Until: regexp.MustCompile("NEVER"), Max: 1000})
		abandoned <- err
	}()
	time.Sleep(300 * time.Millisecond) // the abandoned read is waiting
	out, err := m.output(ctx, j, outputOpts{Max: 1000})
	if err != nil {
		t.Fatal(err)
	}
	contains(t, out, "first")
	if err := os.WriteFile(filepath.Join(cwd, "gate"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFileHas(t, logPath, "second")
	if err := <-abandoned; err != nil {
		t.Fatal(err)
	}
	out, err = m.output(ctx, j, outputOpts{Max: 1000})
	if err != nil {
		t.Fatal(err)
	}
	contains(t, out, "second")
}

// Concurrent reads of a job, from this process and another one sharing the
// jobs directory, must never see a half-written read mark and start over at
// byte 0, returning the job's whole log again.
func TestConcurrentReadsKeepMark(t *testing.T) {
	m := newJobManager(t.TempDir(), "unused", "pipe", []string{"sh", "-c"})
	other := newJobManager(m.dir, "unused", "pipe", []string{"sh", "-c"}) // another gomcp process
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	j := jobMeta{ID: 1, Backend: "pipe", PID: -1, Started: time.Now()}
	if err := m.save(j); err != nil {
		t.Fatal(err)
	}
	for ext, content := range map[string]string{".exit": "0\n", ".log": strings.Repeat("line\n", 100), ".read": "100"} {
		if err := os.WriteFile(m.path(1, ext), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The log grows while it is read, so the mark keeps moving.
	stop := make(chan struct{})
	grown := make(chan struct{})
	go func() {
		defer close(grown)
		f, err := os.OpenFile(m.path(1, ".log"), os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Error(err)
			return
		}
		defer f.Close()
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
				_, _ = f.WriteString("more\n")
			}
		}
	}()
	var (
		wg       sync.WaitGroup
		restarts atomic.Int32
		reads    atomic.Int32
	)
	for g := 0; g < 16; g++ {
		mg := m
		if g%2 == 1 {
			mg = other
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 30; i++ {
				out, err := mg.output(context.Background(), j, outputOpts{Max: 100000})
				if err != nil {
					t.Error(err)
					return
				}
				reads.Add(1)
				if strings.Contains(out, "output bytes 0-") {
					restarts.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	close(stop)
	<-grown
	if n := restarts.Load(); n > 0 {
		t.Fatalf("%d of %d reads started over at byte 0", n, reads.Load())
	}
}

// A read mark that holds no offset (an older gomcp died between emptying and
// writing it) stops only reads that continue after the last one, and those
// say how to go on: a read from an offset works and repairs the mark. job_input,
// which sends its input before it reads, still returns the reply.
func TestBadReadMark(t *testing.T) {
	if !have("bash") {
		t.Skip("bash not installed")
	}
	dataDir := t.TempDir()
	cs := connect(t, Config{DataDir: dataDir, JobBackend: "pipe"})
	id := jobID(t, ok(t, cs, "bash", map[string]any{"command": `echo FIRST; read line; echo "got:$line"; sleep 30`, "background": true, "cwd": t.TempDir()}))
	t.Cleanup(func() { _, _ = call(t, cs, "job_kill", map[string]any{"id": id, "signal": "KILL"}) })
	markPath := filepath.Join(dataDir, "jobs", fmt.Sprintf("%d.read", id))
	waitFileHas(t, filepath.Join(dataDir, "jobs", fmt.Sprintf("%d.log", id)), "FIRST")

	if err := os.WriteFile(markPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	fails(t, cs, "job_output", map[string]any{"id": id}, "give offset")
	contains(t, ok(t, cs, "job_output", map[string]any{"id": id, "offset": 0}), "FIRST")
	contains(t, ok(t, cs, "job_output", map[string]any{"id": id}), "(no new output)")

	if err := os.WriteFile(markPath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	reply := ok(t, cs, "job_input", map[string]any{"id": id, "input": "hello", "wait_for": "got:hello", "wait": 10})
	contains(t, reply, "got:hello")
	if strings.Contains(reply, "unread bytes") {
		t.Errorf("a note on unread output with no read mark to go by: %q", reply)
	}
	contains(t, ok(t, cs, "job_output", map[string]any{"id": id}), "(no new output)")
}

// Removing a job also removes read mark files a gomcp left half written.
func TestRemoveDeletesMarkTemp(t *testing.T) {
	m := pipeManager(t)
	j := startJob(t, m, "echo done", t.TempDir())
	waitEnded(t, m, j)
	other := m.path(j.ID+1, ".read.123.tmp") // another job's, being written
	for _, p := range []string{m.path(j.ID, ".read.123.tmp"), other} {
		if err := os.WriteFile(p, []byte("5"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.kill(context.Background(), j, "TERM", true); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(m.dir)
	var left []string
	for _, e := range entries {
		left = append(left, e.Name())
	}
	if want := filepath.Base(other); len(left) != 2 || !slices.Contains(left, want) || !slices.Contains(left, "next") {
		t.Errorf("left %q, want only next and %s", left, want)
	}
}

// job_input that is refused (a bad key name, a job that has ended) must not
// mark the job's unread output as read. A reply that starts after unread
// output says so, with the offset that shows it.
func TestJobInputKeepsUnreadOutput(t *testing.T) {
	if !have("bash") {
		t.Skip("bash not installed")
	}
	dataDir := t.TempDir()
	cs := connect(t, Config{DataDir: dataDir, JobBackend: "pipe"})
	cwd := t.TempDir()
	script := `w() { while [ ! -e "$1" ]; do sleep 0.05; done; }; echo started; w g1; echo UNREAD-1; w g2; echo UNREAD-2; read line; echo "got:$line"; w g3; echo FINAL-ERROR; exit 2`
	id := jobID(t, ok(t, cs, "bash", map[string]any{"command": script, "background": true, "cwd": cwd}))
	t.Cleanup(func() { _, _ = call(t, cs, "job_kill", map[string]any{"id": id, "signal": "KILL"}) })
	logPath := filepath.Join(dataDir, "jobs", fmt.Sprintf("%d.log", id))
	gate := func(name, want string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(cwd, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		waitFileHas(t, logPath, want)
	}
	// offset 0: bash may already have returned "started" with the job's start.
	ok(t, cs, "job_output", map[string]any{"id": id, "offset": 0, "wait_for": "started", "wait": 10})

	gate("g1", "UNREAD-1")
	fails(t, cs, "job_input", map[string]any{"id": id, "keys": []string{"bad key"}}, "not a key name")
	contains(t, ok(t, cs, "job_output", map[string]any{"id": id}), "UNREAD-1")

	gate("g2", "UNREAD-2")
	reply := ok(t, cs, "job_input", map[string]any{"id": id, "input": "hello", "wait_for": "got:hello", "wait": 10})
	contains(t, reply, "got:hello", "unread bytes before")
	if strings.Contains(reply, "UNREAD-2") {
		t.Errorf("the reply holds output from before the input: %q", reply)
	}
	note := regexp.MustCompile(`\d+ unread bytes before \d+ not shown \(offset (\d+) shows them\)`).FindStringSubmatch(reply)
	if note == nil {
		t.Fatalf("no unread note in %q", reply)
	}
	var offset int
	fmt.Sscan(note[1], &offset)
	contains(t, ok(t, cs, "job_output", map[string]any{"id": id, "offset": offset}), "UNREAD-2", "got:hello")

	gate("g3", "FINAL-ERROR")
	contains(t, ok(t, cs, "wait_for", map[string]any{"job": id, "timeout": 10}), "exited 2")
	fails(t, cs, "job_input", map[string]any{"id": id, "input": "more"}, "not running")
	contains(t, ok(t, cs, "job_output", map[string]any{"id": id}), "FINAL-ERROR")
}
