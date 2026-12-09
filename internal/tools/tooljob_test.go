package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBackgroundSearch(t *testing.T) {
	cfg := statefulConfig(t)
	cs := connect(t, cfg)
	s := startSession(t, cs, "search jobs")
	const line = "needle with $ and *"
	if err := os.WriteFile(filepath.Join(cfg.WorkspaceDir, s, "sample.txt"), []byte("unrelated\n"+line+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	args := map[string]any{"session": s, "pattern": line, "path": ".", "literal": true}
	inline := ok(t, cs, "search_text", args)
	contains(t, inline, "sample.txt:2:", line)
	args["background"] = true
	args["title"] = "Find sample matches"
	started := ok(t, cs, "search_text", args)
	contains(t, started, "search_text is background job", "(Find sample matches)")
	id := jobID(t, started)
	// A new registry follows the job using only its persisted metadata.
	other := connect(t, cfg)
	contains(t, ok(t, other, "wait_for", map[string]any{"session": s, "job": id, "timeout": 15}), "exited 0")
	contains(t, ok(t, other, "wait_for", map[string]any{"session": s, "job": id, "pattern": "needle", "existing": true}), "needle")
	contains(t, ok(t, other, "job_output", map[string]any{"session": s, "id": id}), "(Find sample matches): exited 0", inline)
	contains(t, ok(t, other, "job_list", map[string]any{"session": s}), "TITLE", "Find sample matches")
	// A different title in a poll cannot override or rename the saved job.
	poll := ok(t, other, "job_output", map[string]any{"session": s, "id": id, "title": "Another job"})
	contains(t, poll, "(Find sample matches)", "(no new output)")
	if strings.Contains(poll, "Another job") {
		t.Fatalf("poll replaced the launch title: %q", poll)
	}

	args["pattern"], args["literal"] = "[", false
	delete(args, "title")
	started = ok(t, cs, "search_text", args)
	id = jobID(t, started)
	contains(t, ok(t, other, "wait_for", map[string]any{"session": s, "job": id, "timeout": 15}), "exited 1")
	contains(t, ok(t, other, "job_output", map[string]any{"session": s, "id": id, "title": "Check search syntax"}), "(Check search syntax): exited 1", "pattern")
	contains(t, ok(t, other, "job_output", map[string]any{"session": s, "id": id}), fmt.Sprintf("[job %d: exited 1", id), "(no new output)")
}

func TestNativeWaitHandoff(t *testing.T) {
	cfg := Config{DataDir: t.TempDir(), WaitMaxTimeout: time.Minute}
	cs := connect(t, cfg)
	file := filepath.Join(t.TempDir(), "ready")
	got := ok(t, cs, "wait_for", map[string]any{"file": file, "timeout": 1, "background_on_timeout": true})
	contains(t, got, "wait_for is background job")
	id := jobID(t, got)
	defer ok(t, cs, "job_kill", map[string]any{"id": id, "signal": "KILL"})
	m := newJobManager(filepath.Join(cfg.DataDir, "jobs"), "", "pipe", nil)
	j, err := m.load(id)
	if err != nil || j.limit() != time.Minute {
		t.Fatalf("wait cap: %+v, %v", j, err)
	}
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	contains(t, ok(t, cs, "wait_for", map[string]any{"job": id, "timeout": 15}), "exited 0")
	contains(t, ok(t, cs, "job_output", map[string]any{"id": id}), file, "yes")
}

func TestNativeJobPolicy(t *testing.T) {
	cs := connect(t, Config{ReadOnly: true})
	fails(t, cs, "search_text", map[string]any{"pattern": "x", "background": true}, "job tools")
	// The child has no dispatch entry for management or shell tools.
	err := RunToolJob(context.Background(), strings.NewReader(`{"tool":"bash","args":{"command":"invalid"}}`), os.Stderr)
	if err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("worker accepted an unsupported tool: %v", err)
	}
}

func TestNativeJobKill(t *testing.T) {
	cfg := Config{DataDir: t.TempDir(), JobBackend: "pipe"}
	cs := connect(t, cfg)
	started := ok(t, cs, "wait_for", map[string]any{"file": filepath.Join(t.TempDir(), "absent"), "timeout": 60, "background": true})
	id := jobID(t, started)
	other := connect(t, cfg)
	contains(t, ok(t, other, "job_kill", map[string]any{"id": id, "signal": "KILL"}), "SIGKILL")
	contains(t, ok(t, cs, "wait_for", map[string]any{"job": id, "timeout": 10}), "exited")
}

func TestBackgroundWaitCursorAtAcknowledgement(t *testing.T) {
	cs := connect(t, Config{JobBackend: "pipe"})
	path := filepath.Join(t.TempDir(), "activity.log")
	if err := os.WriteFile(path, []byte("READY old\n"), 0600); err != nil {
		t.Fatal(err)
	}
	out := ok(t, cs, "wait_for", map[string]any{"file": path, "pattern": "^READY", "timeout": 8, "background": true})
	id := jobID(t, out)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString("READY new\n")
	if cerr := f.Close(); err != nil || cerr != nil {
		t.Fatalf("appending event: %v, closing: %v", err, cerr)
	}
	contains(t, ok(t, cs, "wait_for", map[string]any{"job": id, "timeout": 12}), "exited 0")
	contains(t, ok(t, cs, "job_output", map[string]any{"id": id}), "READY new")
}

func TestNativeJobRelativeDataDirectory(t *testing.T) {
	t.Chdir(t.TempDir())
	cs := connect(t, Config{Mode: ModeStateful, DataDir: "state", WorkspaceDir: "workspaces", JobBackend: "pipe"})
	s := startSession(t, cs, "relative job store")
	first := jobID(t, ok(t, cs, "file_info", map[string]any{"session": s, "path": ".", "background": true}))
	second := jobID(t, ok(t, cs, "wait_for", map[string]any{"session": s, "job": first, "background": true}))
	contains(t, ok(t, cs, "wait_for", map[string]any{"session": s, "job": second, "timeout": 15}), "exited 0")
	contains(t, ok(t, cs, "job_output", map[string]any{"session": s, "id": second}), "exited 0", "to end: yes")
}
