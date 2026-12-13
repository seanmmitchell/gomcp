package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBashYieldCancelled(t *testing.T) {
	needShell(t)
	dir := t.TempDir()
	e := NewExecutor(Config{DataDir: t.TempDir(), Shell: []string{"bash", "-c"}})
	call := Invocation{Tool: "bash", Arguments: mustJSON(t, map[string]any{
		"command": "echo ready > started; sleep 10; echo late", "cwd": dir,
	})}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := e.Run(ctx, call)
		done <- err
	}()
	waitFileHas(t, filepath.Join(dir, "started"), "ready")
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel before handoff: %v", err)
	}
	if jobs := e.r.jobs.list(); len(jobs) != 0 {
		t.Fatalf("cancelled command left jobs: %+v", jobs)
	}
}

func TestBashYieldDuringStartup(t *testing.T) {
	needShell(t)
	cfg := statefulConfig(t)
	cfg.Shell = []string{"bash", "-c"}
	cfg.BashYieldAfter = 100 * time.Millisecond
	cs := connect(t, cfg)
	s := startSession(t, cs, "slow startup")
	profile := filepath.Join(t.TempDir(), "profile")
	if err := os.WriteFile(profile, []byte("sleep 5\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BASH_ENV", filepath.ToSlash(profile))
	out := ok(t, cs, "bash", map[string]any{"session": s, "command": "echo late", "timeout": 1})
	contains(t, out, "stopped after 1s timeout")
	contains(t, ok(t, cs, "job_list", map[string]any{"session": s}), "no background jobs")
}

// Use the actual defaults. No expiry sweep runs in this test server, so a
// retained hard deadline must stop the command even without another call.
func TestBashYieldDeadline(t *testing.T) {
	needShell(t)
	cs := connect(t, Config{Shell: []string{"bash", "-c"}})
	contains(t, ok(t, cs, "bash", map[string]any{"command": "echo fast; exit 3"}), "fast", "[exit code 3]")
	contains(t, ok(t, cs, "job_list", nil), "no background jobs")
	out := ok(t, cs, "bash", map[string]any{"command": "echo started; sleep 30", "timeout": 12})
	contains(t, out, "still running after 10s as background job", "expires at", "job_output", "job_kill")
	id := jobID(t, out)
	defer call(t, cs, "job_kill", map[string]any{"id": id, "signal": "KILL"})
	final := ok(t, cs, "job_output", map[string]any{"id": id, "wait": 8, "wait_for": "never"})
	contains(t, final, "started", "stopped at its time limit of 12s")
	if strings.Contains(final, "output wait expired") {
		t.Fatal(final)
	}
}

func TestBashYieldResume(t *testing.T) {
	needShell(t)
	cfg := statefulConfig(t)
	cfg.Shell = []string{"bash", "-c"}
	cfg.BashYieldAfter = 200 * time.Millisecond
	cs := connect(t, cfg)
	s := startSession(t, cs, "recover a build")
	out := ok(t, cs, "bash", map[string]any{
		"session": s, "title": "Build sample",
		"command": "echo $$ >> runs; echo started; for ((i=0; i<150; i++)); do [ -f release ] && break; sleep 0.1; done; echo finished; exit 7",
	})
	contains(t, out, "still running after 200ms", "background job", "Build sample")
	id := jobID(t, out)
	defer call(t, cs, "job_kill", map[string]any{"session": s, "id": id, "signal": "KILL"})
	m := newRegistry(nil, cfg).jobs
	j, err := m.load(id)
	if err != nil || j.limit() != 15*time.Minute || j.AgentSession != s {
		t.Fatalf("early handoff: %+v, %v", j, err)
	}
	waitFileHas(t, m.path(id, ".log"), "started")
	// A cancelled output read should leave the first line available to a
	// reconnected reader, even if its own wait ends before the job does.
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	if _, err := m.output(ctx, j, outputOpts{Wait: time.Minute, Max: 1000}); err != context.DeadlineExceeded {
		t.Fatalf("cancelled read: %v", err)
	}
	other := connect(t, cfg)
	contains(t, ok(t, other, "job_list", map[string]any{"session": s}), "Build sample", "running")
	contains(t, ok(t, other, "job_output", map[string]any{"session": s, "id": id, "wait": 1, "wait_for": "finished"}),
		"running", "started", "wait_for not matched yet", "output wait expired after 1s")
	if got := ok(t, other, "job_output", map[string]any{"session": s, "id": id}); strings.Contains(got, "output wait expired") {
		t.Fatalf("nonblocking read: %s", got)
	}
	if err := os.WriteFile(filepath.Join(j.Cwd, "release"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	contains(t, ok(t, other, "wait_for", map[string]any{"session": s, "job": id, "timeout": 10}), "exited 7")
	contains(t, ok(t, other, "job_output", map[string]any{"session": s, "id": id}), "finished", "exited 7")
	if b, err := os.ReadFile(filepath.Join(j.Cwd, "runs")); err != nil || len(strings.Fields(string(b))) != 1 {
		t.Fatalf("expected one execution: %q, %v", b, err)
	}
}

func TestBashYieldPolicy(t *testing.T) {
	cfg := Config{}.withDefaults()
	contains(t, Instructions(Host{}, cfg, ""), "job ID after 10s", "Cancelling job_output", "job_list")
	if cfg.canYieldBash(10*time.Second) || !cfg.canYieldBash(11*time.Second) {
		t.Fatal("only yield before the execution timeout")
	}
	for _, name := range []string{"job_output", "job_list", "job_kill"} {
		cfg.Disabled = []string{name}
		if cfg.canYieldBash(time.Minute) || strings.Contains(Instructions(Host{}, cfg, ""), "job ID after") {
			t.Errorf("offered early handoff without %s", name)
		}
	}
	cfg.Disabled = nil
	cfg.JobMaxTimeout = time.Minute
	if cfg.canYieldBash(2*time.Minute) || !cfg.canYieldBash(time.Minute) {
		t.Fatal("early handoff must fit the job cap")
	}
	cfg.BashYieldAfter = -1
	if cfg.canYieldBash(time.Minute) || strings.Contains(Instructions(Host{}, cfg, ""), "job ID after") {
		t.Fatal("offered disabled handoff")
	}
}

func TestBashYieldOverrides(t *testing.T) {
	needShell(t)
	cfg := Config{Shell: []string{"bash", "-c"}, BashYieldAfter: 100 * time.Millisecond,
		BackgroundOnTimeout: true, JobMaxTimeout: time.Minute}
	cs := connect(t, cfg)
	args := map[string]any{"command": "sleep 10", "timeout": 1, "background_on_timeout": false}
	contains(t, ok(t, cs, "bash", args), "stopped after 1s timeout")
	args["background_on_timeout"] = true
	explicit := ok(t, cs, "bash", args)
	contains(t, explicit, "foreground timeout 1s")
	ok(t, cs, "job_kill", map[string]any{"id": jobID(t, explicit), "signal": "KILL"})
	args["background_on_timeout"] = nil
	out := ok(t, cs, "bash", args)
	contains(t, out, "still running after 100ms")
	id := jobID(t, out)
	defer call(t, cs, "job_kill", map[string]any{"id": id, "signal": "KILL"})
	contains(t, ok(t, cs, "job_output", map[string]any{"id": id, "wait": 2}), "running", "output wait expired after 2s", "(no new output)")
}

func TestBashYieldSmallBudget(t *testing.T) {
	needShell(t)
	cfg := Config{MaxOutput: 64, BashYieldAfter: 100 * time.Millisecond, Shell: []string{"bash", "-c"}}
	cs := connect(t, cfg)
	reply := ok(t, cs, "bash", map[string]any{"command": "sleep 5", "title": strings.Repeat("x", 100)})
	if reply != "job 1" {
		t.Fatalf("missing compact ID: %q", reply)
	}
	ok(t, cs, "job_kill", map[string]any{"id": 1})
	cfg.MaxOutput = 4
	if cfg.canYieldBash(time.Second) {
		t.Fatal("automatic handoff with no room for a job ID")
	}
}

// MSYS can reparent shell helpers. A reconnected job_kill must stop them
// too, even if the shell itself has already acknowledged the signal.
func TestBashYieldKillFromPeer(t *testing.T) {
	needShell(t)
	cfg := Config{DataDir: t.TempDir(), Shell: []string{"bash", "-c"}, BashYieldAfter: 200 * time.Millisecond}
	dir := t.TempDir()
	out := ok(t, connect(t, cfg), "bash", map[string]any{
		"cwd": dir, "command": "bash -c 'echo ready > started; sleep 2; echo late > marker'; echo done",
	})
	contains(t, out, "background job")
	waitFileHas(t, filepath.Join(dir, "started"), "ready")
	other := connect(t, cfg)
	id := jobID(t, out)
	contains(t, ok(t, other, "job_kill", map[string]any{"id": id}), "sent SIGTERM")
	time.Sleep(2200 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(dir, "marker")); !os.IsNotExist(err) {
		t.Fatalf("nested shell survived job_kill: %v", err)
	}
}

func TestBashInlineLogCleanup(t *testing.T) {
	needShell(t)
	cfg := Config{DataDir: t.TempDir(), Shell: []string{"bash", "-c"}}
	dir := t.TempDir()
	out := ok(t, connect(t, cfg), "bash", map[string]any{
		"cwd": dir, "command": "(sleep 1; echo done > marker) & echo inline",
	})
	contains(t, out, "inline", "[exit code 0]")
	waitFileHas(t, filepath.Join(dir, "marker"), "done")
	// The last inherited handle can take a moment to close on Windows.
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		logs, err := filepath.Glob(filepath.Join(cfg.DataDir, "jobs", "*.log"))
		if err != nil {
			t.Fatal(err)
		}
		if len(logs) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("orphaned inline logs: %v", logs)
		}
	}
}
