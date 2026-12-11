package tools

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// memAudit is an in-memory Audit for tests.
type memAudit struct {
	mu   sync.Mutex
	recs []CallRecord
}

func (m *memAudit) Record(_ context.Context, c CallRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	c.ID = int64(len(m.recs) + 1)
	m.recs = append(m.recs, c)
	return nil
}

func (m *memAudit) Query(_ context.Context, q AuditQuery) ([]CallRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []CallRecord
	for i := len(m.recs) - 1; i >= 0; i-- {
		c := m.recs[i]
		switch {
		case q.ID != 0 && c.ID != q.ID,
			q.BeforeID > 0 && c.ID >= q.BeforeID,
			q.Tool != "" && c.Tool != q.Tool,
			q.AgentSession != "" && c.AgentSession != q.AgentSession,
			q.Failed && c.OK,
			!q.Since.IsZero() && c.Started.Before(q.Since),
			q.Contains != "" && !strings.Contains(c.Args+c.Output+c.Error, q.Contains):
			continue
		}
		out = append(out, c)
		if q.Limit > 0 && len(out) == q.Limit {
			break
		}
	}
	return out, nil
}

func (m *memAudit) all() []CallRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]CallRecord(nil), m.recs...)
}

func TestCleanTerminal(t *testing.T) {
	in := "\x1b]0;title\x07\x1b[1;31mred\x1b[0m\r\nab\bc\rxyz\nprogress 10%\rprogress 100%\r\n\x1b(Bdone\x07\n"
	want := "red\nxyz\nprogress 100%\ndone\n"
	if got := cleanTerminal([]byte(in)); got != want {
		t.Fatalf("cleanTerminal = %q, want %q", got, want)
	}
}

func TestJobListEscapesFields(t *testing.T) {
	m := newJobManager(t.TempDir(), "", "pipe", nil)
	j := jobMeta{ID: 1, Backend: "pipe", Started: time.Now(), Cwd: "dir\none\r", Command: "cmd\ttwo\n\x1b"}
	if err := m.save(j); err != nil {
		t.Fatal(err)
	}
	list, err := (&registry{jobs: m}).jobList(t.Context(), jobListIn{})
	if err != nil {
		t.Fatal(err)
	}
	contains(t, list, `dir\none\r`, `cmd\ttwo\n\x1b`)
}

func TestCleanJobTitle(t *testing.T) {
	title := cleanJobTitle("  Build\timage\n\x1b" + strings.Repeat("界", 100))
	if !strings.HasPrefix(title, `Build image \x1b`) || !utf8.ValidString(title) || len(title) >= 150 {
		t.Fatalf("unexpected display title %q", title)
	}
}

func (m *jobManager) start(ctx context.Context, command, cwd string, limit time.Duration) (jobMeta, error) {
	return m.startIn(ctx, command, cwd, limit, jobLaunch{})
}

func TestJobsPipe(t *testing.T) {
	if !have("bash") {
		t.Skip("bash not installed")
	}
	testJobs(t, Config{JobBackend: "pipe"}, "pipe")
}

func TestJobsTmux(t *testing.T) {
	if runtime.GOOS == "windows" || !have("tmux") {
		t.Skip("needs tmux")
	}
	socket := fmt.Sprintf("gomcp-test-%d", os.Getpid())
	killTmuxServer(t, socket)
	cs := testJobs(t, Config{JobBackend: "tmux", TmuxSocket: socket}, "tmux")

	// An interactive prompt: wait for it, answer it, read the screen.
	got := ok(t, cs, "bash", map[string]any{"command": "read -p 'name? ' n; echo hi $n; sleep 60", "background": true, "title": "Read a name"})
	contains(t, got, "tmux -L "+shellQuote(socket)+" attach -t '=gomcp-")
	id := jobID(t, got)
	contains(t, ok(t, cs, "job_output", map[string]any{"id": id, "offset": 0, "wait_for": `name\? $`, "wait": 10}), "name? ", "wait_for matched")
	contains(t, ok(t, cs, "job_input", map[string]any{"id": id, "input": "bob", "wait_for": "hi bob"}), "hi bob")
	contains(t, ok(t, cs, "job_output", map[string]any{"id": id, "screen": true}), "(Read a name)", "visible screen", "name? bob", "hi bob")
	// Ctrl-C ends the sleep.
	ok(t, cs, "job_input", map[string]any{"id": id, "keys": []string{"C-c"}, "no_enter": true})
	contains(t, ok(t, cs, "wait_for", map[string]any{"job": id, "timeout": 10}), "yes")
	fails(t, cs, "job_input", map[string]any{"id": id, "keys": []string{"rm -rf"}}, "not a key name")
	contains(t, ok(t, cs, "job_list", nil), fmt.Sprintf("tmux -L %s attach -t '=gomcp-%d'", shellQuote(socket), id))

	// tmux takes an argument that ends in ";" for the end of a command: a
	// command or input that ends in one must reach the job whole.
	id = jobID(t, ok(t, cs, "bash", map[string]any{"command": `find /dev/null -exec echo found {} \;`, "background": true}))
	contains(t, ok(t, cs, "wait_for", map[string]any{"job": id, "timeout": 10}), "yes")
	contains(t, ok(t, cs, "job_output", map[string]any{"id": id, "offset": 0}), "exited 0", "found /dev/null")
	id = jobID(t, ok(t, cs, "bash", map[string]any{"command": "cat", "background": true}))
	contains(t, ok(t, cs, "job_input", map[string]any{"id": id, "input": "semi;", "wait_for": `semi;\s+semi;`, "wait": 10}), "wait_for matched")
	contains(t, ok(t, cs, "job_input", map[string]any{"id": id, "keys": []string{";", "Enter"}, "wait_for": `;\s+;`, "wait": 10}), "wait_for matched")
	ok(t, cs, "job_kill", map[string]any{"id": id, "signal": "KILL", "remove": true})
}

func TestTmuxArg(t *testing.T) {
	for in, want := range map[string]string{"": "", "ls": "ls", "ls;": `ls\;`, `x \;`: `x \\;`, ";": `\;`, "a;b": "a;b"} {
		if got := tmuxArg(in); got != want {
			t.Errorf("tmuxArg(%q) = %q, want %q", in, got, want)
		}
	}
}

// testJobs runs the backend-independent job checks and returns the session.
func testJobs(t *testing.T, cfg Config, backend string) *mcp.ClientSession {
	cs := connect(t, cfg)

	got := ok(t, cs, "bash", map[string]any{"command": "echo start; read line; echo got:$line; exit 4", "background": true, "title": "Read\n a line"})
	contains(t, got, "started background job 1 (Read a line) ("+backend+" backend)", "start")
	contains(t, ok(t, cs, "wait_for", map[string]any{"job": 1, "pattern": "^start$", "existing": true, "timeout": 5}), "matched: start")
	contains(t, ok(t, cs, "job_input", map[string]any{"id": 1, "input": "hello", "wait_for": "got:hello", "wait": 10}), "got:hello")
	contains(t, ok(t, cs, "wait_for", map[string]any{"job": 1, "timeout": 10}), "job 1 to end: yes", "exited 4")
	all := ok(t, cs, "job_output", map[string]any{"id": 1, "offset": 0})
	contains(t, all, "[job 1 (Read a line): exited 4", "start", "got:hello")
	contains(t, ok(t, cs, "job_list", nil), "exited 4", "echo start")
	fails(t, cs, "job_input", map[string]any{"id": 1, "input": "more"}, "not running")
	contains(t, ok(t, cs, "job_kill", map[string]any{"id": 1, "remove": true}), "removed")
	fails(t, cs, "job_output", map[string]any{"id": 1}, "no job 1")

	got = ok(t, cs, "bash", map[string]any{"command": "sleep 60", "background": true})
	id := jobID(t, got)
	contains(t, ok(t, cs, "job_list", nil), "running", "sleep 60")
	contains(t, ok(t, cs, "job_kill", map[string]any{"id": id}), "sent SIGTERM", "now ")
	contains(t, ok(t, cs, "wait_for", map[string]any{"job": id, "timeout": 10}), "yes")
	fails(t, cs, "job_kill", map[string]any{"id": id, "signal": "BOOM"}, "signal must be")
	fails(t, cs, "job_output", map[string]any{"id": 0}, "id is required")
	return cs
}

func jobID(t *testing.T, started string) int {
	t.Helper()
	var id int
	if _, err := fmt.Sscanf(started[strings.Index(started, "job "):], "job %d", &id); err != nil {
		t.Fatalf("no job id in %q", started)
	}
	return id
}

func TestWaitFor(t *testing.T) {
	cs := connect(t, Config{})
	fails(t, cs, "wait_for", map[string]any{}, "exactly one")
	fails(t, cs, "wait_for", map[string]any{"port": "80", "url": "http://x"}, "exactly one")

	// Port: open now; closed after the listener goes; timeout while closed.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	contains(t, ok(t, cs, "wait_for", map[string]any{"port": addr}), "port "+addr+" open: yes")
	ln.Close()
	contains(t, ok(t, cs, "wait_for", map[string]any{"port": addr, "closed": true}), "closed: yes")
	fails(t, cs, "wait_for", map[string]any{"port": addr, "timeout": 1}, "timed out after 1s")

	// URL: 503 twice, then 200 with the expected body.
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) < 3 {
			http.Error(w, "starting", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, "status: ready")
	}))
	defer srv.Close()
	got := ok(t, cs, "wait_for", map[string]any{"url": srv.URL, "contains": "ready", "timeout": 10})
	contains(t, got, "yes", "(3 checks)", "200 OK")
	fails(t, cs, "wait_for", map[string]any{"url": srv.URL, "status": 404, "timeout": 1}, "last seen: status 200 OK")

	// File: a line that appears after the wait starts.
	path := filepath.Join(t.TempDir(), "app.log")
	os.WriteFile(path, []byte("old: server started\n"), 0o644)
	fails(t, cs, "wait_for", map[string]any{"file": path, "pattern": "started", "timeout": 1}, "timed out")
	contains(t, ok(t, cs, "wait_for", map[string]any{"file": path, "pattern": "started", "existing": true}), "matched: old: server started")
	go func() {
		time.Sleep(700 * time.Millisecond)
		f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		f.WriteString("new: server started on :8080\n")
		f.Close()
	}()
	contains(t, ok(t, cs, "wait_for", map[string]any{"file": path, "pattern": `started on :\d+`, "timeout": 10}), "matched: new: server started on :8080")
	missing := filepath.Join(t.TempDir(), "later")
	go func() { time.Sleep(500 * time.Millisecond); os.WriteFile(missing, []byte("x"), 0o644) }()
	contains(t, ok(t, cs, "wait_for", map[string]any{"file": missing, "timeout": 10}), "exists")
	fails(t, cs, "wait_for", map[string]any{"journal": "ssh"}, "needs pattern")
}

func TestAuditRecording(t *testing.T) {
	a := &memAudit{}
	cs := connect(t, Config{Audit: a, Transport: "stdio", Remote: "192.0.2.7:51000"})
	dir := t.TempDir()
	ok(t, cs, "list_directory", map[string]any{"path": dir})
	fails(t, cs, "read_file", map[string]any{"path": filepath.Join(dir, "missing")}, "")

	recs := a.all()
	if len(recs) != 2 {
		t.Fatalf("%d records, want 2", len(recs))
	}
	r0, r1 := recs[0], recs[1]
	if r0.Tool != "list_directory" || !r0.OK || !strings.Contains(r0.Args, `"path"`) || !strings.Contains(r0.Output, "0 entries") {
		t.Errorf("first record = %+v", r0)
	}
	if r1.Tool != "read_file" || r1.OK || r1.Error == "" {
		t.Errorf("second record = %+v", r1)
	}
	if r0.Transport != "stdio" || r0.Remote != "192.0.2.7:51000" || r0.Client != "client test" || r0.Host == "" {
		t.Errorf("record context = %+v", r0)
	}

	got := ok(t, cs, "audit_log", nil)
	contains(t, got, "list_directory", "read_file", "FAILED", "client test", "[2 calls")
	contains(t, ok(t, cs, "audit_log", map[string]any{"failed": true}), "read_file", "[1 calls")
	contains(t, ok(t, cs, "audit_log", map[string]any{"id": 1}), "tool:      list_directory", "output:", "0 entries")
	fails(t, cs, "audit_log", map[string]any{"id": 99}, "no audit record 99")
	fails(t, cs, "audit_log", map[string]any{"since": "soon"}, "bad duration")
}
