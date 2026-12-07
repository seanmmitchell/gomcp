package audit

import (
	"bytes"
	"errors"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// processInfo reports whether process pid exists, when it started, and
// whether that could be told at all. A zombie counts as gone.
func processInfo(pid int) (alive bool, started time.Time, known bool) {
	return procInfo(pid, os.ReadFile, func(pid int) error { return syscall.Kill(pid, 0) })
}

// procInfo is processInfo with the reading of /proc and the signal 0 sent
// to pid passed in, for the tests.
func procInfo(pid int, readFile func(string) ([]byte, error), kill func(int) error) (alive bool, started time.Time, known bool) {
	stat, err := readFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		// No /proc, or one that hides the process: mounted with hidepid=2
		// or invisible (systemd's ProtectProc=invisible), it leaves out
		// other users' processes, so a missing entry does not mean the
		// process is gone. Ask the kernel; when the process started is
		// not known then.
		switch err := kill(pid); {
		case err == nil, errors.Is(err, syscall.EPERM): // EPERM: another user's
			return true, time.Time{}, true
		case errors.Is(err, syscall.ESRCH):
			return false, time.Time{}, true
		}
		return false, time.Time{}, false
	}
	// pid (comm) state ppid ... starttime is field 22, in clock ticks since
	// boot; comm may hold spaces and parentheses.
	i := bytes.LastIndexByte(stat, ')')
	if i < 0 {
		return false, time.Time{}, false
	}
	f := strings.Fields(string(stat[i+1:]))
	if len(f) < 20 {
		return false, time.Time{}, false
	}
	if f[0] == "Z" || f[0] == "X" { // exited, not yet reaped
		return false, time.Time{}, true
	}
	ticks, err := strconv.ParseInt(f[19], 10, 64)
	boot := bootTime(readFile)
	if err != nil || boot.IsZero() {
		return true, time.Time{}, true
	}
	// Linux reports these in USER_HZ, 100 a second on every architecture.
	return true, boot.Add(time.Duration(ticks) * 10 * time.Millisecond), true
}

// bootTime is when the system booted, to the second (btime in /proc/stat),
// or zero.
func bootTime(readFile func(string) ([]byte, error)) time.Time {
	stat, err := readFile("/proc/stat")
	if err != nil {
		return time.Time{}
	}
	for _, l := range strings.Split(string(stat), "\n") {
		if v, ok := strings.CutPrefix(l, "btime "); ok {
			if s, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
				return time.Unix(s, 0)
			}
		}
	}
	return time.Time{}
}
