package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// stateLayout is gomcp's state as a server without bash finds it when it
// shares the data directory with a full-access gomcp of the same user: job
// records and logs, the audit database in the data directory and one kept
// elsewhere (--audit-dsn). Everything in it holds LEAK; so does a file of
// the user's own next to it.
type stateLayout struct {
	base, data, jobs, db, notes string
}

func newStateLayout(t *testing.T) stateLayout {
	t.Helper()
	base := t.TempDir()
	l := stateLayout{
		base:  base,
		data:  filepath.Join(base, "state", "gomcp"),
		db:    filepath.Join(base, "db", "audit.db"),
		notes: filepath.Join(base, "notes.txt"),
	}
	l.jobs = filepath.Join(l.data, "jobs")
	for path, body := range map[string]string{
		filepath.Join(l.jobs, "1.json"):       `{"id":1,"command":"sudo cat /root/LEAK-key"}`,
		filepath.Join(l.jobs, "1.log"):        "[sudo] password for admin: LEAK-typed\n",
		filepath.Join(l.data, "audit.db"):     "SQLite format 3\x00",
		filepath.Join(l.data, "audit.db-wal"): "\x37\x7f\x06\x82\x00\x00\x00\x00 LEAK-output\n",
		l.db:                                  "SQLite format 3\x00",
		l.db + "-wal":                         "LEAK-custom\n",
		filepath.Join(base, "db", "keep.txt"): "a file of the user's own\n",
		l.notes:                               "LEAK-notes, the user's own\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return l
}

// dbFiles are the files of the audit database kept outside the data
// directory, as gomcp serve sets them (tools.Config.PrivatePaths).
func (l stateLayout) dbFiles() []string {
	return []string{l.db, l.db + "-wal", l.db + "-shm", l.db + "-journal"}
}

func lacks(t *testing.T, got string, unwanted ...string) {
	t.Helper()
	for _, u := range unwanted {
		if strings.Contains(got, u) {
			t.Fatalf("output has %q:\n%s", u, got)
		}
	}
}

// refusesState checks that cs keeps out of the job records, the job log
// and the audit database files of l reached through paths (data stands for
// the data directory there), and leaves them out of walks from base.
func refusesState(t *testing.T, cs *mcp.ClientSession, l stateLayout, data, db, base string) {
	t.Helper()
	jobs := filepath.Join(data, "jobs")
	for _, path := range []string{filepath.Join(jobs, "1.log"), filepath.Join(jobs, "1.json"), filepath.Join(data, "audit.db-wal"), db + "-wal"} {
		fails(t, cs, "read_file", map[string]any{"path": path}, "private state")
		fails(t, cs, "file_info", map[string]any{"path": path}, "private state")
		fails(t, cs, "search_text", map[string]any{"path": path, "pattern": "LEAK"}, "private state")
		// A regular expression oracle on the binary audit database.
		fails(t, cs, "wait_for", map[string]any{"file": path, "pattern": "LEAK", "existing": true, "timeout": 5}, "private state")
		fails(t, cs, "wait_for", map[string]any{"file": path, "timeout": 5}, "private state")
	}
	for _, dir := range []string{data, jobs} {
		fails(t, cs, "list_directory", map[string]any{"path": dir}, "private state")
		fails(t, cs, "find_files", map[string]any{"path": dir}, "private state")
		fails(t, cs, "search_text", map[string]any{"path": dir, "pattern": "LEAK"}, "private state")
		fails(t, cs, "file_info", map[string]any{"path": dir}, "private state")
	}
	// The log of the next job, before it starts.
	fails(t, cs, "wait_for", map[string]any{"file": filepath.Join(jobs, "2.log"), "timeout": 5}, "private state")

	// Walks from above leave it out; the user's own files are still found.
	got := ok(t, cs, "search_text", map[string]any{"path": base, "pattern": "LEAK"})
	contains(t, got, "notes.txt:1: LEAK-notes", "1 matches in 1 files")
	lacks(t, got, "jobs", "audit.db")
	got = ok(t, cs, "find_files", map[string]any{"path": base})
	contains(t, got, "notes.txt", "keep.txt", "state"+string(filepath.Separator)+"\n")
	lacks(t, got, filepath.Join("state", "gomcp"), "jobs", "audit.db")
	got = ok(t, cs, "list_directory", map[string]any{"path": filepath.Join(base, "state")})
	contains(t, got, "0 entries")
	got = ok(t, cs, "list_directory", map[string]any{"path": filepath.Join(base, "db"), "all": true})
	contains(t, got, "keep.txt", "1 entries")
	lacks(t, got, "audit.db")
}

// TestPrivateState: a server without bash keeps its file tools and wait_for
// out of gomcp's state, which holds the commands, typed text and output
// its audit_log withholds.
func TestPrivateState(t *testing.T) {
	l := newStateLayout(t)
	for _, cfg := range []Config{
		{DataDir: l.data, PrivatePaths: l.dbFiles(), ReadOnly: true, Audit: &memAudit{}},
		{DataDir: l.data, PrivatePaths: l.dbFiles(), Disabled: []string{"bash"}},
	} {
		cs := connect(t, cfg)
		refusesState(t, cs, l, l.data, l.db, l.base)
		// The error says why, and how the operator allows it.
		fails(t, cs, "read_file", map[string]any{"path": filepath.Join(l.jobs, "1.log")}, "--audit-log-details")
		if foldCase {
			for _, rel := range []string{"state/gomcp/jobs/1.log", "db/audit.db-wal"} {
				path := filepath.Join(l.base, strings.ToUpper(filepath.FromSlash(rel)))
				fails(t, cs, "read_file", map[string]any{"path": path}, "private state")
			}
		}
		if cfg.ReadOnly {
			contains(t, toolDescription(t, cs, "audit_log"), "do not open gomcp's data directory and audit database")
			continue
		}
		// --disable bash leaves the writers, which keep out of it too.
		fails(t, cs, "write_file", map[string]any{"path": filepath.Join(l.jobs, "3.json"), "content": "{}"}, "private state")
		fails(t, cs, "write_file", map[string]any{"path": l.db + "-wal", "content": "x", "append": true}, "private state")
		fails(t, cs, "edit_file", map[string]any{"path": filepath.Join(l.jobs, "1.log"), "old_text": "LEAK", "new_text": "x", "dry_run": true}, "private state")
		ok(t, cs, "write_file", map[string]any{"path": filepath.Join(l.base, "new.txt"), "content": "x"})
	}
}

// TestPrivateStateThroughLinks: a symlink to the state, into it, to a job
// log that does not exist yet, or to the directory above it changes
// nothing; nor does a data directory given through a link.
func TestPrivateStateThroughLinks(t *testing.T) {
	l := newStateLayout(t)
	links := t.TempDir()
	link := func(name, target string) string {
		p := filepath.Join(links, name)
		if err := os.Symlink(target, p); err != nil {
			t.Skipf("symlink: %v", err)
		}
		return p
	}
	data := link("data", l.data)
	logLink := link("log", filepath.Join(l.jobs, "1.log"))
	next := link("next", filepath.Join(l.jobs, "2.log"))
	walLink := link("wal", l.db+"-wal")
	dbDir := link("db", filepath.Dir(l.db))
	base := link("base", l.base)

	cs := connect(t, Config{DataDir: l.data, PrivatePaths: l.dbFiles(), ReadOnly: true})
	refusesState(t, cs, l, data, filepath.Join(dbDir, "audit.db"), base)
	for _, path := range []string{logLink, walLink} {
		fails(t, cs, "read_file", map[string]any{"path": path}, "private state")
		fails(t, cs, "file_info", map[string]any{"path": path}, "private state")
		fails(t, cs, "wait_for", map[string]any{"file": path, "pattern": "LEAK", "existing": true, "timeout": 5}, "private state")
	}
	fails(t, cs, "wait_for", map[string]any{"file": next, "timeout": 5}, "private state")
	// A link is listed as a link; what it leads to is not opened.
	contains(t, ok(t, cs, "list_directory", map[string]any{"path": links}), "log -> ")

	// The data directory and the database given through links.
	var files []string
	for _, f := range l.dbFiles() {
		files = append(files, filepath.Join(dbDir, filepath.Base(f)))
	}
	cs = connect(t, Config{DataDir: data, PrivatePaths: files, ReadOnly: true})
	refusesState(t, cs, l, l.data, l.db, l.base)
}

// TestPrivateStateHardLink: a hard link to the audit database in the data
// directory is another name for it, and refused as well.
func TestPrivateStateHardLink(t *testing.T) {
	l := newStateLayout(t)
	link := filepath.Join(l.base, "wal")
	if err := os.Link(filepath.Join(l.data, "audit.db-wal"), link); err != nil {
		t.Skipf("link: %v", err)
	}
	cs := connect(t, Config{DataDir: l.data, ReadOnly: true})
	fails(t, cs, "wait_for", map[string]any{"file": link, "pattern": "LEAK", "existing": true, "timeout": 5}, "private state")
	fails(t, cs, "file_info", map[string]any{"path": link}, "private state")
	fails(t, cs, "read_file", map[string]any{"path": link}, "private state")
}

func TestNumbered(t *testing.T) {
	for path, want := range map[string]bool{
		"/dev/fd":                         true,
		"/dev/fd/3":                       true,
		"/proc/self/fd":                   true,
		"/proc/self/fd/3":                 true,
		"/proc/123/fd/3":                  true,
		"/proc/thread-self/fd/3":          true,
		"/proc/123/task/124/fd/3":         true,
		"/proc/123/map_files/7f00-7f01":   true,
		"/proc/self/root/proc/self/fd/3":  true,
		"/proc/1/cwd/proc/self/fd/3":      true,
		"/.vol/16777220/2":                true,
		"/dev/null":                       false,
		"/dev/fdx":                        false,
		"/proc/self/fdinfo/3":             false,
		"/proc/self/status":               false,
		"/proc/meminfo":                   false,
		"/home/user/fd/3":                 false,
		"/vol/1/2":                        false,
		"/home/user/.vol":                 false,
		"/proc":                           false,
		"/proc/self/task/124/environ":     false,
		"/proc/self/task/124/fdinfo/3":    false,
		"/home/user/proc/self/fdinfo/3":   false,
		"/home/user/dev/fd.txt":           false,
		"/home/user/projects/dev/fdisk.c": false,
	} {
		if got := numbered(path); got != want {
			t.Errorf("numbered(%q) = %v, want %v", path, got, want)
		}
	}
	// On macOS /Dev leads to /dev as well.
	if got := numbered("/Dev/fd/3"); got != foldCase {
		t.Errorf("numbered(/Dev/fd/3) = %v, want %v", got, foldCase)
	}
}

// TestPrivateStateAllowed: with bash, which reads anything, or with
// AuditLogDetails, the file tools open gomcp's state like any other.
func TestPrivateStateAllowed(t *testing.T) {
	l := newStateLayout(t)
	for _, cfg := range []Config{
		{DataDir: l.data, PrivatePaths: l.dbFiles()},
		{DataDir: l.data, PrivatePaths: l.dbFiles(), ReadOnly: true, AuditLogDetails: true},
	} {
		cs := connect(t, cfg)
		contains(t, ok(t, cs, "read_file", map[string]any{"path": filepath.Join(l.jobs, "1.log")}), "LEAK-typed")
		contains(t, ok(t, cs, "read_file", map[string]any{"path": l.db + "-wal"}), "LEAK-custom")
		contains(t, ok(t, cs, "search_text", map[string]any{"path": l.base, "pattern": "LEAK"}), "1.log", "audit.db-wal", "notes.txt")
		contains(t, ok(t, cs, "wait_for", map[string]any{"file": filepath.Join(l.data, "audit.db-wal"), "pattern": "LEAK", "existing": true, "timeout": 5}), "LEAK-output")
		contains(t, ok(t, cs, "list_directory", map[string]any{"path": filepath.Join(l.base, "state")}), "gomcp")
		contains(t, ok(t, cs, "find_files", map[string]any{"path": l.base, "name": "1.json"}), "1.json")
	}
}
