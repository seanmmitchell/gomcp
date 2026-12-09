package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestExtendedJobLimit(t *testing.T) {
	const day = 24 * time.Hour
	for _, tc := range []struct{ timeout, cap, want time.Duration }{
		{time.Second, 0, day + time.Second},
		{8*time.Hour - time.Second, 0, day + 8*time.Hour - time.Second},
		{8 * time.Hour, 0, 3*day + 8*time.Hour},
		{day - time.Second, 0, 4*day - time.Second},
		{day, 0, 8 * day},
		{3*day - time.Second, 0, 10*day - time.Second},
		{3 * day, 0, 0},
		{4 * day, 0, 0},
		{time.Hour, 2 * time.Hour, 2 * time.Hour},
		{time.Hour, time.Hour, time.Hour},
	} {
		if got := extendedJobLimit(tc.timeout, tc.cap); got != tc.want {
			t.Errorf("extendedJobLimit(%s, %s) = %s, want %s", tc.timeout, tc.cap, got, tc.want)
		}
	}
}

func TestBashTimeoutHandoff(t *testing.T) {
	needShell(t)
	cfg := statefulConfig(t)
	cfg.Shell = []string{"bash", "-c"}
	cfg.JobBackend = "pipe"
	cs := connect(t, cfg)
	session := startSession(t, cs, "foreground handoff")
	bash := sessionBash(t, cs, session)
	jobs := newJobManager(filepath.Join(cfg.DataDir, "jobs"), "", "pipe", cfg.Shell)

	fast := bash("mkdir sub && cd sub && export HANDOFF_TEST=original; echo fast; exit 3", "background_on_timeout", true)
	contains(t, fast, "fast", "[session cwd:", "[exit code 3]")
	if entries := jobs.list(); len(entries) != 0 {
		t.Fatalf("inline result left jobs: %+v", entries)
	}
	out := bash(`echo "$$:$HANDOFF_TEST" >> launches; echo before; while [ ! -f release ]; do sleep 0.1; done; cd ..; export HANDOFF_TEST=changed; echo "after $$"; exit 7`,
		"timeout", 1, "background_on_timeout", true, "title", "Wait for release")
	contains(t, out, "foreground timeout 1s", "continuing as background job", "(Wait for release)", "expires at")
	id := jobID(t, out)
	t.Cleanup(func() { _, _ = call(t, cs, "job_kill", map[string]any{"session": session, "id": id, "signal": "KILL"}) })
	j, err := jobs.load(id)
	if err != nil {
		t.Fatal(err)
	}
	if j.AgentSession != session || filepath.Base(j.Cwd) != "sub" || j.limit() != 24*time.Hour+time.Second {
		t.Fatalf("wrong handoff metadata: %+v", j)
	}
	// Follow the job through another registry using only its saved record.
	other := connect(t, cfg)
	args := map[string]any{"session": session, "id": id}
	contains(t, ok(t, other, "job_output", args), "before", "(Wait for release): running")
	fails(t, cs, "job_input", map[string]any{"session": session, "id": id, "input": "x"}, "closed stdin")
	contains(t, bash("touch release"), "[exit code 0]")
	contains(t, ok(t, other, "wait_for", map[string]any{"session": session, "job": id, "timeout": 15}), "exited 7")
	data, err := os.ReadFile(filepath.Join(j.Cwd, "launches"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Fields(string(data))
	if len(lines) != 1 || !strings.HasSuffix(lines[0], ":original") {
		t.Fatalf("expected one launch with inherited state: %q", data)
	}
	contains(t, ok(t, other, "job_output", args), "after "+strings.TrimSuffix(lines[0], ":original"), "exited 7")
	contains(t, bash(`echo "${PWD##*/}:$HANDOFF_TEST"`), "sub:original")
}

func TestForegroundLogClipping(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "output")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	const sample = "first line\nsecond line\nlast line"
	if _, err := f.WriteString(sample); err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int{2, 13, len(sample), 100} {
		out, err := foregroundLog(f, limit)
		want := newCapWriter(limit)
		want.Write([]byte(sample))
		if err != nil || out != want.String() {
			t.Errorf("limit %d: %q, %v; want %q", limit, out, err, want.String())
		}
	}
}

func TestBashHandoffPolicy(t *testing.T) {
	needShell(t)
	cfg := Config{DataDir: t.TempDir(), Shell: []string{"bash", "-c"}, JobBackend: "pipe",
		BackgroundOnTimeout: true, MaxTimeout: time.Second, JobMaxTimeout: 3 * time.Second}
	cs := connect(t, cfg)
	// A request longer than the configured foreground maximum uses that
	// maximum for handoff. The saved deadline observes the total job cap.
	got := ok(t, cs, "bash", map[string]any{"command": "sleep 30", "timeout": 90000})
	contains(t, got, "foreground timeout 1s")
	id := jobID(t, got)
	defer ok(t, cs, "job_kill", map[string]any{"id": id, "signal": "KILL"})
	jobs := newJobManager(filepath.Join(cfg.DataDir, "jobs"), "", "pipe", cfg.Shell)
	j, err := jobs.load(id)
	if err != nil || j.limit() != 3*time.Second {
		t.Fatalf("capped job: %+v, %v", j, err)
	}
	time.Sleep(time.Until(*j.Deadline))
	contains(t, ok(t, cs, "job_list", nil), "stopped at its time limit of 3s")
	got = ok(t, cs, "bash", map[string]any{"command": "sleep 30", "background_on_timeout": false})
	contains(t, got, "[stopped after 1s timeout")
	cfg.JobMaxTimeout = cfg.MaxTimeout
	got = ok(t, connect(t, cfg), "bash", map[string]any{"command": "sleep 30"})
	contains(t, got, "[stopped after 1s timeout")
}

func TestBashHandoffCancelled(t *testing.T) {
	needShell(t)
	dir := t.TempDir()
	m := newJobManager(filepath.Join(dir, "jobs"), "", "pipe", []string{"bash", "-c"})
	h := managedCommand{jobs: m, command: "sleep 30", limit: 24 * time.Hour}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := h.run(ctx, runOpts{Dir: dir, Timeout: time.Minute, Max: 1000}, "bash", "-c", h.command)
		done <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	for len(m.list()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("process never started")
		}
		time.Sleep(25 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancelled foreground call did not return")
	}
	if len(m.list()) != 0 {
		t.Fatal("client cancellation handed off a job")
	}
}

func TestBashHandoffWithoutJobOutput(t *testing.T) {
	needShell(t)
	cfg := Config{DataDir: t.TempDir(), BackgroundOnTimeout: true, Disabled: []string{"job_output"}, Shell: []string{"bash", "-c"}}
	cs := connect(t, cfg)
	args := map[string]any{"command": "sleep 10", "timeout": 1}
	contains(t, ok(t, cs, "bash", args), "stopped after 1s timeout")
	args["background_on_timeout"] = true
	fails(t, cs, "bash", args, "job_output")
	if jobs := newRegistry(nil, cfg).jobs.list(); len(jobs) != 0 {
		t.Fatalf("unexpected jobs: %v", jobs)
	}
}

func TestBashHandoffRestoresBeforeSessionClose(t *testing.T) {
	needShell(t)
	cfg := statefulConfig(t)
	cfg.Shell = []string{"bash", "-c"}
	cs := connect(t, cfg)
	s := startSession(t, cs, "slow shell startup")
	observer := startSession(t, cs, "watch job")
	contains(t, sessionBash(t, cs, s)("export HANDOFF_VALUE=restored"), "[exit code 0]")
	profile := filepath.Join(t.TempDir(), "profile")
	if err := os.WriteFile(profile, []byte("sleep 2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BASH_ENV", filepath.ToSlash(profile))
	release := filepath.Join(cfg.WorkspaceDir, s, "release")
	out := ok(t, cs, "bash", map[string]any{"session": s, "timeout": 1, "background_on_timeout": true,
		"command": "while [ ! -f release ]; do sleep 0.1; done; echo value=$HANDOFF_VALUE"})
	job := jobID(t, out)
	defer ok(t, cs, "job_kill", map[string]any{"session": observer, "id": job, "signal": "KILL"})
	ok(t, cs, "session_close", map[string]any{"session": s})
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	contains(t, ok(t, cs, "wait_for", map[string]any{"session": observer, "job": job, "timeout": 15}), "exited 0")
	contains(t, ok(t, cs, "job_output", map[string]any{"session": observer, "id": job}), "value=restored")
}
