package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Pause the publisher after the temporary file is created, before rename.
type delayedPublication struct {
	context.Context
	pattern          string
	once             sync.Once
	writing, release chan struct{}
}

func (d *delayedPublication) Err() error {
	if files, _ := filepath.Glob(d.pattern); len(files) != 0 {
		d.once.Do(func() {
			close(d.writing)
			<-d.release
		})
	}
	return d.Context.Err()
}

func TestBashCancelAtPublication(t *testing.T) {
	needShell(t)
	for _, mode := range []string{"automatic", "explicit", "saving"} {
		t.Run(mode, func(t *testing.T) {
			testCancelAtPublication(t, mode)
		})
	}
}

func testCancelAtPublication(t *testing.T, mode string) {
	cfg := Config{DataDir: t.TempDir(), Shell: []string{"bash", "-c"}, BashYieldAfter: 300 * time.Millisecond}
	e := NewExecutor(cfg)
	m := e.r.jobs
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dir := t.TempDir()
	args := map[string]any{"command": "echo ready; sleep 1; echo late > finished", "cwd": dir, "timeout": 10}
	if mode == "explicit" {
		args["background_on_timeout"] = true
	}
	in := Invocation{Tool: "bash", Arguments: mustJSON(t, args)}
	done := make(chan error, 1)
	func() {
		if mode == "saving" {
			d := &delayedPublication{Context: ctx, pattern: m.path(1, ".json.*.tmp"), writing: make(chan struct{}), release: make(chan struct{})}
			defer close(d.release)
			go func() { _, err := e.Run(d, in); done <- err }()
			select {
			case <-d.writing:
			case <-time.After(5 * time.Second):
				t.Fatal("did not reach metadata write")
			}
		} else {
			m.mu.Lock()
			defer m.mu.Unlock()
			go func() { _, err := e.Run(ctx, in); done <- err }()
			waitFileHas(t, m.path(1, ".log"), "ready")
		}
		if len(m.list()) != 0 {
			t.Fatal("job visible before publication")
		}
		cancel()
		// Stay blocked past the child's scheduled write. Stop must reach
		// the process even while the publisher is stuck.
		time.Sleep(1200 * time.Millisecond)
	}()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled handoff returned %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "finished")); !os.IsNotExist(err) {
		t.Errorf("command continued: %v", err)
	}
	if jobs := m.list(); len(jobs) != 0 {
		t.Fatalf("cancelled job published: %+v", jobs)
	}
}

func TestBashCloseAfterRestore(t *testing.T) {
	needShell(t)
	cfg := statefulConfig(t)
	cfg.Shell = []string{"bash", "-c"}
	cfg.BashYieldAfter = time.Second
	cs := connect(t, cfg)
	s := startSession(t, cs, "closing session")
	peer := connect(t, cfg)
	observer := startSession(t, peer, "observer")
	contains(t, sessionBash(t, cs, s)("export FROM_SESSION=restored", "background_on_timeout", false), "[exit code 0]")
	dir := filepath.Join(cfg.WorkspaceDir, s)
	in := Invocation{Tool: "bash", Arguments: mustJSON(t, map[string]any{"session": s, "command": "echo $FROM_SESSION > started; sleep 2; echo complete"})}
	e := NewExecutor(cfg)
	done := make(chan string, 1)
	go func() {
		out, err := e.Run(t.Context(), in)
		if err != nil {
			out = err.Error()
		}
		done <- out
	}()
	waitFileHas(t, filepath.Join(dir, "started"), "restored")
	ok(t, peer, "session_close", map[string]any{"session": s})
	out := <-done
	contains(t, out, "background job")
	id := jobID(t, out)
	contains(t, ok(t, peer, "job_output", map[string]any{"session": observer, "id": id, "wait": 6, "wait_for": "never"}), "complete", "exited 0")
}

func TestBashDrainAfterHandoff(t *testing.T) {
	needShell(t)
	for _, test := range []struct {
		name  string
		limit int
		kill  bool
	}{
		{"kill", 10, true}, {"deadline", 5, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := Config{DataDir: t.TempDir(), Shell: []string{"bash", "-c"}, BashYieldAfter: 200 * time.Millisecond}
			cs, peer := connect(t, cfg), connect(t, cfg)
			dir := t.TempDir()
			// Start the writer after handoff. It inherits the log pipe past shell exit.
			delay := "2"
			if !test.kill {
				delay = "5"
			}
			cmd := "sleep 0.5; exec > >(sleep " + delay + "; echo late > marker; cat) 2>&1; echo ready > started; echo done"
			id := jobID(t, ok(t, cs, "bash", map[string]any{"command": cmd, "timeout": test.limit, "cwd": dir}))
			waitFileHas(t, filepath.Join(dir, "started"), "ready")
			time.Sleep(300 * time.Millisecond)
			if test.kill {
				contains(t, ok(t, peer, "job_kill", map[string]any{"id": id, "signal": "KILL"}), "sent SIGKILL")
				time.Sleep(2 * time.Second)
			} else {
				contains(t, ok(t, peer, "job_output", map[string]any{"id": id, "wait": 10, "wait_for": "never"}), "stopped at its time limit of 5s")
				time.Sleep(time.Second)
			}
			if _, err := os.Stat(filepath.Join(dir, "marker")); !os.IsNotExist(err) {
				t.Fatalf("inherited writer survived: %v", err)
			}
		})
	}
}

func TestBashHandoffLogGap(t *testing.T) {
	needShell(t)
	cfg := Config{DataDir: t.TempDir(), Shell: []string{"bash", "-c"}, BashYieldAfter: 500 * time.Millisecond, MaxOutput: 256}
	cs := connect(t, cfg)
	// The saved prefix ends in READY and the suffix starts with FALSE.
	// Neither is a line of its own.
	cmd := "printf 'good\\n%0117d\\nREADY-NO\\nNOT-FALSE\\n%0116d\\nlast\\n' 1 2; sleep 1; echo final"
	id := jobID(t, ok(t, cs, "bash", map[string]any{"command": cmd}))
	for _, pattern := range []string{"^READY$", "^FALSE$", "bytes elided"} {
		args := map[string]any{"id": id, "offset": 0, "wait": 3, "wait_for": "(?m)" + pattern}
		if out := ok(t, cs, "job_output", args); strings.Contains(out, "wait_for matched") {
			t.Errorf("stream matched %q: %s", pattern, out)
		}
		if out, failed := call(t, cs, "wait_for", map[string]any{"job": id, "existing": true, "pattern": pattern, "timeout": 2}); !failed {
			t.Errorf("matched %q: %s", pattern, out)
		}
	}
	for _, pattern := range []string{"^good$", "^last$", "^final$"} {
		contains(t, ok(t, cs, "wait_for", map[string]any{"job": id, "existing": true, "pattern": pattern, "timeout": 2}), "matched:")
		contains(t, ok(t, cs, "job_output", map[string]any{"id": id, "offset": 0, "wait_for": "(?m)" + pattern}), "wait_for matched")
	}
}

// A read mark or a small search window can start past the original gap,
// still in the line that was split at handoff.
func TestBashHandoffLogGapResume(t *testing.T) {
	cfg := Config{DataDir: t.TempDir(), MaxOutput: 512}
	cs := connect(t, cfg)
	m := newRegistry(nil, cfg).jobs
	id, err := m.allocate("")
	if err != nil {
		t.Fatal(err)
	}
	j := jobMeta{ID: id, Backend: "pipe", Started: time.Now()}
	w := shellOutput{buf: newCapWriter(cfg.MaxOutput)}
	write := func(s string) {
		t.Helper()
		if _, err := w.Write([]byte(s)); err != nil {
			t.Fatal(err)
		}
	}
	write(strings.Repeat("x", 900))
	log, err := openManagedLog(m.path(id, ".log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	if err := w.promote(log, &j); err != nil {
		t.Fatal(err)
	}
	if err := m.save(j); err != nil {
		t.Fatal(err)
	}
	write("NOT-")
	ok(t, cs, "job_output", map[string]any{"id": id})
	write("READY\nOK\n")
	check := func(pattern string, want bool, args map[string]any) {
		t.Helper()
		args["id"], args["wait_for"] = id, "(?m)^"+pattern+"$"
		out := ok(t, cs, "job_output", args)
		if strings.Contains(out, "wait_for matched") != want {
			t.Errorf("unexpected match result for %q: %s", pattern, out)
		}
	}
	check("READY", false, map[string]any{})
	check("READY", false, map[string]any{"offset": j.Gap.End + 4})
	// The newest 4*max_bytes window starts inside READY.
	check("EADY", false, map[string]any{"offset": 0, "max_bytes": 2})
	check("OK", true, map[string]any{"offset": j.Gap.End + 10})
	write("READY\n")
	check("READY", true, map[string]any{})
}

func TestBashHandoffRawBytes(t *testing.T) {
	needShell(t)
	for _, test := range []struct {
		name, first, second, want string
		limit                     int
	}{
		{"odd", "12345678901X12345678901", "", "12345678901X12345678901", 23},
		{"utf8", "\\317", "\\200", "π", 256},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := Config{DataDir: t.TempDir(), Shell: []string{"bash", "-c"}, BashYieldAfter: 500 * time.Millisecond, MaxOutput: test.limit}
			cs := connect(t, cfg)
			dir := t.TempDir()
			cmd := "printf '" + test.first + "'; while [ ! -f release ]; do sleep 0.05; done; printf '" + test.second + "'"
			id := jobID(t, ok(t, cs, "bash", map[string]any{"command": cmd, "cwd": dir, "timeout": 10}))
			if err := os.WriteFile(filepath.Join(dir, "release"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			ok(t, cs, "job_output", map[string]any{"id": id, "wait": 5, "wait_for": "never"})
			b, err := os.ReadFile(newRegistry(nil, cfg).jobs.path(id, ".log"))
			if err != nil || string(b) != test.want {
				t.Fatalf("log %q, %v; want %q", b, err, test.want)
			}
		})
	}
}
