//go:build unix

package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestPrivateStateByNumber: a server without bash refuses the paths that
// open a file by descriptor number, /dev/fd/N and /proc/<pid>/fd/N. On
// macOS /dev/fd/N is no symlink to resolve, and on Linux what N leads to
// can change between the check and the open: through them a client could
// read the audit database or a job file the server has open.
func TestPrivateStateByNumber(t *testing.T) {
	l := newStateLayout(t)
	_, procErr := os.Stat("/proc/self/fd")
	pid := os.Getpid()
	// The server runs in this process, so these are its descriptors.
	var paths []string
	for _, name := range []string{filepath.Join(l.jobs, "1.log"), filepath.Join(l.data, "audit.db-wal"), l.db + "-wal", l.notes} {
		f, err := os.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		fd := f.Fd()
		paths = append(paths, fmt.Sprintf("/dev/fd/%d", fd))
		if procErr == nil {
			paths = append(paths, fmt.Sprintf("/proc/self/fd/%d", fd), fmt.Sprintf("/proc/%d/task/%d/fd/%d", pid, pid, fd),
				fmt.Sprintf("/proc/self/root/proc/%d/fd/%d", pid, fd))
		}
	}

	cs := connect(t, Config{DataDir: l.data, PrivatePaths: l.dbFiles(), ReadOnly: true})
	for _, path := range paths {
		fails(t, cs, "read_file", map[string]any{"path": path}, "descriptor")
		fails(t, cs, "file_info", map[string]any{"path": path}, "descriptor")
		fails(t, cs, "wait_for", map[string]any{"file": path, "pattern": "LEAK", "existing": true, "timeout": 5}, "descriptor")
		fails(t, cs, "wait_for", map[string]any{"file": path, "timeout": 5}, "descriptor")
	}
	fails(t, cs, "list_directory", map[string]any{"path": "/dev/fd"}, "descriptor")
	fails(t, cs, "find_files", map[string]any{"path": "/dev/fd"}, "descriptor")
	fails(t, cs, "search_text", map[string]any{"path": "/dev/fd", "pattern": "LEAK"}, "descriptor")
	// Walks and listings from above leave the descriptor directory out.
	dir := "/dev"
	if procErr == nil {
		dir = fmt.Sprintf("/proc/%d", pid)
	}
	lacks(t, ok(t, cs, "find_files", map[string]any{"path": dir, "name": "fd", "max_depth": 1}), filepath.Join(dir, "fd"))

	// With bash they are open like any other path.
	cs = connect(t, Config{DataDir: l.data, PrivatePaths: l.dbFiles()})
	contains(t, ok(t, cs, "wait_for", map[string]any{"file": paths[0], "timeout": 5}), "exists")
}
