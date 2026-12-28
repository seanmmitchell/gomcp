package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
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
			contains(t, toolDescription(t, cs, "audit_log"), "refuse paths in gomcp's data directory and audit database", "wait_for with job still tells")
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

	// A walk finds a hard link to the database under its own name, but
	// does not read it.
	custom := filepath.Join(l.base, "sub", "custom")
	if err := os.MkdirAll(filepath.Dir(custom), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(l.db+"-wal", custom); err != nil {
		t.Fatal(err)
	}
	cs = connect(t, Config{DataDir: l.data, PrivatePaths: l.dbFiles(), ReadOnly: true})
	got := ok(t, cs, "search_text", map[string]any{"path": l.base, "pattern": "LEAK-custom"})
	contains(t, got, "0 matches")
	fails(t, cs, "search_text", map[string]any{"path": custom, "pattern": "LEAK-custom"}, "private state")
}

// dirLink makes link lead to the directory target, in place of the link
// that is there: a symlink or, on Windows, where that needs a privilege, a
// junction.
func dirLink(link, target string) error {
	if runtime.GOOS == "windows" {
		os.Remove(link) // the junction, not what it leads to
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
			return fmt.Errorf("mklink /J: %v: %s", err, out)
		}
		return nil
	}
	tmp := link + ".new"
	os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	return os.Rename(tmp, link)
}

// TestPrivateStateSwappedLink: a link along the path that someone points
// into gomcp's state right after the check let the path through, before
// the tool opens it, gets the tools no further: they check what they open.
func TestPrivateStateSwappedLink(t *testing.T) {
	l := newStateLayout(t)
	// x leads to a directory like the data directory while it is checked.
	benign := filepath.Join(l.base, "benign")
	if err := os.MkdirAll(filepath.Join(benign, "jobs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(benign, "jobs", "1.log"), []byte("LEAK-free\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	x := filepath.Join(t.TempDir(), "x")
	if err := dirLink(x, benign); err != nil {
		t.Skip(err)
	}
	// The check of a path under x that is number swapAt is followed by
	// pointing x at the data directory.
	var n, swapAt atomic.Int32
	old := checked
	checked = func(path string) {
		if strings.HasPrefix(path, x) && n.Add(1) == swapAt.Load() {
			if err := dirLink(x, l.data); err != nil {
				t.Error(err)
			}
		}
	}
	t.Cleanup(func() { checked = old })

	cs := connect(t, Config{DataDir: l.data, PrivatePaths: l.dbFiles(), Disabled: []string{"bash"}})
	jobs := filepath.Join(x, "jobs")
	log := filepath.Join(jobs, "1.log")
	for _, c := range []struct {
		tool string
		args map[string]any
		at   int32 // the checks before the open
	}{
		{"read_file", map[string]any{"path": log}, 1},
		{"file_info", map[string]any{"path": log}, 1},
		{"file_info", map[string]any{"path": jobs}, 1},
		{"list_directory", map[string]any{"path": jobs}, 1},
		{"find_files", map[string]any{"path": jobs}, 1},
		{"search_text", map[string]any{"path": jobs, "pattern": "LEAK"}, 1},
		{"search_text", map[string]any{"path": log, "pattern": "LEAK"}, 1},
		{"wait_for", map[string]any{"file": log, "pattern": "LEAK", "existing": true, "timeout": 5}, 2},
		{"edit_file", map[string]any{"path": log, "old_text": "LEAK", "new_text": "x", "dry_run": true}, 1},
		{"write_file", map[string]any{"path": log, "content": "x"}, 1},
		{"write_file", map[string]any{"path": log, "content": "x", "append": true}, 1},
		{"write_file", map[string]any{"path": filepath.Join(jobs, "3.json"), "content": "{}"}, 1},
		{"write_file", map[string]any{"path": filepath.Join(jobs, "4.json"), "content": "{}", "append": true}, 1},
		{"write_file", map[string]any{"path": filepath.Join(jobs, "5", "new.txt"), "content": "x"}, 1},
	} {
		if err := dirLink(x, benign); err != nil {
			t.Fatal(err)
		}
		n.Store(0)
		swapAt.Store(c.at)
		fails(t, cs, c.tool, c.args, "private state")
	}
	if got := readString(t, filepath.Join(l.jobs, "1.log")); got != "[sudo] password for admin: LEAK-typed\n" {
		t.Errorf("the job log was changed: %q", got)
	}
	for _, made := range []string{"3.json", "4.json", "5"} {
		if _, err := os.Lstat(filepath.Join(l.jobs, made)); err == nil {
			t.Errorf("%s was made in the jobs directory", made)
		}
	}
}

// TestWalkSwappedDirectory: a directory that is replaced by a link after
// the walk listed it is not followed, into gomcp's state or elsewhere.
func TestWalkSwappedDirectory(t *testing.T) {
	l := newStateLayout(t)
	root := filepath.Join(l.base, "tree")
	d := filepath.Join(root, "d")
	if err := os.MkdirAll(d, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "own.txt"), []byte("own\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := newRegistry(nil, Config{DataDir: l.data, ReadOnly: true})
	var seen []string
	denied, err := walk(context.Background(), root, 0, r.private(), nil, func(path string, e fs.DirEntry, _ int) error {
		seen = append(seen, path)
		if path == d {
			if err := os.Rename(d, d+".old"); err != nil {
				return err
			}
			if err := dirLink(d, l.jobs); err != nil {
				t.Skip(err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range seen {
		if strings.Contains(p, "1.log") || strings.Contains(p, "1.json") {
			t.Fatalf("the walk followed the link into the jobs directory: %q", seen)
		}
	}
	if denied != 1 {
		t.Errorf("denied = %d, want 1 (the link it did not follow): %q", denied, seen)
	}
}

// TestWalkOpensFilesFromItsDirectory: a walk with private state opens a
// file it found from the directory it read, so a directory that is
// replaced by a link after that does not lead the file's open elsewhere.
func TestWalkOpensFilesFromItsDirectory(t *testing.T) {
	l := newStateLayout(t)
	root := filepath.Join(l.base, "tree")
	d, other := filepath.Join(root, "d"), filepath.Join(l.base, "other")
	for path, body := range map[string]string{
		filepath.Join(d, "a.txt"): "own", filepath.Join(d, "b.txt"): "own",
		filepath.Join(other, "a.txt"): "ELSEWHERE", filepath.Join(other, "b.txt"): "ELSEWHERE",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r := newRegistry(nil, Config{DataDir: l.data, ReadOnly: true})
	var read []string
	var swapped atomic.Int32
	_, err := walk(context.Background(), root, 0, r.private(), nil, func(path string, e fs.DirEntry, _ int) error {
		if !e.Type().IsRegular() {
			return nil
		}
		if path == filepath.Join(d, "a.txt") {
			swapped.Add(1)
			// The walk has read d: d is now a link to other.
			if err := os.Rename(d, d+".old"); err != nil {
				t.Skipf("an open directory cannot be renamed here: %v", err)
			}
			if err := dirLink(d, other); err != nil {
				t.Skip(err)
			}
		}
		f, _, err := openEntry(path, e)
		if err != nil {
			return err
		}
		defer f.Close()
		b, err := io.ReadAll(f)
		read = append(read, path+": "+string(b))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(read) != 2 || strings.Contains(strings.Join(read, " "), "ELSEWHERE") {
		t.Errorf("read %q, want both files of d as the walk found them", read)
	}
	if n := swapped.Load(); n != 1 {
		t.Errorf("d was swapped %d times, want 1", n)
	}
}

// renamedEntry is a directory entry under another name.
type renamedEntry struct {
	fs.DirEntry
	name string
}

func (e renamedEntry) Name() string { return e.name }

// TestSkipByIdentity: a walk or a listing leaves out the data directory
// and its jobs directory whatever name it finds them by: a bind mount
// (see TestPrivateStateBindMount, which needs root) shows them by another.
func TestSkipByIdentity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no bind mounts on Windows: skip compares entries of the same name only")
	}
	l := newStateLayout(t)
	p := newRegistry(nil, Config{DataDir: l.data, ReadOnly: true}).private()
	entry := func(dir string) fs.DirEntry {
		st, err := os.Lstat(dir)
		if err != nil {
			t.Fatal(err)
		}
		return renamedEntry{fs.FileInfoToDirEntry(st), "elsewhere"}
	}
	for _, dir := range []string{l.data, l.jobs} {
		if !p.skip(dir, entry(dir)) {
			t.Errorf("skip(%s as elsewhere) = false, want true", dir)
		}
	}
	if own := filepath.Dir(l.db); p.skip(own, entry(own)) {
		t.Errorf("skip(%s as elsewhere) = true: not gomcp's state", own)
	}
}

func TestRequireOpenedPath(t *testing.T) {
	abs := t.TempDir()
	for _, tc := range []struct {
		path string
		ok   bool
	}{{"", false}, {"", true}, {"relative", true}, {abs, false}} {
		if p, err := verifiedOpenedPath("sample", tc.path, tc.ok, true); p != "" || !errors.Is(err, errUnverifiedPath) {
			t.Errorf("required lookup %+v: %q, %v", tc, p, err)
		}
		if p, err := verifiedOpenedPath("sample", tc.path, tc.ok, false); p != "" || err != nil {
			t.Errorf("optional lookup %+v: %q, %v", tc, p, err)
		}
	}
	if p, err := verifiedOpenedPath("sample", abs, true, true); p != abs || err != nil {
		t.Errorf("absolute path: %q, %v", p, err)
	}
}

func TestUnverifiedDirectory(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "nested")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(child, "notes.txt"), []byte("hello"), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(child)
	if err != nil {
		t.Fatal(err)
	}
	original := privateOpenedPath
	t.Cleanup(func() { privateOpenedPath = original })
	privateOpenedPath = func(f *os.File) (string, error) {
		if st, err := f.Stat(); err == nil && os.SameFile(info, st) {
			return verifiedOpenedPath(f.Name(), "", false, true)
		}
		return original(f)
	}
	cs := connect(t, Config{DataDir: t.TempDir(), ReadOnly: true, Audit: &memAudit{}})
	for _, tc := range []struct {
		name, summary string
		args          map[string]any
	}{
		{"find_files", "1 unreadable entries skipped", map[string]any{"type": "file"}},
		{"search_text", "1 unreadable directories", map[string]any{"pattern": "hello"}},
	} {
		tc.args["path"] = root
		out := ok(t, cs, tc.name, tc.args)
		contains(t, out, tc.summary)
		lacks(t, out, "notes.txt")
		tc.args["path"] = child
		fails(t, cs, tc.name, tc.args, "cannot verify opened path")
	}

	// The walk visits nested before z.txt. A later limit must not erase
	// the count for an already skipped directory.
	if err := os.WriteFile(filepath.Join(root, "z.txt"), []byte(strings.Repeat("hello\n", 100)), 0600); err != nil {
		t.Fatal(err)
	}
	t.Run("match limit", func(t *testing.T) {
		out := ok(t, cs, "search_text", map[string]any{"path": root, "pattern": "hello", "max_results": 1})
		contains(t, out, "stopped at 1 matches", "1 unreadable directories")
	})
	t.Run("output limit", func(t *testing.T) {
		small := connect(t, Config{DataDir: t.TempDir(), ReadOnly: true, Audit: &memAudit{}, MaxOutput: 1024})
		out := ok(t, small, "search_text", map[string]any{"path": root, "pattern": "hello"})
		contains(t, out, "when the output was full", "1 unreadable directories")
	})
}

// TestOpenedPath: on Linux, macOS, FreeBSD and Windows the system gives the path of
// an open file, which checkOpen checks.
func TestOpenedPath(t *testing.T) {
	switch runtime.GOOS {
	case "linux", "darwin", "freebsd", "windows":
	default:
		t.Skip("no path for an open file here")
	}
	if _, err := os.Stat("/proc/self/fd"); runtime.GOOS == "linux" && err != nil {
		t.Skip("no /proc")
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{file, dir} {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := openedPath(f)
		f.Close()
		if !ok || !filepath.IsAbs(got) {
			t.Fatalf("openedPath(%s) = %q, %v", path, got, ok)
		}
		a, err := os.Stat(got)
		b, _ := os.Stat(path)
		if err != nil || !os.SameFile(a, b) {
			t.Errorf("openedPath(%s) = %q: not the same file (%v)", path, got, err)
		}
	}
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
