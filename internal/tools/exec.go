package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// result is the outcome of a finished command.
type result struct {
	Output   string // combined stdout and stderr, clipped
	ExitCode int
	signal   int // actual terminating signal, never inferred from ExitCode
	TimedOut bool
	job      *jobMeta // a foreground command handed back as a running job
}

// runOpts tunes run.
type runOpts struct {
	Dir     string
	Timeout time.Duration
	Max     int  // output cap in bytes
	Sudo    bool // run as root through `sudo -n` (callers decide when; see run)
	// Env, if set, is the command's whole environment (default: gomcp's).
	Env []string
	// QuoteArgs passes every argument in double quotes on Windows (see
	// quoteArgs); elsewhere it does nothing.
	QuoteArgs bool
	// A managed session shell creates this file after sourcing its snapshot.
	ready string
}

// killGrace is how long a command that is stopped (timeout or
// cancellation) has to exit after SIGTERM before what is left of its
// process group gets SIGKILL.
const killGrace = 2 * time.Second

// run executes name with args (no shell) and collects stdout and stderr
// together. The command and everything it starts run in their own process
// group, stopped as a whole on timeout or when ctx is cancelled: SIGTERM,
// then SIGKILL after killGrace (on Windows and other non-unix systems it
// is killed at once). Only a failure to start is an error: a timeout sets
// TimedOut, and the exit status is reported in ExitCode, also for a
// cancelled command that exited on its own after SIGTERM (the caller sees
// that ctx is done).
//
// With Sudo the command runs as root through `sudo -n`. sudo passes the
// SIGTERM on to that command alone, and the server cannot signal root
// processes, so when sudo runs timeout(1) without a password the command
// runs under it: it passes the SIGTERM on to everything the command
// started, and SIGKILL after killGrace. If sudo refuses timeout all the
// same, the command runs without it, then and for the rest of the process.
func run(ctx context.Context, o runOpts, name string, args ...string) (result, error) {
	if o.Timeout <= 0 {
		o.Timeout = time.Minute
	}
	if o.Max <= 0 {
		o.Max = 100_000
	}
	if !o.Sudo {
		return runCommand(ctx, o, name, args...)
	}
	plain := append([]string{"-n", "--", name}, args...)
	if !sudoTimeout() || sudoTimeoutRefused.Load() {
		return runCommand(ctx, o, "sudo", plain...)
	}
	// timeout runs as root, in a process group of its own. Its own limit
	// only matters if the server's stop never comes (gomcp was killed): it
	// then stops the command a little later.
	wrapped := append([]string{"-n", "--", "timeout", "-k", ceilSeconds(killGrace), ceilSeconds(o.Timeout + killGrace), name}, args...)
	res, err := runCommand(ctx, o, "sudo", wrapped...)
	if err == nil && !res.TimedOut && ctx.Err() == nil && sudoRefused(res) {
		// sudo ran timeout for the probe but refuses it now (its rules
		// changed, or they depend on the arguments).
		sudoTimeoutRefused.Store(true)
		return runCommand(ctx, o, "sudo", plain...)
	}
	return res, err
}

// runCommand is run for one command, with o's defaults already set.
func runCommand(ctx context.Context, o runOpts, name string, args ...string) (result, error) {
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = o.Dir
	cmd.Env = o.Env
	if o.QuoteArgs {
		quoteArgs(cmd)
	}
	out := newCapWriter(o.Max)
	cmd.Stdout, cmd.Stderr = out, out // one writer: exec serialises the writes
	stopCommand := stopProcessGroup
	if _, job := ctx.Value(toolJobContextKey{}).(string); job {
		// The native worker leads the job. Its helpers must receive a
		// job-wide KILL even when the worker cannot forward the signal.
		stopCommand = stopJobHelper
	} else {
		setProcessGroup(cmd)
	}
	// Cancel runs only when ctx ends before the command has exited, so it
	// tells a real timeout from a command that exited in time but left a
	// background child (nohup x &) holding the pipes past the deadline.
	var cancelled atomic.Bool
	release := func() {}
	cmd.Cancel = func() error {
		cancelled.Store(true)
		var err error
		release, err = stopCommand(cmd, killGrace)
		return err
	}
	// A background child that inherited the pipes must not keep us waiting.
	// After a stop, the SIGKILL that follows SIGTERM comes first.
	cmd.WaitDelay = killGrace + time.Second

	err := cmd.Run()
	release() // Cancel, if it ran, returned before Run did
	res := result{Output: out.String()}
	res.ExitCode, res.signal = commandExit(cmd.ProcessState)
	if cancelled.Load() && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		res.TimedOut = true
		return res, nil
	}
	if cancelled.Load() && errors.Is(err, context.Canceled) {
		// It exited 0 on its own after SIGTERM, and exec reports the
		// cancellation instead: the result stands, as for any other exit.
		err = nil
	}
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) && !errors.Is(err, exec.ErrWaitDelay) {
		if errors.Is(err, exec.ErrNotFound) {
			return res, fmt.Errorf("%s is not installed (not found in PATH)", name)
		}
		return res, err
	}
	return res, nil
}

// sudoTimeout reports whether run can put a command it runs through sudo
// under timeout(1): timeout takes -k (GNU coreutils, FreeBSD, recent
// BusyBox) and sudo runs it without a password, which a sudoers file that
// lists only the helpers does not. Checked once.
var sudoTimeout = sync.OnceValue(probeSudoTimeout)

// probeSudoTimeout runs timeout through sudo, as run would: `sudo -n -l
// timeout` also succeeds when timeout needs a password, as long as one of
// the user's rules does not. sudo logs a try that needs a password as a
// failed sudo (and mails root under mail_badpass), so it first asks `sudo
// -n -ll timeout` for the rule that allows timeout, which sudo 1.9.15 and
// later show, and tries only if that rule is NOPASSWD (!authenticate).
// Older sudo shows only the command, and then it tries.
func probeSudoTimeout() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, "sudo", "-n", "-ll", "timeout").Output()
	if err != nil {
		return false
	}
	if rule := strings.TrimSpace(string(b)); strings.Contains(rule, "\n") && !strings.Contains(rule, "!authenticate") {
		return false
	}
	return exec.CommandContext(ctx, "sudo", "-n", "--", "timeout", "-k", "1", "1", "true").Run() == nil
}

// sudoTimeoutRefused is set once sudo refused a command under timeout(1)
// that the probe allowed: run then does without timeout.
var sudoTimeoutRefused atomic.Bool

// sudoRefused reports whether a command run through `sudo -n` failed in
// sudo itself, before the command ran, because sudo wants a password or
// its rules do not allow the command: sudo then exits with status 1 and
// writes only its own messages.
func sudoRefused(res result) bool {
	if res.ExitCode != 1 {
		return false
	}
	refused := false
	for _, l := range strings.Split(strings.TrimSpace(res.Output), "\n") {
		l = strings.TrimSpace(l)
		if !strings.HasPrefix(l, "sudo: ") && !strings.HasPrefix(l, "Sorry, user ") {
			return false
		}
		for _, s := range []string{"a password is required", "is not allowed to", "may not run"} {
			refused = refused || strings.Contains(l, s)
		}
	}
	return refused
}

// ceilSeconds formats d as whole seconds, rounded up, for timeout(1).
func ceilSeconds(d time.Duration) string {
	return strconv.FormatInt(int64((d+time.Second-1)/time.Second), 10)
}

// timeoutFor turns a timeout in seconds from a tool call into a duration:
// def when sec is not positive, and never more than max. Huge values are
// capped before they are multiplied, so they cannot overflow.
func timeoutFor(sec int, def, max time.Duration) time.Duration {
	d := def
	if sec > 0 {
		d = max
		if int64(sec) <= int64(max/time.Second) {
			d = time.Duration(sec) * time.Second
		}
	}
	return min(d, max)
}

// errTimedOut is in the error output returns for a command that ran out of
// time.
var errTimedOut = errors.New("timed out")

// output runs a helper command and returns its output, or an error that
// includes the output when the command fails. A command that ctx stopped
// fails too, even if it exited 0: its output may be cut short (a tmux
// client exits 0 on SIGTERM and prints nothing).
func output(ctx context.Context, o runOpts, name string, args ...string) (string, error) {
	res, err := run(ctx, o, name, args...)
	if err != nil {
		return "", err
	}
	if res.TimedOut {
		return "", fmt.Errorf("%s %w after %s", name, errTimedOut, o.Timeout)
	}
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("%s was stopped: %w", name, err)
	}
	if res.ExitCode != 0 {
		return "", fmt.Errorf("%s exited with status %d: %s", name, res.ExitCode, strings.TrimSpace(res.Output))
	}
	return res.Output, nil
}

// have reports whether an executable is in PATH.
func have(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

func defaultShell() []string {
	if have("bash") {
		return []string{"bash", "-lc"}
	}
	if runtime.GOOS == "windows" {
		return []string{"powershell", "-NoProfile", "-NonInteractive", "-Command"}
	}
	return []string{"sh", "-c"}
}

// home is the server user's home directory ("/" if it has none).
func home() string {
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return h
	}
	return string(filepath.Separator)
}

// expandPath resolves ~, ~/... and relative paths (against the home
// directory). An empty path is the home directory. On Windows a rooted path
// without a drive (/tmp/x, \Windows\...) is on the home directory's drive,
// and a drive-relative one (D:foo) is resolved on its drive.
func expandPath(p string) string { return expandPathIn("", p) }

// expandPathIn is expandPath with relative paths (and the empty path)
// resolved against dir instead, a session's working directory; "" is the
// home directory. ~ is the home directory in either case.
func expandPathIn(dir, p string) string {
	if dir == "" {
		dir = home()
	}
	switch {
	case p == "":
		return dir
	case p == "~":
		return home()
	case strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`):
		return filepath.Join(home(), p[2:])
	case filepath.IsAbs(p):
	case filepath.VolumeName(p) != "": // D:foo (Windows only)
		if abs, err := filepath.Abs(p); err == nil {
			return abs
		}
	case os.IsPathSeparator(p[0]): // \foo (Windows only: elsewhere it is absolute)
		return filepath.Join(filepath.VolumeName(dir), p)
	default:
		return filepath.Join(dir, p)
	}
	return filepath.Clean(p)
}

// filePath is expandPath for the file tools. On Windows it also refuses
// network (UNC) and device paths, however they are written: opening one
// connects to another host or to a named pipe (see checkLocalPath).
func filePath(p string) (string, error) { return filePathIn("", p) }

// filePathIn is filePath with relative paths resolved against dir (see
// expandPathIn).
func filePathIn(dir, p string) (string, error) {
	path := expandPathIn(dir, p)
	if err := checkLocalPath(path); err != nil {
		return "", err
	}
	return path, nil
}

// pathErr adds a hint to permission errors: the tools run unprivileged.
func pathErr(err error) error {
	if errors.Is(err, os.ErrPermission) {
		return bashHint(fmt.Errorf("%w (the server runs as %s; choose a path accessible to this account)", err, currentUser()),
			"for a root-only artifact, use bash with sudo to inspect it or make a private, readable copy")
	}
	return err
}

// capWriter splits the byte budget between the head and tail and counts
// the rest, so huge command output never sits in memory.
type capWriter struct {
	headMax, tailMax int
	head             []byte
	tail             []byte
	total            int64
}

func newCapWriter(max int) *capWriter {
	if max < 2 {
		max = 2
	}
	return &capWriter{headMax: max / 2, tailMax: max - max/2}
}

func (w *capWriter) Write(p []byte) (int, error) {
	n := len(p)
	w.total += int64(n)
	if room := w.headMax - len(w.head); room > 0 {
		k := min(room, len(p))
		w.head = append(w.head, p[:k]...)
		p = p[k:]
	}
	if len(p) > 0 {
		w.tail = append(w.tail, p...)
		if len(w.tail) > 2*w.tailMax {
			// Remember the preceding byte to recognize a partial line
			// if a foreground buffer becomes a searchable job log.
			keep := w.tailMax + 1
			copy(w.tail, w.tail[len(w.tail)-keep:])
			w.tail = w.tail[:keep]
		}
	}
	return n, nil
}

func (w *capWriter) String() string {
	return strings.ToValidUTF8(w.raw(), "�")
}

func (w *capWriter) raw() string {
	kept := int64(len(w.head) + len(w.tail))
	if kept == w.total && len(w.tail) <= w.tailMax {
		return string(w.head) + string(w.tail)
	}
	tail := w.tail
	// Once elision is necessary retain equal halves, as clip has always
	// done. An odd extra byte above was needed only for an exact fit.
	if len(tail) > w.headMax {
		tail = tail[len(tail)-w.headMax:]
	}
	elided := w.total - int64(len(w.head)+len(tail))
	return fmt.Sprintf("%s\n\n... [%d bytes elided] ...\n\n%s", w.head, elided, tail)
}

// clip shortens s to about max bytes by eliding the middle.
func clip(s string, max int) string {
	if len(s) <= max {
		return s
	}
	w := newCapWriter(max)
	_, _ = w.Write([]byte(s))
	return w.String()
}

// clipLine shortens a single line to max bytes with a trailing marker.
func clipLine(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return strings.ToValidUTF8(s[:max], "") + " …[+" + fmt.Sprint(len(s)-max) + " bytes]"
}
