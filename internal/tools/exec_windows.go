//go:build windows

package tools

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func setProcessGroup(*exec.Cmd) {}

// quoteArgs makes cmd, a program built on MSYS2 or Cygwin (the shells of
// Git Bash), get every argument as it is. Go quotes only an argument with a
// space or a quote in it, and such a program globs, brace-expands and
// strips single quotes from one left bare, and reads @file: C:\Users\o'brien\x
// reaches bash as C:\Users\obrien\x, and the command *.go as a file name.
// Inside double quotes it does none of that, but takes a backslash before a
// backslash or a quote as an escape, so quoteArg escapes both. Other Windows
// programs read backslashes differently (doubled only before a quote), so
// cmd must be an MSYS2 or Cygwin one; its name, argv[0], is quoted the
// usual way.
func quoteArgs(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	var b strings.Builder
	for i, a := range cmd.Args {
		if i == 0 {
			b.WriteString(syscall.EscapeArg(a))
			continue
		}
		b.WriteByte(' ')
		b.WriteString(quoteArg(a))
	}
	cmd.SysProcAttr.CmdLine = b.String()
}

// msysEscape escapes what MSYS2 and Cygwin unescape inside double quotes.
var msysEscape = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

// quoteArg is a in double quotes for an MSYS2 or Cygwin program.
func quoteArg(a string) string {
	return `"` + msysEscape.Replace(a) + `"`
}

// killProcessGroup ends the command and every process it started.
func killProcessGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return killTree(cmd.Process.Pid)
}

// stopProcessGroup kills the command and what it started at once:
// Windows has no SIGTERM to ask first. release has nothing to cancel.
func stopProcessGroup(cmd *exec.Cmd, _ time.Duration) (release func(), err error) {
	return func() {}, killProcessGroup(cmd)
}

// killTree ends pid and its descendants with taskkill /T, falling back to
// the process alone. Windows has no POSIX process groups or signals.
// taskkill also fails when a descendant exits while it walks the tree, and
// the fallback then fails on a pid that has ended (Access is denied while a
// handle to it is still open): what counts is that pid has ended.
func killTree(pid int) error {
	if err := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid)).Run(); err == nil {
		return nil
	}
	p, err := os.FindProcess(pid)
	if err == nil {
		err = p.Kill()
	}
	if err != nil && processEnded(pid, time.Second) {
		return nil
	}
	return err
}

// processEnded reports whether pid is not a running process, waiting up to
// d for it to end: TerminateProcess returns before the process has ended.
func processEnded(pid int, d time.Duration) bool {
	h, err := syscall.OpenProcess(syscall.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return !processAlive(pid)
	}
	defer syscall.CloseHandle(h)
	ev, err := syscall.WaitForSingleObject(h, uint32(d/time.Millisecond))
	return err == nil && ev == syscall.WAIT_OBJECT_0
}

func owner(any) string { return "" }

func isRoot() bool { return false }

// signalGroup can only kill on Windows: every signal ends the process tree.
func signalGroup(pid int, _ string) error { return killTree(pid) }

// groupAlive is false: signalGroup has already ended the whole tree.
func groupAlive(int) bool { return false }

// processQueryLimited is PROCESS_QUERY_LIMITED_INFORMATION.
const processQueryLimited = 0x1000

// stillActive is the exit code GetExitCodeProcess reports for a process
// that has not exited (STILL_ACTIVE).
const stillActive = 259

// openRunning opens pid for querying if it is a process that has not
// exited. A process that exited can still be opened while another handle
// to it is open, so the exit code is checked as well.
func openRunning(pid int) (syscall.Handle, bool) {
	if pid <= 0 {
		return 0, false
	}
	h, err := syscall.OpenProcess(processQueryLimited, false, uint32(pid))
	if err != nil {
		return 0, false
	}
	var code uint32
	if err := syscall.GetExitCodeProcess(h, &code); err != nil || code != stillActive {
		syscall.CloseHandle(h)
		return 0, false
	}
	return h, true
}

// processAlive reports whether pid is a running process.
func processAlive(pid int) bool {
	h, ok := openRunning(pid)
	if ok {
		syscall.CloseHandle(h)
	}
	return ok
}

// processStartID identifies the process with this pid by its creation
// time, so a pid reused by another program is not mistaken for the
// original. ok is false when it cannot be read.
func processStartID(pid int) (string, bool) {
	h, ok := openRunning(pid)
	if !ok {
		return "", false
	}
	defer syscall.CloseHandle(h)
	var created, exited, kernel, user syscall.Filetime
	if err := syscall.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return "", false
	}
	return strconv.FormatInt(created.Nanoseconds(), 10), true
}

// connRefused reports whether a dial failed because nothing listens there
// (WSAECONNREFUSED; syscall.ECONNREFUSED is a different, invented number on
// Windows).
func connRefused(err error) bool {
	return errors.Is(err, syscall.Errno(10061)) || errors.Is(err, syscall.ECONNREFUSED)
}
