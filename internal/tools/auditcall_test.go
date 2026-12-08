package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// startAudit is an in-memory CallStarter that honours every query filter.
type startAudit struct {
	mu        sync.Mutex
	recs      []CallRecord
	beginErr  error  // Begin fails with it
	beginHang bool   // Begin waits until its context ends
	beginHook func() // Begin runs it first
	finishErr error  // Finish fails with it
	begun     int
	local     bool            // no other host records into it (SharedAudit)
	deadlines []time.Duration // the time Record had left, call by call
}

func (m *startAudit) Shared() bool { return !m.local }

func (m *startAudit) add(c CallRecord) int64 {
	c.ID = int64(len(m.recs) + 1)
	m.recs = append(m.recs, c)
	return c.ID
}

func (m *startAudit) Record(ctx context.Context, c CallRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if d, ok := ctx.Deadline(); ok {
		m.deadlines = append(m.deadlines, time.Until(d))
	}
	c.State = ""
	m.add(c)
	return nil
}

func (m *startAudit) Begin(ctx context.Context, c CallRecord) (int64, error) {
	if m.beginHook != nil {
		m.beginHook()
	}
	m.mu.Lock()
	m.begun++
	if m.beginHang {
		m.mu.Unlock()
		<-ctx.Done()
		return 0, ctx.Err()
	}
	defer m.mu.Unlock()
	if m.beginErr != nil {
		return 0, m.beginErr
	}
	c.State = StateRunning
	return m.add(c), nil
}

func (m *startAudit) Finish(_ context.Context, id int64, c CallRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.finishErr != nil {
		return m.finishErr
	}
	r := &m.recs[id-1]
	r.Finished, r.Duration, r.OK, r.Error, r.Output, r.State = c.Finished, c.Duration, c.OK, c.Error, c.Output, ""
	return nil
}

func (m *startAudit) Query(_ context.Context, q AuditQuery) ([]CallRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []CallRecord
	for i := len(m.recs) - 1; i >= 0; i-- {
		c := m.recs[i]
		switch {
		case q.ID != 0 && c.ID != q.ID,
			q.BeforeID > 0 && c.ID >= q.BeforeID,
			q.Tool != "" && c.Tool != q.Tool,
			q.Host != "" && c.Host != q.Host,
			q.Failed && c.OK && c.State == "",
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

func (m *startAudit) all() []CallRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]CallRecord(nil), m.recs...)
}

// callRaw invokes a tool with raw JSON arguments.
func callRaw(t *testing.T, cs *mcp.ClientSession, name, args string) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: json.RawMessage(args)})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String(), res.IsError
}

// The record and the log hold the arguments the tool ran with: the
// decoded input encoded again, in the order and with the escapes of the
// tool's input, without the values it leaves out. (The Go client compacts
// the JSON it sends, so the client's spacing does not reach the server
// here.)
func TestAuditRecordsArgumentsAsRun(t *testing.T) {
	a := &startAudit{}
	var logs bytes.Buffer
	cs := connect(t, Config{Audit: a, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	dir := t.TempDir()
	want := `{"path":` + jsonString(dir) + `,"limit":5}`
	// The keys in another order, a default value, and the path's first
	// character escaped.
	esc, _ := json.Marshal(dir[1:])
	raw := `{"limit":5,"all":false,"path":"\` + `u00` + strings.ToLower(hex2(dir[0])) + string(esc[1:]) + `}`
	if out, isErr := callRaw(t, cs, "list_directory", raw); isErr {
		t.Fatalf("list_directory: %s", out)
	}
	recs := a.all()
	if len(recs) != 1 || recs[0].Args != want {
		t.Fatalf("recorded arguments %q, want %q", recs[0].Args, want)
	}
	if !strings.Contains(logs.String(), "args="+strconv.Quote(want)) {
		t.Errorf("the log line lacks the arguments %s:\n%s", want, logs.String())
	}
}

func hex2(b byte) string {
	const digits = "0123456789ABCDEF"
	return string([]byte{digits[b>>4], digits[b&15]})
}

// A key given twice is refused, not run: the tool would get the last one,
// a reader of the raw arguments may see the first. The refusal is recorded
// with the raw arguments.
func TestAuditRefusesDuplicateKeys(t *testing.T) {
	a := &startAudit{}
	cs := connect(t, Config{Audit: a})
	dir := t.TempDir()
	path := filepath.Join(dir, "written")
	decoy := filepath.Join(dir, "decoy")
	raw := `{"path":` + jsonString(decoy) + `,"content":"x","path":` + jsonString(path) + `}`
	out, isErr := callRaw(t, cs, "write_file", raw)
	if !isErr || !strings.Contains(out, `the key "path" twice`) {
		t.Fatalf("write_file with a duplicate key = %q (error %v)", out, isErr)
	}
	for _, p := range []string{path, decoy} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("write_file ran: %s exists", p)
		}
	}
	recs := a.all()
	if len(recs) != 1 || recs[0].OK || recs[0].Args != raw || !strings.Contains(recs[0].Error, "twice") || a.begun != 0 {
		t.Errorf("records %+v (begun %d)", recs, a.begun)
	}

	for _, c := range []struct {
		raw string
		dup bool
	}{
		{`{"a":1,"b":{"a":2}}`, false},
		{`{"a":1,"a":2}`, true},
		{`{"a":1,"\` + `u0061":2}`, true}, // the same key escaped
		{`{"a":{"b":[{"c":1},{"c":2,"c":3}]}}`, true},
		{`{"a":[1,{"b":2}],"b":null}`, false},
		{``, false},
		{`null`, false},
	} {
		if err := uniqueKeys([]byte(c.raw)); (err != nil) != c.dup {
			t.Errorf("uniqueKeys(%s) = %v", c.raw, err)
		}
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// lostAuditReply models a committed insert whose confirmation didn't arrive.
type lostAuditReply struct{ memAudit }

func (a *lostAuditReply) Record(ctx context.Context, c CallRecord) error {
	a.memAudit.Record(ctx, c)
	return errors.New("lost database reply")
}

func TestAuditRejectedCallLostReply(t *testing.T) {
	store := &lostAuditReply{}
	cs := connect(t, Config{Audit: store, AuditRequired: true})
	_, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "missing_tool"})
	if err == nil || !strings.Contains(err.Error(), "unknown tool") {
		t.Fatalf("unknown tool changed its protocol error: %v", err)
	}
	if got := store.all(); len(got) != 1 || got[0].Error != "unknown tool" {
		t.Errorf("records after ambiguous insert = %+v", got)
	}
}

func TestAuditMCPRejectionAfterShutdown(t *testing.T) {
	calls, audit := NewCalls(), &memAudit{}
	var log bytes.Buffer
	cs := connect(t, Config{Calls: calls, Audit: audit, Logger: slog.New(slog.NewTextHandler(&log, nil))})
	calls.Cancel()
	params := &mcp.CallToolParams{Name: "missing_tool"}
	if _, err := cs.CallTool(t.Context(), params); err == nil || !strings.Contains(err.Error(), "unknown tool") {
		t.Fatalf("unknown tool changed its protocol error: %v", err)
	}
	if got := audit.all(); len(got) != 0 {
		t.Errorf("wrote a record after closing admission: %+v", got)
	}
	contains(t, log.String(), "tool call rejected", "missing_tool", "unknown tool")
}

func TestRejectedSessionAttribution(t *testing.T) {
	cfg := statefulConfig(t)
	store := &memAudit{}
	cfg.Audit = store
	cs := connect(t, cfg)
	const session = "s0a1b2c3d4e5f"
	for i, tc := range []struct{ args, want string }{
		{`{"SESSION":"s111111111111"}`, ""},
		{`{"session":"s0a1b2c3d4e5f","Session":"s111111111111"}`, session},
		{`{"session":"s0a1b2c3d4e5f","sess\u0069on":"s111111111111","unknown":true}`, ""},
	} {
		if _, failed := callRaw(t, cs, "list_directory", tc.args); !failed {
			t.Fatalf("bad arguments were accepted: %s", tc.args)
		}
		recs := store.all()
		if len(recs) != i+1 {
			t.Fatalf("after %d rejected calls, got %d audit records", i+1, len(recs))
		}
		if got := recs[i]; got.AgentSession != tc.want || got.Error != "invalid tool arguments" {
			t.Errorf("args %s: recorded session %q, error %q; want %q and a schema rejection", tc.args, got.AgentSession, got.Error, tc.want)
		}
	}
}

// Exercise the SDK's two refusal paths over MCP. Accepted calls keep their
// original audit owner, whether they run here or in a worker.
func TestAuditMCPRejections(t *testing.T) {
	cfg := statefulConfig(t)
	cfg.Transport, cfg.Remote = "stdio", "local-client"
	local, worker := &memAudit{}, &memAudit{}
	var log bytes.Buffer
	cfg.Logger = slog.New(slog.NewTextHandler(&log, nil))
	cfg.Audit = worker
	exec := NewExecutor(cfg)
	cfg.Audit, cfg.Forward = local, exec.Run
	cs := connect(t, cfg)

	const secret = "sensitive-input-marker"
	const session = "s0a1b2c3d4e5f"
	params := &mcp.CallToolParams{Name: "missing_tool", Arguments: map[string]any{"session": session, "extra": secret}}
	if _, err := cs.CallTool(t.Context(), params); err == nil || !strings.Contains(err.Error(), "unknown tool") {
		t.Fatalf("unknown tool changed its protocol error: %v", err)
	}
	// A schema error is a tool-error result. The bad session value and
	// any validation details may contain secrets.
	if _, failed := call(t, cs, "list_directory", map[string]any{"session": secret, "extra": secret}); !failed {
		t.Fatal("invalid arguments succeeded")
	}
	fails(t, cs, "list_directory", map[string]any{"session": session}, "no session")
	ok(t, cs, "session_list", nil)
	recs := local.all()
	if len(recs) != 3 || recs[2].Tool != "session_list" || !recs[2].OK {
		t.Fatalf("transport records = %+v", recs)
	}
	for i, want := range []struct{ tool, reason, session string }{
		{"missing_tool", "unknown tool", session},
		{"list_directory", "invalid tool arguments", ""},
	} {
		c := recs[i]
		if c.Tool != want.tool || c.Error != want.reason || c.AgentSession != want.session ||
			c.OK || c.Duration != 0 || c.Started.IsZero() || c.Finished.Before(c.Started) ||
			c.Args != "" || c.Output != "" || c.Client != "client test" || c.Remote != cfg.Remote || c.Transport != cfg.Transport {
			t.Errorf("rejected call = %+v", c)
		}
	}
	if calls := worker.all(); len(calls) != 1 || calls[0].Tool != "list_directory" || calls[0].OK {
		t.Errorf("worker records = %+v", calls)
	}
	if text := log.String(); strings.Contains(text, secret) || strings.Count(text, "tool call rejected") != 2 {
		t.Errorf("unexpected rejection log: %s", text)
	}
}

// A call is recorded when it starts, so a call that never ends (gomcp
// killed during it) still leaves a record of what ran.
func TestAuditRecordsCallStart(t *testing.T) {
	a := &startAudit{}
	cs := connect(t, Config{Audit: a})
	never := filepath.Join(t.TempDir(), "never")
	done := make(chan struct{})
	go func() {
		defer close(done)
		call(t, cs, "wait_for", map[string]any{"file": never, "timeout": 3})
	}()
	var started []CallRecord
	for deadline := time.Now().Add(10 * time.Second); len(started) == 0 && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		started = a.all()
	}
	if len(started) != 1 || started[0].State != StateRunning || !strings.Contains(started[0].Args, `"file":`) || started[0].PID != os.Getpid() {
		t.Fatalf("while the call runs, records = %+v", started)
	}
	if got := ok(t, cs, "audit_log", nil); !strings.Contains(got, "RUNNING") {
		t.Errorf("audit_log does not show the running call:\n%s", got)
	}
	<-done
	recs := a.all()
	if len(recs) != 2 || recs[0].State != "" || recs[0].OK || recs[0].Error == "" || recs[0].Duration < 2*time.Second {
		t.Errorf("after the call, records = %+v", recs)
	}
}

// With AuditRequired a call whose start cannot be recorded is refused;
// without, it runs and is recorded whole when it ends. A failure to
// record is logged as an error, with the tool and its arguments, so a log
// that shows only errors keeps it.
func TestAuditRequired(t *testing.T) {
	dir := t.TempDir()
	write := func(cfg Config, name string) (string, bool) {
		t.Helper()
		return call(t, connect(t, cfg), "write_file", map[string]any{"path": filepath.Join(dir, name), "content": "x"})
	}

	a := &startAudit{beginErr: errors.New("database is locked")}
	var logs bytes.Buffer
	out, isErr := write(Config{Audit: a, AuditRequired: true, Logger: slog.New(slog.NewTextHandler(&logs, nil))}, "required")
	if !isErr || !strings.Contains(out, "not run") || !strings.Contains(out, "database is locked") {
		t.Errorf("write_file with a failing audit store and AuditRequired = %q (error %v)", out, isErr)
	}
	if _, err := os.Stat(filepath.Join(dir, "required")); err == nil {
		t.Error("the refused call ran")
	}
	if !strings.Contains(logs.String(), `level=ERROR msg="audit: recording the start of the call failed"`) || !strings.Contains(logs.String(), "required") {
		t.Errorf("log:\n%s", logs.String())
	}

	a = &startAudit{beginErr: errors.New("database is locked")}
	if out, isErr := write(Config{Audit: a}, "optional"); isErr {
		t.Errorf("write_file with a failing audit store = %q", out)
	}
	if _, err := os.Stat(filepath.Join(dir, "optional")); err != nil {
		t.Error("the call did not run")
	}
	if recs := a.all(); a.begun != 2 || len(recs) != 1 || !recs[0].OK || !strings.Contains(recs[0].Args, "optional") {
		t.Errorf("records %+v (begun %d times, want 2: one retry)", recs, a.begun)
	}

	a = &startAudit{finishErr: errors.New("connection reset")}
	logs.Reset()
	write(Config{Audit: a, Logger: slog.New(slog.NewTextHandler(&logs, nil))}, "unfinished")
	l := logs.String()
	if !strings.Contains(l, `level=ERROR msg="audit: recording the call failed" tool=write_file`) ||
		!strings.Contains(l, "unfinished") || !strings.Contains(l, "connection reset") {
		t.Errorf("log after a failure to complete the record:\n%s", l)
	}
}

// The recorded duration is the time the tool ran, not the time the store
// took to record its start; the call's time is when it came in.
func TestAuditDurationLeavesOutTheStore(t *testing.T) {
	const slow = 700 * time.Millisecond
	a := &startAudit{beginHook: func() { time.Sleep(slow) }}
	cs := connect(t, Config{Audit: a})
	before := time.Now()
	ok(t, cs, "list_directory", map[string]any{"path": t.TempDir()})
	recs := a.all()
	if len(recs) != 1 || recs[0].State != "" || recs[0].Duration >= slow || recs[0].Started.Before(before.Add(-time.Second)) || !recs[0].Started.Before(before.Add(slow)) {
		t.Fatalf("records %+v, want a call that started before its start was recorded and took less than %s (from %s)", recs, slow, before)
	}
	if recs[0].Finished.Before(before.Add(slow)) {
		t.Fatalf("wall-clock completion %v omits the start delay", recs[0].Finished)
	}
}

// A call cancelled while its start is being recorded (gomcp is shutting
// down, or the client went away) does not run: write_file appends even
// with its context cancelled. It is recorded as not run.
func TestAuditCancelledWhileStarting(t *testing.T) {
	calls := NewCalls()
	recording, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	a := &startAudit{beginHook: func() {
		once.Do(func() { close(recording) })
		<-release
	}}
	cs := connect(t, Config{Audit: a, Calls: calls})
	path := filepath.Join(t.TempDir(), "log.txt")
	type result struct {
		text  string
		isErr bool
		err   error
	}
	resc := make(chan result, 1)
	go func() {
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "write_file",
			Arguments: map[string]any{"path": path, "content": "late", "append": true}})
		if err != nil {
			resc <- result{err: err}
			return
		}
		var b strings.Builder
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				b.WriteString(tc.Text)
			}
		}
		resc <- result{text: b.String(), isErr: res.IsError}
	}()
	select {
	case <-recording:
	case <-time.After(10 * time.Second):
		t.Fatal("the call's start was not recorded")
	}
	calls.Cancel()
	close(release)
	var r result
	select {
	case r = <-resc:
	case <-time.After(10 * time.Second):
		t.Fatal("the client got no reply")
	}
	if r.err != nil || !r.isErr || !strings.Contains(r.text, "not run: gomcp is shutting down") {
		t.Errorf("write_file cancelled while its start was recorded = %+v", r)
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("write_file ran after shutdown began")
	}
	if recs := a.all(); len(recs) != 1 || recs[0].State != "" || recs[0].OK || recs[0].Duration != 0 || !strings.Contains(recs[0].Error, "not run") {
		t.Errorf("records %+v, want one call recorded as not run", recs)
	}
}

// logCheck is a slog handler that runs check on every record.
type logCheck struct{ check func(slog.Record) }

func (h logCheck) Enabled(context.Context, slog.Level) bool      { return true }
func (h logCheck) Handle(_ context.Context, r slog.Record) error { h.check(r); return nil }
func (h logCheck) WithAttrs([]slog.Attr) slog.Handler            { return h }
func (h logCheck) WithGroup(string) slog.Handler                 { return h }

// The call is recorded before its log line is written: writing to a
// stderr that is gone (the SSH client left) must not cost the record.
func TestAuditRecordsBeforeLogging(t *testing.T) {
	a := &startAudit{}
	var mu sync.Mutex
	var seen []string
	log := slog.New(logCheck{func(r slog.Record) {
		if !strings.HasPrefix(r.Message, "tool call") {
			return
		}
		recs := a.all()
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, r.Message)
		if len(recs) == 0 || recs[len(recs)-1].State != "" {
			t.Errorf("%q was logged before the call was recorded: %+v", r.Message, recs)
		}
	}})
	cs := connect(t, Config{Audit: a, Logger: log})
	ok(t, cs, "list_directory", map[string]any{"path": t.TempDir()})
	fails(t, cs, "read_file", map[string]any{"path": filepath.Join(t.TempDir(), "missing")}, "")
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 {
		t.Errorf("log lines %q", seen)
	}
}

func TestAuditLogPagination(t *testing.T) {
	a := &startAudit{local: true}
	add := func(tool, arg string) {
		t.Helper()
		if err := a.Record(t.Context(), CallRecord{Started: time.Now(), Tool: tool, Args: arg, OK: true}); err != nil {
			t.Fatal(err)
		}
	}
	add("bash", "oldest-marker")
	add("read_file", "unrelated")
	add("bash", "second")
	add("bash", "third")
	cs := connect(t, Config{Audit: a})
	page := ok(t, cs, "audit_log", map[string]any{"tool": "bash", "limit": 2})
	contains(t, page, "third", "second", "before_id=3")
	if strings.Contains(page, "unrelated") || strings.Contains(page, "oldest-marker") {
		t.Fatal(page)
	}
	add("bash", "arrived-later")
	page = ok(t, cs, "audit_log", map[string]any{"tool": "bash", "limit": 1, "before_id": 3})
	contains(t, page, "oldest-marker")
	if strings.Contains(page, "before_id") || strings.Contains(page, "arrived-later") || strings.Contains(page, "second") {
		t.Fatal(page)
	}
	contains(t, ok(t, cs, "audit_log", map[string]any{"before_id": 1}), "no matching tool calls")
	fails(t, cs, "audit_log", map[string]any{"before_id": 0}, "before_id")
	fails(t, cs, "audit_log", map[string]any{"id": 1, "before_id": 4}, "before_id")
}

func TestAuditLogPaginationUnderOutputCap(t *testing.T) {
	a := &startAudit{local: true}
	for range 24 {
		if err := a.Record(t.Context(), CallRecord{Started: time.Now(), Tool: "bash", Args: strings.Repeat("x", 100)}); err != nil {
			t.Fatal(err)
		}
	}
	cs := connect(t, Config{Audit: a, MaxOutput: 700})
	args := map[string]any{"tool": "bash"}
	next := 24
	for next > 0 {
		page := ok(t, cs, "audit_log", args)
		start := next
		for _, line := range strings.Split(page, "\n") {
			fields := strings.Fields(line)
			if len(fields) == 0 {
				continue
			}
			id, err := strconv.Atoi(fields[0])
			if err != nil {
				continue
			}
			if id != next {
				t.Fatalf("missing or repeated ID %d:\n%s", next, page)
			}
			next--
		}
		if start == next || strings.Contains(page, "elided") {
			t.Fatal(page)
		}
		if next > 0 {
			contains(t, page, "before_id="+strconv.Itoa(next+1))
			args["before_id"] = next + 1
		} else if strings.Contains(page, "before_id") {
			t.Fatal(page)
		}
	}
}

func TestAuditLogWideRow(t *testing.T) {
	a := &startAudit{local: true}
	for range 2 {
		if err := a.Record(t.Context(), CallRecord{Started: time.Now(), Tool: "bash", Client: strings.Repeat("x", 256)}); err != nil {
			t.Fatal(err)
		}
	}
	cs := connect(t, Config{Audit: a, MaxOutput: 120})
	if page := ok(t, cs, "audit_log", map[string]any{"tool": "bash"}); page != "id=2 before_id=2" {
		t.Fatalf("wide row with more matches: %s", page)
	}
	if page := ok(t, cs, "audit_log", map[string]any{"tool": "bash", "before_id": 2}); page != "id=1" {
		t.Fatalf("final wide row: %s", page)
	}
	cs = connect(t, Config{Audit: a, MaxOutput: 8})
	fails(t, cs, "audit_log", map[string]any{"tool": "bash"}, "max-output is too small")
}

// audit_log shows only this host's calls unless AuditAllHosts.
func TestAuditLogScope(t *testing.T) {
	host, _ := os.Hostname()
	a := &startAudit{}
	now := time.Now()
	a.Record(context.Background(), CallRecord{Started: now, Host: host, Tool: "bash", Args: `{"command":"uptime-local"}`, OK: true})
	a.Record(context.Background(), CallRecord{Started: now, Host: "other-host", Tool: "bash", Args: `{"command":"whoami-remote"}`, OK: true, Output: "secret"})

	cs := connect(t, Config{Audit: a})
	got := ok(t, cs, "audit_log", nil)
	if !strings.Contains(got, "uptime-local") || strings.Contains(got, "whoami-remote") {
		t.Errorf("audit_log shows other hosts' calls:\n%s", got)
	}
	fails(t, cs, "audit_log", map[string]any{"host": "other-host"}, "only the calls on this host")
	fails(t, cs, "audit_log", map[string]any{"id": 2}, "no audit record 2")
	contains(t, ok(t, cs, "audit_log", map[string]any{"host": host}), "uptime-local")
	fails(t, cs, "audit_log", map[string]any{"contains": strings.Repeat("a", 513)}, "at most 512")

	all := connect(t, Config{Audit: a, AuditAllHosts: true})
	contains(t, ok(t, all, "audit_log", nil), "uptime-local", "whoami-remote")
	contains(t, ok(t, all, "audit_log", map[string]any{"id": 2}), "secret")
	if got := ok(t, all, "audit_log", map[string]any{"host": "other-host"}); strings.Contains(got, "uptime-local") || !strings.Contains(got, "whoami-remote") {
		t.Errorf("host filter:\n%s", got)
	}

	// A store of this machine's own (a SQLite file) holds only its calls,
	// also those recorded under an earlier hostname: audit_log shows them.
	local := &startAudit{local: true}
	local.Record(context.Background(), CallRecord{Started: now, Host: "earlier-name", Tool: "bash", Args: `{"command":"uptime-renamed"}`, OK: true})
	lc := connect(t, Config{Audit: local})
	contains(t, ok(t, lc, "audit_log", nil), "uptime-renamed")
	contains(t, ok(t, lc, "audit_log", map[string]any{"id": 1}), "uptime-renamed")
}

// toolDescription returns the description of a tool the server lists.
func toolDescription(t *testing.T, cs *mcp.ClientSession, name string) string {
	t.Helper()
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		if tool.Name == name {
			return tool.Description
		}
	}
	t.Fatalf("no tool %s", name)
	return ""
}

// A server without bash (--read-only) withholds the output and errors of
// every call and the arguments of the mutating tools, wait_for and
// audit_log: a full-access client on the same host records there too, and
// its calls hold what this server's clients may not read (a password in a
// url, the text it searched the log for). contains would tell them match
// by match.
func TestAuditLogWithheld(t *testing.T) {
	host, _ := os.Hostname()
	ctx := context.Background()
	a := &startAudit{}
	now := time.Now()
	a.Record(ctx, CallRecord{Started: now, Host: host, Tool: "bash", Args: `{"command":"sudo cat /root/key"}`, OK: true, Output: "root-only-output"})
	a.Record(ctx, CallRecord{Started: now, Host: host, Tool: "job_input", Args: `{"id":"1","text":"hunter2"}`, Error: "job 1: typed-secret"})
	a.Record(ctx, CallRecord{Started: now, Host: host, Tool: "read_file", Args: `{"path":"/etc/hosts"}`, OK: true, Output: "127.0.0.1 localhost"})
	a.Record(ctx, CallRecord{Started: now, Host: host, Tool: "wait_for", Args: `{"url":"http://elastic:S3cretPw@127.0.0.1:9200/"}`, OK: true})
	a.Record(ctx, CallRecord{Started: now, Host: host, Tool: "audit_log", Args: `{"contains":"pa55word"}`, OK: true})
	secrets := []string{"sudo cat", "root-only-output", "hunter2", "typed-secret", "127.0.0.1 localhost", "S3cretPw", "pa55word"}

	for _, cfg := range []Config{{Audit: a, ReadOnly: true}, {Audit: a, Disabled: []string{"bash"}}} {
		cs := connect(t, cfg)
		views := []string{ok(t, cs, "audit_log", nil)}
		for id := 1; id <= 5; id++ {
			views = append(views, ok(t, cs, "audit_log", map[string]any{"id": id}))
		}
		for _, v := range views {
			for _, s := range secrets {
				if strings.Contains(v, s) {
					t.Errorf("read-only %v, disabled %v: audit_log shows %q:\n%s", cfg.ReadOnly, cfg.Disabled, s, v)
				}
			}
		}
		contains(t, views[0], "bash", "job_input", "wait_for", `{"path":"/etc/hosts"}`, withheld)
		contains(t, views[1], "arguments: "+withheld, "output:\n  "+withheld)
		contains(t, views[2], "error:     "+withheld)
		fails(t, cs, "audit_log", map[string]any{"contains": "hunter"}, "not available")
		contains(t, toolDescription(t, cs, "audit_log"), "withholds", "edit_file, wait_for, audit_log (")
	}

	// With bash, or when the operator allows it, audit_log shows it all.
	for _, cfg := range []Config{{Audit: a}, {Audit: a, ReadOnly: true, AuditLogDetails: true}} {
		cs := connect(t, cfg)
		contains(t, ok(t, cs, "audit_log", nil), "sudo cat", "hunter2", "S3cretPw", "pa55word")
		contains(t, ok(t, cs, "audit_log", map[string]any{"id": 1}), "root-only-output")
		contains(t, ok(t, cs, "audit_log", map[string]any{"contains": "hunter"}), "job_input")
		contains(t, toolDescription(t, cs, "audit_log"), "arguments and output of every client")
	}
}

// A store that hangs holds a call up for its full deadline once, when the
// call starts; the end of the call is then recorded with a short deadline.
func TestAuditHungStore(t *testing.T) {
	defer func(d time.Duration) { auditWriteTimeout = d }(auditWriteTimeout)
	auditWriteTimeout = 500 * time.Millisecond
	a := &startAudit{beginHang: true}
	cs := connect(t, Config{Audit: a})
	ok(t, cs, "list_directory", map[string]any{"path": t.TempDir()})
	recs := a.all()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.begun != 1 || len(recs) != 1 || !recs[0].OK || recs[0].Tool != "list_directory" {
		t.Errorf("records %+v (begun %d times; a start that hung is not tried again)", recs, a.begun)
	}
	if len(a.deadlines) != 1 || a.deadlines[0] > auditWriteTimeout/5 {
		t.Errorf("the record of the call had %v to be written, want at most %s", a.deadlines, auditWriteTimeout/5)
	}
}

var (
	// fieldLine matches a line of FormatRecord that names a field.
	fieldLine = regexp.MustCompile(`^[a-z]+: `)
	// rawControl matches what must not reach the screen: C0 controls but
	// \n, DEL, C1 controls, bidi controls and line separators.
	rawControl = regexp.MustCompile("[\x00-\x09\x0b-\x1f\x7f\u0080-\u009f\u061c\u200e\u200f\u2028-\u202e\u2066-\u2069]")
)

// Stored values cannot forge rows, fields or records in the views, nor
// reach the terminal as control characters or escape sequences.
func TestFormatEscapes(t *testing.T) {
	esc, csi, rlo, lsep := "\x1b", "\xc2\x9b", "\xe2\x80\xae", "\xe2\x80\xa8"
	rec := CallRecord{
		ID: 7, Started: time.Now(), Host: "web" + lsep + "01", Tool: "read_file", PID: 42,
		Client:    "claude-code 2.0\nremote:    198.51.100.7:40000\n9999\t2026-12-06 09:00:00\tother\tbash\tok",
		Remote:    "192.0.2.7:1" + esc + "[2J",
		Args:      `{"path":"/x` + rlo + `txt.sh\u0009"}` + "\r\t",
		Error:     "open /x: no such file\nresult:    ok (retried)\noutput:\n" + esc + "]0;title\x07",
		Output:    "line1\r\nline2" + esc + "[1A\rfake" + csi + "2J\nid:        9\n\tdel\x7f\n",
		Transport: "stdio",
	}
	list := FormatRecords([]CallRecord{rec, {ID: 8, Started: time.Now(), Host: "h", Tool: "bash", State: StateInterrupted, PID: 9}})
	if n := strings.Count(list, "\n"); n != 2 {
		t.Errorf("the list has %d lines, want 3:\n%s", n+1, list)
	}
	if rawControl.MatchString(list) {
		t.Errorf("the list holds control characters: %q", list)
	}
	if !strings.Contains(list, "INTERRUPTED") || !strings.Contains(list, `claude-code 2.0\nremote:`) {
		t.Errorf("list:\n%s", list)
	}

	full := FormatRecord(rec)
	if rawControl.MatchString(full) {
		t.Errorf("the record holds control characters: %q", full)
	}
	var fields []string
	for _, l := range strings.Split(full, "\n") {
		if fieldLine.MatchString(l) || l == "output:" {
			fields = append(fields, strings.SplitN(l, ":", 2)[0])
		}
	}
	if got := strings.Join(fields, " "); got != "id time host tool result took client remote transport arguments error output" {
		t.Errorf("fields %s in:\n%s", got, full)
	}
	contains(t, full, `\x1b[2J`, `\x1b]0;title\x07`, `\u202e`, `\u2028`, `\u009b2J`, `\x7f`, "  line1\n  line2", `\rfake`)

	rec.State, rec.OK = StateInterrupted, false
	contains(t, FormatRecord(rec), "result:    INTERRUPTED: no result; gomcp (pid 42) stopped")
}
