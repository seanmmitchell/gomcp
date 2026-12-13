package tools

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	"github.com/gofrs/flock"
)

// DefaultBashYieldAfter limits the first wait, not the command's runtime.
const DefaultBashYieldAfter = 10 * time.Second

// Only detach automatically when the client can recover, read and stop
// the job. Never shorten a command to fit a smaller background job cap.
func (cfg Config) canYieldBash(timeout time.Duration) bool {
	return cfg.MaxOutput >= len("job 9223372036854775807") &&
		cfg.BashYieldAfter > 0 && cfg.BashYieldAfter < timeout &&
		(cfg.JobMaxTimeout <= 0 || timeout <= cfg.JobMaxTimeout) &&
		!slices.Contains(cfg.Disabled, "job_list") && !slices.Contains(cfg.Disabled, "job_output") &&
		!slices.Contains(cfg.Disabled, "job_kill")
}

func handoffHelp(cfg Config) string {
	var early string
	longest := cfg.MaxTimeout
	if cfg.JobMaxTimeout > 0 {
		longest = min(longest, cfg.JobMaxTimeout)
	}
	if cfg.canYieldBash(longest) {
		early = fmt.Sprintf("Omit background_on_timeout for a job ID after %s if Bash is still running and its timeout fits the job limit. "+
			"The deadline stays the same and stdin stays closed. Cancelling Bash before handoff stops it. Cancelling job_output leaves the job running. Recover its ID with job_list. ", FormatDuration(cfg.BashYieldAfter))
	}
	return early + fmt.Sprintf("Set background_on_timeout explicitly to wait until the execution timeout and then stop (false) or continue as a job (true). The default for extending the timeout is %t. "+
		"For foreground limits under 8h, 1d or 3d it grants another 1d, 3d or 7d respectively, subject to the server's job maximum. "+
		"At 3d and above or if the cap leaves no extra time, the command stops.", cfg.BackgroundOnTimeout)
}

// extendedJobLimit returns the total lifetime measured from process launch.
// The chosen extension starts at the foreground deadline. Zero means hard stop.
func extendedJobLimit(foreground, maximum time.Duration) time.Duration {
	const day = 24 * time.Hour
	var extra time.Duration
	switch {
	case foreground < 8*time.Hour:
		extra = day
	case foreground < day:
		extra = 3 * day
	case foreground < 3*day:
		extra = 7 * day
	default:
		return 0
	}
	limit := foreground + extra
	if maximum > 0 {
		limit = min(limit, maximum)
	}
	return limit
}

type managedCommand struct {
	jobs       *jobManager
	command    string
	title      string
	limit      time.Duration
	yieldAfter time.Duration // initial wait for Bash, if shorter than the execution timeout
	background bool
	input      func(ready string) (io.Reader, error) // private native worker request
	waitCursor bool
}

// Recording the pipe job from launch gives the same process and complete log
// to job_output at handoff. A foreground Bash command keeps its cwd, environment
// and closed stdin. Native workers receive their request through private stdin.
func (h managedCommand) run(ctx context.Context, o runOpts, name string, args ...string) (result, error) {
	m := h.jobs
	m.prune(ctx)
	session, _ := sessionFrom(ctx)
	id, err := m.allocate(session.ID)
	if err != nil {
		return result{}, err
	}
	keep := false
	defer func() {
		if !keep {
			m.removeFiles(id)
		}
	}()
	log, err := openManagedLog(m.path(id, ".log"))
	if err != nil {
		return result{}, err
	}
	defer log.Close()
	if err := ctx.Err(); err != nil {
		return result{}, err
	}
	var input io.Reader
	if h.input != nil {
		if h.waitCursor {
			o.ready = m.path(id, ".ready")
		}
		input, err = h.input(o.ready)
		if err != nil {
			return result{}, err
		}
	}
	// Another server can observe a short-lived worker exit before this
	// process has published its status. Release the lock after publication.
	publishing := flock.New(m.path(id, ".reap"))
	if err := publishing.Lock(); err != nil {
		return result{}, err
	}

	// Only a live foreground call may stop this process on cancellation.
	// Preserve the original hard stop across an early handoff. The job
	// manager's periodic expiry sweep alone could miss a short deadline.
	start := time.Now().UTC()
	processCtx := context.WithoutCancel(ctx)
	var stop context.CancelFunc
	hardDeadline := h.yieldAfter > 0 && h.limit == o.Timeout
	if hardDeadline {
		processCtx, stop = context.WithDeadline(processCtx, start.Add(h.limit))
	} else {
		processCtx, stop = context.WithCancel(processCtx)
	}
	cmd := exec.CommandContext(processCtx, name, args...)
	cmd.Dir, cmd.Env = o.Dir, o.Env
	cmd.Stdin = input
	cmd.Stdout, cmd.Stderr = log, log
	if o.QuoteArgs {
		quoteArgs(cmd)
	}
	setProcessGroup(cmd)
	release := func() {}
	cmd.Cancel = func() error {
		var err error
		release, err = stopProcessGroup(cmd, killGrace)
		return err
	}
	p, err := m.startManagedPipe(processCtx, cmd, log)
	if err != nil {
		stop()
		_ = publishing.Close()
		return result{}, err
	}
	j := jobMeta{ID: id, AgentSession: session.ID, Backend: "pipe", PID: p.pid, WindowsGroup: p.windowsGroup,
		Command: h.command, Title: cleanJobTitle(h.title), Cwd: o.Dir, Started: start}
	if h.limit > 0 {
		deadline := start.Add(h.limit)
		j.Deadline = &deadline
	}
	done := make(chan struct{})
	var exitCode int
	var timedOut bool
	m.trackPipe(&j, startedPipe{published: func() { _ = publishing.Close() }, wait: func() int {
		exitCode = p.wait()
		release()
		stop()
		timedOut = processCtx.Err() == context.DeadlineExceeded
		if timedOut {
			_ = os.WriteFile(m.path(id, ".expired"), []byte(FormatDuration(h.limit)+"\n"), 0600)
		}
		return exitCode
	}}, done)
	if err := m.save(j); err != nil {
		stop()
		<-done
		return result{}, fmt.Errorf("recording foreground job: %w", err)
	}
	handoff := h.background
	if !handoff {
		wait := o.Timeout
		if h.yieldAfter > 0 {
			wait = h.yieldAfter
		}
		timer := time.NewTimer(time.Until(start.Add(wait)))
		defer timer.Stop()
		select {
		case <-done:
		case <-ctx.Done():
		case <-timer.C:
			handoff = true
		}
	}
	if handoff && ctx.Err() == nil {
		readyDeadline := j.Deadline
		if hardDeadline {
			// The process timer also covers a stalled shell startup. Wait
			// for done so this reports a shell timeout, not a read error.
			readyDeadline = nil
		}
		if err := awaitJobReady(ctx, o.ready, done, readyDeadline); err != nil {
			stop()
			<-done
			return result{}, err
		}
		// The command may have finished while restoring the session.
		// Only immediate jobs always return a handle.
		select {
		case <-done:
			handoff = h.background
		default:
		}
		if handoff && ctx.Err() == nil {
			keep = true
			return result{job: &j}, nil
		}
	}
	stop()
	<-done
	out, err := foregroundLog(log, o.Max)
	return result{Output: out, ExitCode: exitCode, TimedOut: timedOut}, err
}

func startManagedCommand(cmd *exec.Cmd) (startedPipe, error) {
	if err := cmd.Start(); err != nil {
		return startedPipe{}, err
	}
	return startedPipe{pid: cmd.Process.Pid, wait: func() int {
		_ = cmd.Wait()
		return cmd.ProcessState.ExitCode()
	}}, nil
}

// The child owns its initial cursor or shell snapshot. Publish a handle
// only after it can safely observe subsequent writes or session closure.
// An early exit (including a validation failure) is recorded in the job.
func awaitJobReady(ctx context.Context, path string, done <-chan struct{}, deadline *time.Time) error {
	if path == "" {
		return nil
	}
	if deadline != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, *deadline)
		defer cancel()
	}
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := os.Stat(path); err == nil {
			return nil
		} else if !os.IsNotExist(err) {
			return err
		}
		// Closing a session during a stalled login removes the snapshot.
		if _, err := os.Stat(filepath.Dir(path)); err != nil {
			return fmt.Errorf("accessing job startup directory: %w", err)
		}
		select {
		case <-done:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// Use the same head/tail clipping as run, without reading a large job log
// into memory or spending the response time scanning its elided middle.
func foregroundLog(f *os.File, maxBytes int) (string, error) {
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	out := newCapWriter(maxBytes)
	size := info.Size()
	head := min(size, int64(out.half))
	if _, err := io.Copy(out, io.NewSectionReader(f, 0, head)); err != nil {
		return "", err
	}
	tail := min(size-head, int64(out.half))
	if _, err := io.Copy(out, io.NewSectionReader(f, size-tail, tail)); err != nil {
		return "", err
	}
	out.total = size
	return out.String(), nil
}
