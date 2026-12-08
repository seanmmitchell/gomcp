package tools

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"

	"github.com/gofrs/flock"
)

func handoffHelp(cfg Config) string {
	return fmt.Sprintf("Set background_on_timeout to continue a foreground command as a job at its timeout (default %t). "+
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
	limit      time.Duration
	background bool
	input      io.Reader // private request for a native tool worker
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
	log, err := os.OpenFile(m.path(id, ".log"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return result{}, err
	}
	defer log.Close()
	if err := ctx.Err(); err != nil {
		return result{}, err
	}
	// Another server can observe a short-lived worker exit before this
	// process has published its status. Release the lock after publication.
	publishing := flock.New(m.path(id, ".reap"))
	if err := publishing.Lock(); err != nil {
		return result{}, err
	}

	// Only a live foreground call may stop this process on cancellation.
	// After handoff the existing job manager owns it and enforces its expiry.
	processCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	cmd := exec.CommandContext(processCtx, name, args...)
	cmd.Dir, cmd.Env = o.Dir, o.Env
	cmd.Stdin = h.input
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
	start := time.Now().UTC()
	if err := cmd.Start(); err != nil {
		stop()
		_ = publishing.Close()
		return result{}, err
	}
	j := jobMeta{ID: id, AgentSession: session.ID, Backend: "pipe", PID: cmd.Process.Pid,
		Command: h.command, Cwd: o.Dir, Started: start}
	if h.limit > 0 {
		deadline := start.Add(h.limit)
		j.Deadline = &deadline
	}
	done := make(chan struct{})
	m.trackPipe(&j, startedPipe{published: func() { _ = publishing.Close() }, wait: func() int {
		_ = cmd.Wait()
		release()
		stop()
		return cmd.ProcessState.ExitCode()
	}}, done)
	if err := m.save(j); err != nil {
		stop()
		<-done
		return result{}, fmt.Errorf("recording foreground job: %w", err)
	}
	if h.background && ctx.Err() == nil {
		keep = true
		return result{job: &j}, nil
	}

	timer := time.NewTimer(time.Until(start.Add(o.Timeout)))
	defer timer.Stop()
	select {
	case <-done:
	case <-ctx.Done():
		stop()
		<-done
	case <-timer.C:
		// Prefer an already completed process or cancelled request when
		// the deadline races with either. Only a tool timeout detaches.
		select {
		case <-done:
		default:
			if ctx.Err() == nil {
				keep = true
				return result{job: &j}, nil
			}
			stop()
			<-done
		}
	}
	out, err := foregroundLog(log, o.Max)
	return result{Output: out, ExitCode: cmd.ProcessState.ExitCode()}, err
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
