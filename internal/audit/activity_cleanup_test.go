package audit

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/gofrs/flock"

	"github.com/seanmmitchell/gomcp/internal/tools"
)

func TestOpenCleansAbandonedActivity(t *testing.T) {
	const helper = "GOMCP_TEST_ABANDON_ACTIVITY"
	ctx := t.Context()
	if dir := os.Getenv(helper); dir != "" {
		st := open(t, Options{Driver: "sqlite", DSN: filepath.Join(dir, "audit.db"), Host: "guest"})
		id, err := st.Begin(ctx, tools.CallRecord{Started: time.Now().Add(-time.Hour), PID: os.Getpid(), Host: "guest", Tool: "job_output"})
		if err != nil || id != 1 || st.running[id] == nil {
			t.Fatal(id, err)
		}
		os.Exit(23) // simulate loss of the owner before Finish or Close
	}
	dir := privateDir(t)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestOpenCleansAbandonedActivity$")
	cmd.Env = append(os.Environ(), helper+"="+dir)
	if out, err := cmd.CombinedOutput(); err == nil || cmd.ProcessState.ExitCode() != 23 {
		t.Fatalf("helper: %v, %s", err, out)
	}
	files, err := filepath.Glob(filepath.Join(dir, "active-calls", "*.lock"))
	if err != nil || len(files) != 1 {
		t.Fatal(files, err)
	}
	path := files[0]
	opts := Options{Driver: "sqlite", DSN: filepath.Join(dir, "audit.db"), Host: "guest"}
	first := open(t, opts)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("fresh lock removed: %v", err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		st := open(t, opts)
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("abandoned activity file survived: %v", err)
		}
		if rec := get(t, st, 1); rec.State != tools.StateInterrupted {
			t.Fatalf("receipt: %+v", rec)
		}
		if n, err := st.Prune(ctx, time.Minute); err != nil || n != 0 {
			t.Fatalf("pruned %d receipts: %v", n, err)
		}
	}
	if err := first.Finish(ctx, 1, tools.CallRecord{OK: true}); err != nil {
		t.Fatal(err)
	}
	if !get(t, first, 1).OK {
		t.Fatal("lost late result")
	}
}

func TestActivitySweepBlocksPublication(t *testing.T) {
	st := &Store{activityDir: privateDir(t)}
	row := toolCall{PID: int64(os.Getpid()), ID: 1, StartedAt: time.Now()}
	gate, err := st.activityGate()
	if err != nil {
		t.Fatal(err)
	}
	if err := gate.Lock(); err != nil {
		t.Fatal(err)
	}
	defer gate.Close()
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(started)
		lock, err := st.lockCall(row)
		releaseActivity(lock)
		done <- err
	}()
	<-started
	select {
	case err := <-done:
		t.Fatalf("publication bypassed sweep: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if _, err := os.Stat(st.activityPath(row)); !os.IsNotExist(err) {
		t.Fatalf("created file before acquiring the gate: %v", err)
	}
	if err := gate.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("publication blocked after sweep")
	}
}

func TestActivitySweepPreservesUncertainFiles(t *testing.T) {
	st := open(t, Options{Driver: "sqlite", DSN: filepath.Join(privateDir(t), "audit.db")})
	if err := os.Mkdir(st.activityDir, 0700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	row := toolCall{PID: int64(deadPID(t)), ID: 1, StartedAt: old}
	create := func(path, body string) os.FileInfo {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
		info, err := activityFileInfo(path)
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	path := st.activityPath(row)
	info := create(path, "")
	// Simulate a different PID namespace. A held activity lock wins
	// over the sweeper's view of a dead PID.
	owner := flock.New(path, flock.SetFlag(os.O_RDWR))
	if err := owner.Lock(); err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	st.sweepActivity(t.Context())
	if !st.hasActivityLock(row) {
		t.Fatal("removed an active lock")
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}

	// Hold the same gate as a creator in the gap before its Lock.
	gate, err := st.activityGate()
	if err != nil {
		t.Fatal(err)
	}
	if err := gate.RLock(); err != nil {
		t.Fatal(err)
	}
	defer gate.Close()
	st.sweepActivity(t.Context())
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("removed a file during publication: %v", err)
	}
	if err := gate.Close(); err != nil {
		t.Fatal(err)
	}

	// Replace the entry between the scan and lock probe.
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	replacement := create(path, "")
	st.removeAbandonedActivity(info)
	if current, err := os.Stat(path); err != nil || !os.SameFile(replacement, current) {
		t.Fatalf("lost replacement: %v", err)
	}

	files := []os.FileInfo{create(path+".extra", ""), create(filepath.Join(st.activityDir, "unrelated.lock"), "")}
	row.ID++
	files = append(files, create(st.activityPath(row), "keep"))
	row.ID++
	row.StartedAt = time.Now()
	files = append(files, create(st.activityPath(row), ""))
	row.StartedAt = old
	row.PID = int64(os.Getpid())
	files = append(files, create(st.activityPath(row), ""))
	st.sweepActivity(t.Context())
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("eligible file survived: %v", err)
	}
	for _, file := range files {
		if current, err := os.Lstat(filepath.Join(st.activityDir, file.Name())); err != nil || !os.SameFile(file, current) {
			t.Errorf("lost %q: %v", file.Name(), err)
		}
	}
}
