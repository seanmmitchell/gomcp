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

// The handoff threshold controls when a handle is offered. It must not
// change which children are stopped by a cancellation or a hard limit.
func TestBashStopChildren(t *testing.T) {
	needShell(t)
	const nested = "bash -c 'echo ready > started; sleep 2; echo late > marker'; echo done"
	const draining = "exec > >(sleep 2; echo late > marker; cat) 2>&1; echo ready > started; echo done"
	for _, tc := range []struct {
		name, command string
		timeout       int
	}{
		{"at-yield", nested, 10},
		{"hard-timeout", nested, 1},
		{"draining", draining, 30},
		{"drain-timeout", draining, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkChildStopped(t, t.TempDir(), []string{"bash", "-c"}, tc.command, tc.timeout)
		})
	}
}

func checkChildStopped(t *testing.T, dir string, shell []string, command string, timeout int) {
	t.Helper()
	e := NewExecutor(Config{DataDir: t.TempDir(), Shell: shell})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	in := Invocation{Tool: "bash", Arguments: mustJSON(t, map[string]any{"command": command, "cwd": dir, "timeout": timeout})}
	done := make(chan struct{})
	var reply string
	var err error
	go func() {
		defer close(done)
		reply, err = e.Run(ctx, in)
	}()
	waitFileHas(t, filepath.Join(dir, "started"), "ready")
	check := time.Now().Add(2300 * time.Millisecond)
	if timeout != 1 {
		// Let the outer shell exit in the process-substitution case.
		select {
		case <-time.After(300 * time.Millisecond):
		case <-done:
			t.Fatalf("returned before Stop: %q, %v", reply, err)
		}
		cancel()
	}
	select {
	case <-done:
	case <-time.After(6 * time.Second):
		t.Fatal("pending after stop")
	}
	if timeout == 1 {
		contains(t, reply, "stopped after 1s timeout")
	} else if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %q, %v", reply, err)
	}
	time.Sleep(time.Until(check))
	if _, err := os.Stat(filepath.Join(dir, "marker")); !os.IsNotExist(err) {
		t.Fatalf("child wrote after stop: %v", err)
	}
}

func TestBashYieldFractionalCap(t *testing.T) {
	needShell(t)
	cs := connect(t, Config{Shell: []string{"bash", "-c"}, BashYieldAfter: 1200 * time.Millisecond, MaxTimeout: 1500 * time.Millisecond})
	out := ok(t, cs, "bash", map[string]any{"command": "sleep 4", "timeout": 1})
	contains(t, out, "stopped after 1s timeout")
}

func TestBashYieldFractionalLimit(t *testing.T) {
	needShell(t)
	cfg := Config{DataDir: t.TempDir(), Shell: []string{"bash", "-c"}, BashYieldAfter: 100 * time.Millisecond, DefaultTimeout: 450 * time.Millisecond}
	cs := connect(t, cfg)
	out := ok(t, cs, "bash", map[string]any{"command": "sleep 5"})
	contains(t, out, "background job")
	id := jobID(t, out)
	j, err := newRegistry(nil, cfg).jobs.load(id)
	if err != nil {
		t.Fatal(err)
	}
	contains(t, out, "expires at "+j.Deadline.Format(time.RFC3339Nano))
	contains(t, ok(t, cs, "job_output", map[string]any{"id": id, "wait": 5}), "stopped at its time limit of 450ms")
	contains(t, ok(t, cs, "job_list", nil), "450ms")
}

func TestBashYieldExtendedStartup(t *testing.T) {
	needShell(t)
	cfg := statefulConfig(t)
	cfg.Shell = []string{"bash", "-c"}
	cfg.BackgroundOnTimeout = true
	cfg.BashYieldAfter = 100 * time.Millisecond
	cfg.JobMaxTimeout = 2 * time.Second
	cs := connect(t, cfg)
	s := startSession(t, cs, "extended startup")
	profile := filepath.Join(t.TempDir(), "profile")
	if err := os.WriteFile(profile, []byte("sleep 6\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BASH_ENV", filepath.ToSlash(profile))
	out := ok(t, cs, "bash", map[string]any{"command": "echo late", "session": s, "timeout": 1})
	if !strings.Contains(out, "stopped after 2s timeout") {
		t.Fatal(out)
	}
}
