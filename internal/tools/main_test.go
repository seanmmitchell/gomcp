package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// tmuxDirPrefix starts the name of a test run's tmux socket directory; the
// process id of the run follows.
const tmuxDirPrefix = "gomcp-tmux-"

// TestMain gives the tests' tmux servers a socket directory of their own
// (TMUX_TMPDIR) and removes it, with any server still running in it, when
// the tests end: tmux leaves a server's socket file behind when the server
// exits, and the tests start many servers. A run that is stopped early (a
// panic, or go test's timeout) cannot clean up; the next run removes what
// it left.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "tool-job" {
		if err := RunToolJob(context.Background(), os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	if runtime.GOOS == "windows" || !have("tmux") {
		return m.Run()
	}
	// Where tmux would put its sockets, not os.TempDir(): a socket path has
	// at most 104 bytes on macOS, and its temporary directory, with tmux's
	// tmux-<uid> and a test's socket name, takes more.
	base := os.Getenv("TMUX_TMPDIR")
	if base == "" {
		base = "/tmp"
	}
	removeStaleTmuxDirs(base)
	dir, err := os.MkdirTemp(base, tmuxDirPrefix+strconv.Itoa(os.Getpid())+"-")
	if err != nil {
		fmt.Fprintf(os.Stderr, "tmux socket directory: %v; using tmux's default\n", err)
		return m.Run()
	}
	defer removeTmuxDir(dir)
	if err := os.Setenv("TMUX_TMPDIR", dir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return m.Run()
}

// removeStaleTmuxDirs removes the socket directories, and stops the tmux
// servers, of earlier runs in base whose process has ended.
func removeStaleTmuxDirs(base string) {
	dirs, _ := filepath.Glob(filepath.Join(base, tmuxDirPrefix+"*"))
	for _, dir := range dirs {
		pid, _, _ := strings.Cut(strings.TrimPrefix(filepath.Base(dir), tmuxDirPrefix), "-")
		if n, err := strconv.Atoi(pid); err == nil && !processAlive(n) {
			removeTmuxDir(dir)
		}
	}
}

// removeTmuxDir stops the tmux servers whose sockets are in dir (made by
// tmux in its tmux-<uid> directory there) and removes dir.
func removeTmuxDir(dir string) {
	sockets, _ := filepath.Glob(filepath.Join(dir, "tmux-*", "*"))
	for _, s := range sockets {
		_, _ = run(context.Background(), runOpts{Timeout: 10 * time.Second}, "tmux", "-S", s, "kill-server")
	}
	_ = os.RemoveAll(dir)
}

// killTmuxServer stops the tmux server named socket (tmux -L) when the test
// ends, with any job the test left running on it. Its socket file goes with
// the run's socket directory (see TestMain).
func killTmuxServer(t *testing.T, socket string) {
	t.Helper()
	if runtime.GOOS == "windows" || !have("tmux") {
		return
	}
	t.Cleanup(func() {
		_, _ = run(context.Background(), runOpts{Timeout: 10 * time.Second}, "tmux", "-L", socket, "kill-server")
	})
}
