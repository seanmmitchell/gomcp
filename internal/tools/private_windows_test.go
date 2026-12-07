//go:build windows

package tools

import (
	"os/exec"
	"path/filepath"
	"strings"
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
