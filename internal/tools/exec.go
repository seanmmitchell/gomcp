package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"
)

// result is the outcome of a finished command.
type result struct {
	Output   string // combined stdout and stderr, clipped
	ExitCode int
	TimedOut bool
}

// runOpts tunes run.
type runOpts struct {
	Dir     string
	Timeout time.Duration
	Max     int  // output cap in bytes
	Sudo    bool // prefix `sudo -n` (callers decide when)
}

// run executes name with args (no shell) and collects stdout and stderr
// together. The command and everything it starts run in their own process
// group, killed as a whole on timeout or when ctx is cancelled. Only a
// failure to start, or a timeout, is an error; a non-zero exit status is
// reported in ExitCode.
func run(ctx context.Context, o runOpts, name string, args ...string) (result, error) {
	if o.Sudo {
		args = append([]string{"-n", "--", name}, args...)
		name = "sudo"
	}
	if o.Timeout <= 0 {
		o.Timeout = time.Minute
	}
	if o.Max <= 0 {
		o.Max = 100_000
	}
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = o.Dir
	out := newCapWriter(o.Max)
	cmd.Stdout, cmd.Stderr = out, out // one writer: exec serialises the writes
	setProcessGroup(cmd)
	// Cancel runs only when ctx ends before the command has exited, so it
	// tells a real timeout from a command that exited in time but left a
	// background child (nohup x &) holding the pipes past the deadline.
	var cancelled atomic.Bool
	cmd.Cancel = func() error {
		cancelled.Store(true)
		return killProcessGroup(cmd)
	}
	// A background child that inherited the pipes must not keep us waiting.
	cmd.WaitDelay = 3 * time.Second

	err := cmd.Run()
	res := result{Output: out.String(), ExitCode: -1}
	if cmd.ProcessState != nil {
		res.ExitCode = cmd.ProcessState.ExitCode()
	}
	if cancelled.Load() && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		res.TimedOut = true
		return res, nil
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

// timeoutFor turns a timeout in seconds from a tool call into a duration:
// def when sec is not positive, and never more than max. Huge values are
// capped before they are multiplied, so they cannot overflow.
func timeoutFor(sec int, def, max time.Duration) time.Duration {
	d := def
	if sec > 0 {
		d = max
		if int64(sec) < int64(max/time.Second) {
			d = time.Duration(sec) * time.Second
		}
	}
	return min(d, max)
}

// output runs a helper command and returns its output, or an error that
// includes the output when the command fails.
func output(ctx context.Context, o runOpts, name string, args ...string) (string, error) {
	res, err := run(ctx, o, name, args...)
	if err != nil {
		return "", err
	}
	if res.TimedOut {
		return "", fmt.Errorf("%s timed out after %s", name, o.Timeout)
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
func expandPath(p string) string {
	switch {
	case p == "" || p == "~":
		return home()
	case strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`):
		return filepath.Join(home(), p[2:])
	case filepath.IsAbs(p):
	case filepath.VolumeName(p) != "": // D:foo (Windows only)
		if abs, err := filepath.Abs(p); err == nil {
			return abs
		}
	case os.IsPathSeparator(p[0]): // \foo (Windows only: elsewhere it is absolute)
		return filepath.Join(filepath.VolumeName(home()), p)
	default:
		return filepath.Join(home(), p)
	}
	return filepath.Clean(p)
}

// pathErr adds a hint to permission errors: the tools run unprivileged.
func pathErr(err error) error {
	if errors.Is(err, os.ErrPermission) {
		return fmt.Errorf("%w (the server runs as %s; use the bash tool with sudo for root-only paths)", err, currentUser())
	}
	return err
}

// capWriter keeps the first and last max/2 bytes written to it and counts
// the rest, so huge command output never sits in memory.
type capWriter struct {
	half  int
	head  []byte
	tail  []byte
	total int64
}

func newCapWriter(max int) *capWriter {
	if max < 2 {
		max = 2
	}
	return &capWriter{half: max / 2}
}

func (w *capWriter) Write(p []byte) (int, error) {
	n := len(p)
	w.total += int64(n)
	if room := w.half - len(w.head); room > 0 {
		k := min(room, len(p))
		w.head = append(w.head, p[:k]...)
		p = p[k:]
	}
	if len(p) > 0 {
		w.tail = append(w.tail, p...)
		if len(w.tail) > 2*w.half {
			copy(w.tail, w.tail[len(w.tail)-w.half:])
			w.tail = w.tail[:w.half]
		}
	}
	return n, nil
}

func (w *capWriter) String() string {
	kept := int64(len(w.head) + len(w.tail))
	if kept == w.total && len(w.tail) <= w.half {
		return strings.ToValidUTF8(string(w.head)+string(w.tail), "�")
	}
	tail := w.tail
	if len(tail) > w.half {
		tail = tail[len(tail)-w.half:]
	}
	elided := w.total - int64(len(w.head)+len(tail))
	return strings.ToValidUTF8(fmt.Sprintf("%s\n\n... [%d bytes elided] ...\n\n%s", w.head, elided, tail), "�")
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
