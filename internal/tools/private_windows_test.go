//go:build windows

package tools

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
)

// TestPrivateStateThroughJunctions: a junction, which any user may make
// and filepath.EvalSymlinks does not follow, leads to gomcp's state as
// well.
func TestPrivateStateThroughJunctions(t *testing.T) {
	l := newStateLayout(t)
	links := t.TempDir()
	junction := func(name, target string) string {
		p := filepath.Join(links, name)
		if out, err := exec.Command("cmd", "/c", "mklink", "/J", p, target).CombinedOutput(); err != nil {
			t.Skipf("mklink /J: %v: %s", err, out)
		}
		return p
	}
	data := junction("data", l.data)
	dbDir := junction("db", filepath.Dir(l.db))
	cs := connect(t, Config{DataDir: l.data, PrivatePaths: l.dbFiles(), ReadOnly: true})
	refusesState(t, cs, l, data, filepath.Join(dbDir, "audit.db"), l.base)

	// A junction into the data directory, to the jobs directory in it.
	jobs := junction("jobs", l.jobs)
	for _, path := range []string{filepath.Join(jobs, "1.log"), filepath.Join(jobs, "1.json")} {
		fails(t, cs, "read_file", map[string]any{"path": path}, "private state")
		fails(t, cs, "file_info", map[string]any{"path": path}, "private state")
		fails(t, cs, "search_text", map[string]any{"path": path, "pattern": "LEAK"}, "private state")
		fails(t, cs, "wait_for", map[string]any{"file": path, "pattern": "LEAK", "existing": true, "timeout": 5}, "private state")
		fails(t, cs, "wait_for", map[string]any{"file": path, "timeout": 5}, "private state")
	}
	fails(t, cs, "wait_for", map[string]any{"file": filepath.Join(jobs, "2.log"), "timeout": 5}, "private state")
	for _, tool := range []string{"list_directory", "find_files", "file_info"} {
		fails(t, cs, tool, map[string]any{"path": jobs}, "private state")
	}
	cs = connect(t, Config{DataDir: l.data, PrivatePaths: l.dbFiles(), Disabled: []string{"bash"}})
	fails(t, cs, "write_file", map[string]any{"path": filepath.Join(jobs, "9.json"), "content": "{}"}, "private state")
	if _, err := os.Lstat(filepath.Join(l.jobs, "9.json")); err == nil {
		t.Error("write_file made a job record")
	}
}

// TestResolveFollowsJunction: resolve follows a junction, which
// filepath.EvalSymlinks leaves as it is, also to a file not there yet.
func TestResolveFollowsJunction(t *testing.T) {
	dir := t.TempDir()
	real, j := filepath.Join(dir, "real"), filepath.Join(dir, "j")
	if err := os.MkdirAll(filepath.Join(real, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", j, real).CombinedOutput(); err != nil {
		t.Skipf("mklink /J: %v: %s", err, out)
	}
	want, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	for rel, w := range map[string]string{"sub": "sub", `sub\new.log`: `sub\new.log`, `new\x`: `new\x`} {
		if got := resolve(filepath.Join(j, rel)); !strings.EqualFold(got, filepath.Join(want, w)) {
			t.Errorf("resolve(%s) = %s, want %s", filepath.Join(j, rel), got, filepath.Join(want, w))
		}
	}
}

// TestPrivateStateOtherNames: the other names Windows gives a file, a
// short (8.3) name, a trailing dot or space, its data stream, lead to
// gomcp's state as well.
func TestPrivateStateOtherNames(t *testing.T) {
	l := newStateLayout(t)
	cs := connect(t, Config{DataDir: l.data, ReadOnly: true})
	log := filepath.Join(l.jobs, "1.log")
	paths := []string{
		log + "::$DATA",
		log + ".",
		log + " ",
		filepath.Join(l.data+".", "jobs", "1.log"),
		strings.ToUpper(log),
	}
	p, err := syscall.UTF16PtrFromString(log)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]uint16, 1024)
	if n, err := syscall.GetShortPathName(p, &buf[0], uint32(len(buf))); err == nil && n < uint32(len(buf)) {
		if short := syscall.UTF16ToString(buf[:n]); short != log {
			paths = append(paths, short, short+"::$DATA")
		}
	}
	for _, path := range paths {
		fails(t, cs, "read_file", map[string]any{"path": path}, "private state")
		fails(t, cs, "wait_for", map[string]any{"file": path, "pattern": "LEAK", "existing": true, "timeout": 5}, "private state")
	}
}

// TestFilterReparse: an os.Root fails with ELOOP for a directory or file a
// file system filter presents from elsewhere (an MSIX app's view of parts
// of AppData). A walk and write_file on a server without bash open such a
// directory or file by path instead, unless it is a link. The ELOOP is
// faked: redirection needs a packaged app.
func TestFilterReparse(t *testing.T) {
	dir := t.TempDir()
	for path, body := range map[string]string{
		filepath.Join(dir, "redirected", "sub", "f.txt"): "NEEDLE in a redirected directory\n",
		filepath.Join(dir, "plain", "g.txt"):             "NEEDLE in a redirected file\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	eloop := func(name string) error { return &fs.PathError{Op: "openat", Path: name, Err: syscall.ELOOP} }
	var fired atomic.Int32
	realRoot, realFile := rootOpenRoot, rootOpenFile
	t.Cleanup(func() { rootOpenRoot, rootOpenFile = realRoot, realFile })
	rootOpenRoot = func(r *os.Root, name string) (*os.Root, error) {
		if name == "redirected" || name == "made" {
			fired.Add(1)
			return nil, eloop(name)
		}
		return realRoot(r, name)
	}
	rootOpenFile = func(r *os.Root, name string, flag int, perm fs.FileMode) (*os.File, error) {
		if name == "g.txt" {
			fired.Add(1)
			return nil, eloop(name)
		}
		return realFile(r, name, flag, perm)
	}
	cs := connect(t, Config{DataDir: filepath.Join(t.TempDir(), "gomcp"), Disabled: []string{"bash"}})
	out := ok(t, cs, "find_files", map[string]any{"path": dir})
	contains(t, out, filepath.Join("redirected", "sub", "f.txt"))
	lacks(t, out, "unreadable")
	out = ok(t, cs, "search_text", map[string]any{"path": dir, "pattern": "NEEDLE"})
	contains(t, out, "redirected directory", "redirected file")
	made := filepath.Join(dir, "made", "deeper", "x.txt")
	ok(t, cs, "write_file", map[string]any{"path": made, "content": "x\n"})
	if got := readString(t, made); got != "x\n" {
		t.Errorf("%s = %q", made, got)
	}
	if fired.Load() < 4 {
		t.Errorf("the faked ELOOP was returned %d times, want at least 4", fired.Load())
	}

	// Not for a link, or for another error.
	j := filepath.Join(dir, "j")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", j, filepath.Join(dir, "plain")).CombinedOutput(); err != nil {
		t.Skipf("mklink /J: %v: %s", err, out)
	}
	if filterReparse(eloop("j"), j) {
		t.Error("filterReparse took a junction")
	}
	if !filterReparse(eloop("plain"), filepath.Join(dir, "plain")) || filterReparse(eloop("none"), filepath.Join(dir, "none")) {
		t.Error("filterReparse: wrong for a plain directory or a missing one")
	}
	if filterReparse(&fs.PathError{Op: "openat", Path: "plain", Err: syscall.ERROR_ACCESS_DENIED}, filepath.Join(dir, "plain")) {
		t.Error("filterReparse took an error other than ELOOP")
	}
}
