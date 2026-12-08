package tools

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestWaitJobPattern(t *testing.T) {
	dir := t.TempDir()
	m := newJobManager(filepath.Join(dir, "jobs"), "unused", "pipe", nil)
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	j := jobMeta{ID: 1, Backend: "pipe", Started: time.Now()}
	if err := m.save(j); err != nil {
		t.Fatal(err)
	}
	write := func(ext, text string) {
		t.Helper()
		f, err := os.OpenFile(m.path(j.ID, ext), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.WriteString(text)
		if cerr := f.Close(); err != nil || cerr != nil {
			t.Fatalf("writing %s: %v, closing: %v", ext, err, cerr)
		}
	}
	m.pipes[j.ID] = nil // the local manager still owns this running job
	// New-only starts inside an old line. Its suffix cannot match a line
	// anchor. The still-running job can print a prompt in several writes.
	write(".log", "pre")
	check, _, err := m.waitForPattern(j, regexp.MustCompile("^READY$"), false)
	if err != nil {
		t.Fatal(err)
	}
	write(".log", "READY\n\x1b[31mRE")
	mustCheck(t, check, false, "running")
	write(".log", "ADY\x1b[0m")
	mustCheck(t, check, true, "matched: READY")
	// Record a final marker as job_output would see it after startup.
	if err := os.WriteFile(m.path(j.ID, ".log"), []byte("READY\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	write(".read", "6") // startup saw READY, which a caller now wants to wait for
	write(".log", "unread\n")
	write(".exit", "7")
	cs := connect(t, Config{DataDir: dir, JobBackend: "pipe"})
	contains(t, ok(t, cs, "wait_for", map[string]any{"job": 1, "pattern": "^READY$", "existing": true}), "matched: READY")
	fails(t, cs, "wait_for", map[string]any{"job": 1, "pattern": "^READY$"}, "exited 7 without matching")
	fails(t, cs, "wait_for", map[string]any{"job": 1, "pattern": "^missing$", "existing": true}, "exited 7 without matching")
	out := ok(t, cs, "job_output", map[string]any{"id": 1})
	contains(t, out, "unread")
	if strings.Contains(out, "READY") {
		t.Fatalf("wait rewound the job's read position: %s", out)
	}

	for _, cfg := range []Config{{ReadOnly: true}, {Disabled: []string{"job_output"}}, {ReadOnly: true, AuditLogDetails: true}} {
		cfg.DataDir, cfg.JobBackend = dir, "pipe"
		cs := connect(t, cfg)
		fails(t, cs, "wait_for", map[string]any{"job": 1, "pattern": "READY", "existing": true}, "requires job_output")
		contains(t, ok(t, cs, "wait_for", map[string]any{"job": 1}), "exited 7")
	}

}

func TestWaitJobPatternLargeLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "1.log")
	if err := os.WriteFile(path, []byte("early\n"+strings.Repeat("a", tailRead+1)+"false\n\x1b[32mlate\x1b[0m\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"early", "late", "false"} {
		tail := &jobLogWait{path: path, pattern: regexp.MustCompile("^" + s + "$")}
		mustCheck(t, tail.check, s != "false", "")
	}
}
