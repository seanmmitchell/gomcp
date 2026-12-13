package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/gofrs/flock"
)

// A single pipe captures both streams, including process substitutions that
// finish just after the shell. Only a real handoff switches the destination
// from bounded foreground output to a persistent log.
type shellOutput struct {
	mu  sync.Mutex
	buf *capWriter
	log *os.File
}

func (w *shellOutput) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.log != nil {
		return w.log.Write(b)
	}
	return w.buf.Write(b)
}

func (w *shellOutput) promote(log *os.File) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	// Keep raw bytes across the switch, even in the middle of UTF-8.
	if _, err := io.WriteString(log, w.buf.raw()); err != nil {
		return err
	}
	w.buf, w.log = nil, log
	return nil
}

// Only the owner of the shell calls drain, either the foreground call or
// the job reaper. It waits for both the shell status and the output reader.
type yieldingShell struct {
	job          jobMeta
	output       shellOutput
	processCtx   context.Context
	stop         context.CancelFunc
	releaseGroup func()
	exited       chan struct{}
	result       result // complete after drain returns
	reader       *os.File
	copied       chan error
}

func (s *yieldingShell) drain(ctx context.Context) error {
	<-s.exited
	// Disarm process-group cancellation before releasing the timer on
	// normal completion. Intentionally detached children may still exist.
	defer s.stop()
	if s.releaseGroup != nil {
		defer s.releaseGroup()
	}
	// Match runCommand's WaitDelay for descendants that keep stdout open.
	timer := time.AfterFunc(killGrace+time.Second, func() { s.reader.Close() })
	defer timer.Stop()
	var err error
	select {
	case err = <-s.copied:
	case <-ctx.Done():
		s.stop()
		err = <-s.copied
	}
	s.result.TimedOut = s.processCtx.Err() == context.DeadlineExceeded
	if errors.Is(err, os.ErrClosed) {
		return nil
	}
	return err
}

func (h managedCommand) runForeground(ctx context.Context, o runOpts, name string, args ...string) (result, error) {
	if err := ctx.Err(); err != nil {
		return result{}, err
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return result{}, err
	}
	start := time.Now().UTC()
	deadline := start.Add(h.limit)
	// The hard limit follows the process, even with no running expiry sweep.
	processCtx, stop := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	p, err := h.start(processCtx, o, nil, writer, name, args...)
	writer.Close()
	if err != nil {
		stop()
		reader.Close()
		return result{}, err
	}

	session, _ := sessionFrom(ctx)
	s := &yieldingShell{
		job: jobMeta{AgentSession: session.ID, Backend: "pipe", PID: p.pid, WindowsGroup: p.windowsGroup,
			Command: h.command, Title: cleanJobTitle(h.title), Cwd: o.Dir, Started: start, Deadline: &deadline},
		output: shellOutput{buf: newCapWriter(o.Max)}, processCtx: processCtx, stop: stop, exited: make(chan struct{}),
		reader: reader, copied: make(chan error, 1), releaseGroup: p.releaseGroup,
	}
	go func() {
		_, err := io.Copy(&s.output, reader)
		reader.Close()
		s.copied <- err
	}()
	if h.yieldAfter > 0 {
		s.job.StartID, _ = processStartID(p.pid)
	}
	go func() {
		s.result.ExitCode = p.wait()
		close(s.exited)
	}()

	var yield <-chan time.Time
	if h.yieldAfter > 0 {
		timer := time.NewTimer(time.Until(start.Add(h.yieldAfter)))
		defer timer.Stop()
		yield = timer.C
	}
	select {
	case <-s.exited:
	case <-ctx.Done():
	case <-yield:
		// A stateful shell must finish reading its private restore files.
		// The process deadline also bounds a stalled startup.
		err = awaitJobReady(ctx, o.ready, s.exited, nil)
		select {
		case <-s.exited:
		default:
			if err == nil && ctx.Err() == nil {
				return h.jobs.publishShell(ctx, s)
			}
		}
	}
	if err != nil || ctx.Err() != nil {
		stop()
	}
	err = errors.Join(err, s.drain(ctx))
	s.result.Output = s.output.buf.String()
	return s.result, err
}

// Reserve an ID only after the initial wait. The log and reaper must both
// be ready before the metadata becomes visible to another client.
func (m *jobManager) publishShell(ctx context.Context, s *yieldingShell) (result, error) {
	j := &s.job
	id, err := m.allocate(j.AgentSession)
	if err != nil {
		s.stop()
		return result{}, errors.Join(err, s.drain(ctx))
	}
	j.ID = id
	publishing := flock.New(m.path(id, ".reap"))
	log, err := openManagedLog(m.path(id, ".log"))
	if err == nil {
		err = publishing.Lock()
	}
	if err == nil {
		err = s.output.promote(log)
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		s.stop()
		err = errors.Join(err, s.drain(ctx))
		if log != nil {
			log.Close()
		}
		_ = publishing.Close()
		m.removeFiles(id)
		return result{}, err
	}
	done := make(chan struct{})
	m.trackPipe(j, startedPipe{exited: s.exited, published: func() { _ = publishing.Close() }, wait: func() int {
		if err := errors.Join(s.drain(context.Background()), log.Close()); err != nil {
			_ = os.WriteFile(m.path(id, ".logerr"), []byte(err.Error()), 0600)
		}
		if s.result.TimedOut {
			_ = os.WriteFile(m.path(id, ".expired"), []byte(FormatDuration(j.limit())+"\n"), 0600)
		}
		return s.result.ExitCode
	}}, done)
	if err := m.save(*j); err != nil {
		s.stop()
		<-done
		m.removeFiles(id)
		return result{}, fmt.Errorf("recording background job: %w", err)
	}
	// Looking up unrelated tmux jobs can take seconds per server. Never
	// delay delivery of the published handle for retention housekeeping.
	go func() {
		prune, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		m.prune(prune)
	}()
	return result{job: j}, nil
}
