package audit

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/seanmmitchell/gomcp/internal/tools"
)

func TestSQLite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "audit.db")
	st := open(t, Options{Driver: "sqlite", DSN: path, MaxOutput: 10, MaxArgs: -1})
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("database file mode = %v (%v), want 0600", fi.Mode().Perm(), err)
		}
	}
	exercise(t, st)
	st.Close()

	// Reopening applies no migration twice and keeps the data.
	st = open(t, Options{Driver: "sqlite", DSN: path})
	recs, err := st.Query(context.Background(), tools.AuditQuery{})
	if err != nil || len(recs) != 2 { // exercise pruned one of three
		t.Fatalf("after reopening: %d records (%v), want 2", len(recs), err)
	}
}

// TestPostgres runs against GOMCP_TEST_POSTGRES_DSN, an empty database.
func TestPostgres(t *testing.T) {
	dsn := os.Getenv("GOMCP_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set GOMCP_TEST_POSTGRES_DSN to test PostgreSQL")
	}
	st := open(t, Options{Driver: "postgres", DSN: dsn, MaxOutput: 10, MaxArgs: -1})
	st.db.Exec("DELETE FROM tool_calls")
	exercise(t, st)
	exerciseBinary(t, st)
	st.Close()
	st = open(t, Options{Driver: "postgres", DSN: dsn}) // migrations are idempotent
	st.db.Exec("DELETE FROM tool_calls")
}

func TestSQLiteBinary(t *testing.T) {
	st := open(t, Options{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "audit.db"), MaxOutput: -1, MaxArgs: -1})
	exerciseBinary(t, st)
}

// exerciseBinary records a call whose output and error hold NUL bytes and
// invalid UTF-8, which PostgreSQL refuses in TEXT: the call must still be
// recorded, with those bytes made visible (NUL as U+2400, invalid
// bytes as U+FFFD).
func exerciseBinary(t *testing.T, st *Store) {
	t.Helper()
	ctx := context.Background()
	c := tools.CallRecord{Started: time.Now().UTC(), Host: "kali", Tool: "bash", Args: `{"command":"printf 'a\0b\377c'"}`,
		Output: "a\x00b\xffc", Error: "bad\x00", Client: "x\xfe"}
	if err := st.Record(ctx, c); err != nil {
		t.Fatalf("recording binary output: %v", err)
	}
	recs, err := st.Query(ctx, tools.AuditQuery{Contains: "printf"})
	if err != nil || len(recs) != 1 {
		t.Fatalf("query: %d records (%v)", len(recs), err)
	}
	r := recs[0]
	if r.Output != "a\u2400b\uFFFDc" || r.Error != "bad\u2400" || r.Client != "x\uFFFD" {
		t.Errorf("stored output %q, error %q, client %q", r.Output, r.Error, r.Client)
	}
	// A search for the raw bytes finds the record.
	if recs, err := st.Query(ctx, tools.AuditQuery{Contains: "a\x00b"}); err != nil || len(recs) != 1 {
		t.Errorf("searching for a NUL: %d records (%v)", len(recs), err)
	}
}

// TestLimitAndText checks that a value is cut at its raw size, on a rune
// boundary, before it is made storable: escaping first could let the marker
// that replaces a byte grow a value past its limit, or cut one in half.
func TestLimitAndText(t *testing.T) {
	for _, c := range []struct {
		in   string
		max  int
		want string
	}{
		{"hello", -1, "hello"},
		{"hello", 5, "hello"},
		{"hello", 0, ""},
		{"hello", 2, "he\n… [3 more bytes not stored]"},
		{"h\u00e9llo", 2, "h\n… [5 more bytes not stored]"},   // é is 2 bytes: not split
		{"a\U0001F600b", 3, "a\n… [5 more bytes not stored]"}, // a 4-byte rune
		{"\x00\x00\x00\x00", 2, "\u2400\u2400\n… [2 more bytes not stored]"},
		{"ok\xff", 3, "ok\uFFFD"},
	} {
		if got := text(limit(c.in, c.max)); got != c.want {
			t.Errorf("text(limit(%q, %d)) = %q, want %q", c.in, c.max, got, c.want)
		}
	}
}

// Record cuts Args and Output at their raw size before it escapes them.
func TestRecordLimitsRawBytes(t *testing.T) {
	st := open(t, Options{Driver: "sqlite", DSN: filepath.Join(t.TempDir(), "audit.db"), MaxOutput: 4, MaxArgs: 4})
	ctx := context.Background()
	c := tools.CallRecord{Started: time.Now().UTC(), Host: "h", Tool: "bash", Args: "\x00\x00\x00\x00\x00\x00", Output: "abé\x00\x00"}
	if err := st.Record(ctx, c); err != nil {
		t.Fatal(err)
	}
	recs, err := st.Query(ctx, tools.AuditQuery{})
	if err != nil || len(recs) != 1 {
		t.Fatalf("query: %d records (%v)", len(recs), err)
	}
	if want := "␀␀␀␀\n… [2 more bytes not stored]"; recs[0].Args != want {
		t.Errorf("args %q, want %q", recs[0].Args, want)
	}
	if want := "abé\n… [2 more bytes not stored]"; recs[0].Output != want {
		t.Errorf("output %q, want %q", recs[0].Output, want)
	}
}

func TestOpenErrors(t *testing.T) {
	ctx := context.Background()
	for _, o := range []Options{{Driver: "mysql", DSN: "x"}, {Driver: "sqlite"}, {Driver: "postgres"}} {
		if st, err := Open(ctx, o); err == nil {
			st.Close()
			t.Errorf("Open(%+v) succeeded", o)
		}
	}
}

func open(t *testing.T, o Options) *Store {
	t.Helper()
	st, err := Open(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// exercise records three calls and checks every query filter and pruning.
func exercise(t *testing.T, st *Store) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	calls := []tools.CallRecord{
		{Started: now.Add(-48 * time.Hour), Duration: time.Second, Host: "old-host", Tool: "bash", Args: `{"command":"apt update"}`, OK: true, Output: "done"},
		{Started: now.Add(-time.Hour), Duration: 1500 * time.Millisecond, Host: "kali", Tool: "read_file", Args: `{"path":"/etc/shadow"}`, Error: "permission denied", Client: "claude-code 2.1", Transport: "stdio", Remote: "192.0.2.7:51000"},
		{Started: now, Duration: 20 * time.Millisecond, Host: "kali", Tool: "bash", Args: `{"command":"echo 100%_DONE"}`, OK: true, Output: "a long output that is cut", Session: "s1", Transport: "http"},
	}
	for _, c := range calls {
		if err := st.Record(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	q := func(q tools.AuditQuery) []tools.CallRecord {
		t.Helper()
		recs, err := st.Query(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		return recs
	}
	all := q(tools.AuditQuery{})
	if len(all) != 3 || all[0].Tool != "bash" || all[0].Host != "kali" || all[2].Host != "old-host" {
		t.Fatalf("all, newest first = %+v", all)
	}
	newest := all[0]
	if !newest.Started.Equal(now) || newest.Duration != 20*time.Millisecond || newest.Session != "s1" || newest.Transport != "http" {
		t.Errorf("round trip lost fields: %+v", newest)
	}
	if !strings.HasPrefix(newest.Output, "a long out") || !strings.Contains(newest.Output, "more bytes not stored") {
		t.Errorf("output not limited: %q", newest.Output)
	}
	failed := q(tools.AuditQuery{Failed: true})
	if len(failed) != 1 || failed[0].Error != "permission denied" || failed[0].Client != "claude-code 2.1" || failed[0].Remote != "192.0.2.7:51000" {
		t.Errorf("failed = %+v", failed)
	}
	if got := q(tools.AuditQuery{Tool: "bash"}); len(got) != 2 {
		t.Errorf("tool filter: %d", len(got))
	}
	if got := q(tools.AuditQuery{Host: "kali", Since: now.Add(-2 * time.Hour)}); len(got) != 2 {
		t.Errorf("host and since: %d", len(got))
	}
	if got := q(tools.AuditQuery{Contains: "SHADOW"}); len(got) != 1 || got[0].Tool != "read_file" {
		t.Errorf("case-insensitive contains: %+v", got)
	}
	// % and _ are literal in contains.
	if got := q(tools.AuditQuery{Contains: "100%_d"}); len(got) != 1 {
		t.Errorf("contains with LIKE wildcards: %d", len(got))
	}
	if got := q(tools.AuditQuery{Contains: "0%_"}); len(got) != 1 {
		t.Errorf("contains 0%%_: %d", len(got))
	}
	if got := q(tools.AuditQuery{ID: failed[0].ID}); len(got) != 1 || got[0].Tool != "read_file" {
		t.Errorf("by id: %+v", got)
	}
	if got := q(tools.AuditQuery{Limit: 1}); len(got) != 1 || got[0].ID != newest.ID {
		t.Errorf("limit: %+v", got)
	}
	n, err := st.Prune(ctx, 24*time.Hour)
	if err != nil || n != 1 {
		t.Fatalf("prune deleted %d (%v), want 1", n, err)
	}
}
