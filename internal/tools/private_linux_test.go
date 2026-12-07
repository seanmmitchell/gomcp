package tools

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// TestPrivateStateBindMount: a bind mount shows the data directory, or the
// jobs directory in it, by another name. The tools refuse those names as
// they refuse the real ones, and walks from above leave them out. Needs
// root.
func TestPrivateStateBindMount(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("bind mounts need root")
	}
	l := newStateLayout(t)
	other := filepath.Join(l.base, "other")
	data, jobs := filepath.Join(other, "elsewhere"), filepath.Join(other, "j")
	for _, m := range [][2]string{{l.data, data}, {l.jobs, jobs}} {
		if err := os.MkdirAll(m[1], 0o700); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("mount", "--bind", m[0], m[1]).CombinedOutput(); err != nil {
			t.Skipf("mount --bind: %v: %s", err, out)
		}
		t.Cleanup(func() {
			if out, err := exec.Command("umount", m[1]).CombinedOutput(); err != nil {
				t.Errorf("umount %s: %v: %s", m[1], err, out)
			}
		})
	}
	cs := connect(t, Config{DataDir: l.data, PrivatePaths: l.dbFiles(), ReadOnly: true})
	refusesState(t, cs, l, data, l.db, l.base)
	for _, path := range []string{filepath.Join(jobs, "1.log"), filepath.Join(jobs, "1.json")} {
		fails(t, cs, "read_file", map[string]any{"path": path}, "private state")
		fails(t, cs, "file_info", map[string]any{"path": path}, "private state")
		fails(t, cs, "search_text", map[string]any{"path": path, "pattern": "LEAK"}, "private state")
		fails(t, cs, "wait_for", map[string]any{"file": path, "pattern": "LEAK", "existing": true, "timeout": 5}, "private state")
	}
	for _, tool := range []string{"list_directory", "find_files", "file_info"} {
		fails(t, cs, tool, map[string]any{"path": jobs}, "private state")
	}
	// Walks from the directory the mounts are in find nothing in them.
	contains(t, ok(t, cs, "search_text", map[string]any{"path": other, "pattern": "LEAK"}), "0 matches")
	contains(t, ok(t, cs, "find_files", map[string]any{"path": other}), "0 found")
	contains(t, ok(t, cs, "list_directory", map[string]any{"path": other}), "0 entries")
}

// TestWritePseudoSwappedLink: a file of a pseudo file system is opened
// with O_TRUNC. A link along the path that someone points into gomcp's
// state after write_file saw the pseudo file, before that open, does not
// get the file it leads to by then emptied.
func TestWritePseudoSwappedLink(t *testing.T) {
	if _, err := os.Stat("/proc/self/status"); err != nil {
		t.Skip("no /proc")
	}
	l := newStateLayout(t)
	kept := filepath.Join(l.data, "status")
	if err := os.WriteFile(kept, []byte("KEEP-private\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	x := filepath.Join(t.TempDir(), "x")
	if err := os.Symlink("/proc/self", x); err != nil {
		t.Fatal(err)
	}
	old := pseudoOpening
	var swapped atomic.Int32
	pseudoOpening = func(path string) {
		if strings.HasPrefix(path, x) {
			swapped.Add(1)
			if err := dirLink(x, l.data); err != nil {
				t.Error(err)
			}
		}
	}
	t.Cleanup(func() { pseudoOpening = old })
	cs := connect(t, Config{DataDir: l.data, PrivatePaths: l.dbFiles(), Disabled: []string{"bash"}})
	if out, isErr := call(t, cs, "write_file", map[string]any{"path": filepath.Join(x, "status"), "content": "x"}); !isErr || !strings.Contains(out, "replaced") {
		t.Errorf("write_file = %q (error %v), want an error saying the file was replaced", out, isErr)
	}
	if n := swapped.Load(); n != 1 {
		t.Errorf("the link was swapped %d times, want 1", n)
	}
	if got := readString(t, kept); got != "KEEP-private\n" {
		t.Errorf("the file in the data directory is now %q", got)
	}
}
