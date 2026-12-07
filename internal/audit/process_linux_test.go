package audit

import (
	"errors"
	"io/fs"
	"os"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// /proc mounted with hidepid=2 or invisible (ProtectProc=invisible) leaves
// out other users' processes: a missing entry is not a process that is
// gone. The kernel tells, but not when the process started, so a call of
// it is unfinished rather than running or interrupted.
func TestProcessInfoHiddenProc(t *testing.T) {
	me := strconv.Itoa(os.Getpid())
	hidden := func(name string) ([]byte, error) {
		if name == "/proc/stat" || name == "/proc/self/stat" || name == "/proc/"+me+"/stat" {
			return os.ReadFile(name)
		}
		return nil, &fs.PathError{Op: "open", Path: name, Err: syscall.ENOENT}
	}
	for _, c := range []struct {
		kill         error
		alive, known bool
	}{
		{syscall.EPERM, true, true}, // another user's process
		{nil, true, true},
		{syscall.ESRCH, false, true},
		{syscall.EINVAL, false, false},
	} {
		alive, started, known := procInfo(4242, hidden, func(pid int) error {
			if pid != 4242 {
				t.Errorf("signalled pid %d", pid)
			}
			return c.kill
		})
		if alive != c.alive || known != c.known || !started.IsZero() {
			t.Errorf("a hidden process, kill %v: alive %v, started %v, known %v; want %v, zero, %v", c.kill, alive, started, known, c.alive, c.known)
		}
	}

	// A process /proc shows is told by its entry, with when it started.
	alive, started, known := procInfo(os.Getpid(), hidden, func(int) error { return errors.New("not called") })
	if !alive || !known || started.After(processStart.Add(2*time.Second)) || started.Before(processStart.Add(-time.Minute)) {
		t.Errorf("this process: alive %v, started %v, known %v; want alive, about %v", alive, started, known, processStart)
	}
}
