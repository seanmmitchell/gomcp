package tools

import (
	"context"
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
	m.pipes[j.ID] = &pipeJob{} // the local manager still owns this running job
	// New-only starts inside an old line. Its suffix cannot match a line
	// anchor. The still-running job can print a prompt in several writes.
	write(".log", "pre")
	check, _, err := m.waitForPattern(j, regexp.MustCompile("^READY$"), false)
	if err != nil {
		t.Fatal(err)
	}
	write(".log", "READY\n\x1b[31mRE")
	mustCheck(t, check, false, "existing: true")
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
	fails(t, cs, "wait_for", map[string]any{"job": 1, "pattern": "^READY$"}, "existing: true")
	fails(t, cs, "wait_for", map[string]any{"job": 1, "pattern": `^missing\d+$`, "existing": true},
		"exited 7 without matching \"^missing\\d+$\"\nlast output: READY\nunread")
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
		mustCheck(t, func(ctx context.Context) (bool, string, error) { return tail.check(ctx, true) }, s != "false", "")
	}
}

func TestBufferedJobPatternWhitespace(t *testing.T) {
	dir := t.TempDir()
	m := newJobManager(filepath.Join(dir, "jobs"), "unused", "pipe", nil)
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := m.save(jobMeta{ID: 1, Backend: "pipe", Started: time.Now()}); err != nil {
		t.Fatal(err)
	}
	log := "beat 35\r\nbeat 159\nbeat 160\nbeat 179\r\nbeat\t181\nbeat 40\r\n\x1b[32mX-DONE rc=0\x1b[0m\r\npadded \r\nprompt"
	if err := os.WriteFile(m.path(1, ".log"), []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.path(1, ".exit"), []byte("0"), 0o600); err != nil {
		t.Fatal(err)
	}
	cs := connect(t, Config{DataDir: dir, JobBackend: "pipe"})
	for _, tc := range []struct {
		expr   string
		strict bool
		want   bool
	}{
		{"beat 35", false, true}, {"beat 35 ", false, true}, {"beat 35 ", true, false},
		{"beat 15[0-9] ", false, true}, {`beat 16[0-9]\s`, false, true}, {`beat 17[0-9]$`, false, true},
		{`beat\s+18[0-9]`, false, true}, {`beat 40\s`, false, true}, {`beat 40\r`, true, true},
		{`beat 40[[:space:]]`, false, true}, {`beat 40[^0-9]`, false, true}, {`beat 40.?$`, false, true},
		{`\n`, true, true}, {"\n X-DONE rc=0 \n", false, true}, {"X-DONE rc=0\r\n", true, true},
		{"X-DONE rc=0 ", true, false}, {"padded ", true, true}, {" padded ", true, false},
		{"prompt\n", true, false}, {`beat 159\r`, true, false}, {"beat  35", false, false},
	} {
		args := map[string]any{"job": 1, "pattern": tc.expr, "existing": true, "match_lead_and_tail_whitespace": tc.strict}
		out, failed := call(t, cs, "wait_for", args)
		if failed == tc.want || (!failed && !strings.Contains(out, "matched:")) {
			t.Errorf("pattern %q, strict %v: got %q (failed %v), want match %v", tc.expr, tc.strict, out, failed, tc.want)
		}
	}
	for _, strict := range []bool{false, true} {
		out := ok(t, cs, "job_output", map[string]any{"id": 1, "offset": 0, "wait_for": "X-DONE rc=0 ", "match_lead_and_tail_whitespace": strict})
		if strings.Contains(out, "wait_for matched") == strict {
			t.Errorf("job_output strict %v: %s", strict, out)
		}
	}
}

func TestJobPatternGrowingLine(t *testing.T) {
	m := newJobManager(t.TempDir(), "unused", "pipe", nil)
	j := jobMeta{ID: 1, Backend: "pipe", Started: time.Now()}
	m.pipes[j.ID] = &pipeJob{}
	check, _, err := m.waitForPattern(j, regexp.MustCompile("READY$"), false)
	if err != nil {
		t.Fatal(err)
	}
	appendText := func(s string) {
		t.Helper()
		f, err := os.OpenFile(m.path(j.ID, ".log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.WriteString(s)
		if closeErr := f.Close(); err != nil || closeErr != nil {
			t.Fatalf("write: %v, close: %v", err, closeErr)
		}
	}
	appendText(strings.Repeat("x", 8192))
	mustCheck(t, check, false, "running")
	appendText("READY")
	mustCheck(t, check, false, "running") // growing by five bytes doesn't rescan 8 KiB
	mustCheck(t, check, true, "matched:") // a prompt which stops growing still matches
}

func TestJobPatternBeforeStatusAndAfterExit(t *testing.T) {
	m := newJobManager(t.TempDir(), "unused", "pipe", nil)
	j := jobMeta{ID: 1, Backend: "pipe", Started: time.Now()}
	write := func(ext, text string) {
		t.Helper()
		if err := os.WriteFile(m.path(j.ID, ext), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(".log", "already ready")
	m.afterExitRead = func() { t.Fatal("asked for process state before matching existing output") }
	check, _, err := m.waitForPattern(j, regexp.MustCompile("^already ready$"), true)
	if err != nil {
		t.Fatal(err)
	}
	mustCheck(t, check, true, "matched: already ready")

	write(".log", "first\n")
	m.afterExitRead = func() {
		write(".log", "first\nlast prompt")
		write(".exit", "0")
	}
	check, _, err = m.waitForPattern(j, regexp.MustCompile("^last prompt$"), false)
	if err != nil {
		t.Fatal(err)
	}
	mustCheck(t, check, true, "matched: last prompt")
}

func TestJobPatternMissOnExit(t *testing.T) {
	m := newJobManager(t.TempDir(), "unused", "pipe", nil)
	j := jobMeta{ID: 1, Backend: "pipe", Started: time.Now()}
	m.afterExitRead = func() {
		if err := os.WriteFile(m.path(j.ID, ".log"), []byte(strings.Repeat("x", 4096)+"\r\n\x1b[32mlast line\x1b[0m\r\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(m.path(j.ID, ".exit"), []byte("0"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	check, what, err := m.waitForPattern(j, regexp.MustCompile(`sweep-rc=\d+`), false)
	if err != nil {
		t.Fatal(err)
	}
	if what != `job 1 output matching "sweep-rc=\d+"` {
		t.Fatalf("wait description: %s", what)
	}
	ok, _, err := check(context.Background())
	if ok || err == nil {
		t.Fatalf("missing marker at exit: matched %v, err %v", ok, err)
	}
	msg := err.Error()
	contains(t, msg, `exited 0 without matching "sweep-rc=\d+"`, "last output: …", "last line")
	if len(msg) > 650 || strings.ContainsAny(msg, "\x1b\r") {
		t.Errorf("expected bounded, cleaned output: %q", msg)
	}
}

func TestJobPatternRewrittenLog(t *testing.T) {
	m := newJobManager(t.TempDir(), "unused", "pipe", nil)
	j := jobMeta{ID: 1, Backend: "pipe", Started: time.Now()}
	m.pipes[j.ID] = &pipeJob{}
	path := m.path(j.ID, ".log")
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("discard\n")
	check, _, err := m.waitForPattern(j, regexp.MustCompile("^READY$"), false)
	if err != nil {
		t.Fatal(err)
	}
	write("READY\nxx") // same inode and length after truncation
	mustCheck(t, check, true, "matched: READY")

	write("ST")
	check, _, err = m.waitForPattern(j, regexp.MustCompile("^START$"), true)
	if err != nil {
		t.Fatal(err)
	}
	mustCheck(t, check, false, "running")
	write("xxART\n") // the old partial line must not join the new suffix
	mustCheck(t, check, false, "running")
}
