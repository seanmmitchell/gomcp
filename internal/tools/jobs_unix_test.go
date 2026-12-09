//go:build unix

package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// cancelOnFile returns a context that is cancelled once path exists (or
// after 10s).
func cancelOnFile(t *testing.T, path string) context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		defer cancel()
		for deadline := time.Now().Add(10 * time.Second); ctx.Err() == nil && time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if _, err := os.Stat(path); err == nil {
				return
			}
		}
	}()
	return ctx
}

func TestOutputCancelledCleanExit(t *testing.T) {
	// output returns only whole answers: a command that ctx stopped is an
	// error, also when it exits 0 on SIGTERM (as a tmux client does).
	marker := filepath.Join(t.TempDir(), "trapped")
	ctx := cancelOnFile(t, marker)
	out, err := output(ctx, runOpts{Timeout: time.Minute}, "sh", "-c",
		`trap 'exit 0' TERM; echo partial; : > "$0"; sleep 30 & wait`, marker)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("output = %q, %v; want the cancellation", out, err)
	}
}

// A request cancelled while tmux is asked about a job stops the tmux
// client, which exits 0 on SIGTERM and prints nothing. That is no answer:
// the job's state is unknown, and job_kill with remove must not take the
// job for gone and delete its record.
func TestTmuxCancelledCallIsUnknown(t *testing.T) {
	bin := t.TempDir()
	marker := filepath.Join(bin, "asked")
	fake := "#!/bin/sh\ntrap 'exit 0' TERM\n: > " + shellQuote(marker) + "\nsleep 30 &\nwait\n"
	if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	m := newJobManager(t.TempDir(), "gomcp-test-unused", "tmux", []string{"sh", "-c"})
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	j := jobMeta{ID: 1, Backend: "tmux", Session: "gomcp-1", Pane: "%1", PID: otherProcess(t), Started: time.Now()}
	if err := m.save(j); err != nil {
		t.Fatal(err)
	}
	if msg, err := m.kill(cancelOnFile(t, marker), j, "TERM", true); err == nil {
		t.Errorf("kill and remove with tmux stopped mid-call = %q, want refused", msg)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("tmux was not asked about the job")
	}
	if _, err := m.load(j.ID); err != nil {
		t.Errorf("the job's record was removed: %v", err)
	}
}

// A tmux job's log and exit file are 0600 whatever the tmux server's umask
// (a jobs directory that others can read passes the checks), also when the
// wrapper cannot enter the job's directory, and the job itself keeps that
// umask. (Files an older gomcp made keep their mode until they are pruned.)
func TestTmuxJobFilesPrivate(t *testing.T) {
	t.Run("run", func(t *testing.T) {
		testTmuxJobFilesPrivate(t, "run", t.TempDir(), "exited 0", "0022")
	})
	t.Run("cd", func(t *testing.T) {
		if isRoot() {
			t.Skip("root enters any directory")
		}
		// start only checks that cwd is a directory, which it can stat.
		cwd := t.TempDir()
		if err := os.Chmod(cwd, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(cwd, 0o700) })
		testTmuxJobFilesPrivate(t, "cd", cwd, "exited 1")
	})
}

func testTmuxJobFilesPrivate(t *testing.T, name, cwd string, want ...string) {
	m, _ := tmuxManager(t, "umask-"+name)
	// Set before the job starts the tmux server, which keeps this umask.
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)
	ctx := context.Background()
	j, err := m.start(ctx, "umask", cwd, 0)
	if err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); m.state(ctx, j).Exit == nil; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the job did not exit")
		}
	}
	zero := int64(0)
	out, err := m.output(ctx, j, outputOpts{Offset: &zero, Max: 1000})
	if err != nil {
		t.Fatal(err)
	}
	contains(t, out, want...)
	for _, ext := range []string{".log", ".exit"} {
		st, err := os.Stat(m.path(j.ID, ext))
		if err != nil {
			t.Fatal(err)
		}
		if perm := st.Mode().Perm(); perm != 0o600 {
			t.Errorf("the job's %s file is %o, want 600", ext, perm)
		}
	}
}

// A job recorded before pane ids were kept is matched by its session's
// name, unless the session is marked as another job's. A session tmux says
// is unmarked is the job's; one whose mark tmux was stopped before giving
// is unknown, as it may be another gomcp's job.
func TestTmuxLegacyJobMark(t *testing.T) {
	for _, tc := range []struct {
		name, showOptions string
		cancel, running   bool
	}{
		{"unmarked", "echo 'invalid option: " + tmuxOwner + "' >&2; exit 1", false, true},
		{"cancelled", "trap 'exit 0' TERM; sleep 30 & wait", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pid := otherProcess(t)
			bin := t.TempDir()
			marker := filepath.Join(bin, "asked")
			fake := "#!/bin/sh\ncase \" $* \" in\n" +
				"*\" display-message \"*) echo 'gomcp-1 0 " + strconv.Itoa(pid) + " g m'; exit 0;;\n" +
				"esac\n: > " + shellQuote(marker) + "\n" + tc.showOptions + "\n"
			if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte(fake), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			m := newJobManager(t.TempDir(), "gomcp-test-unused", "tmux", []string{"sh", "-c"})
			if err := os.MkdirAll(m.dir, 0o700); err != nil {
				t.Fatal(err)
			}
			j := jobMeta{ID: 1, Backend: "tmux", Session: "gomcp-1", PID: pid, Started: time.Now()}
			ctx := context.Background()
			if tc.cancel {
				ctx = cancelOnFile(t, marker)
			}
			st := m.state(ctx, j)
			if _, err := os.Stat(marker); err != nil {
				t.Fatal("tmux was not asked for the session's mark")
			}
			if st.Running != tc.running || st.Unknown == tc.running {
				t.Errorf("state %+v, want running %v", st, tc.running)
			}
		})
	}
}
