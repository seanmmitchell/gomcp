package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/gofrs/flock"
)

// A single pipe captures both streams, including process substitutions that
// finish just after the shell. Only a real handoff switches the destination
// from bounded foreground output to a persistent log.
type shellOutput struct {
	mu      sync.Mutex
	buf     *capWriter
	log     *os.File
	partial int64 // current offset while the clipped suffix still lacks an LF
}

func (w *shellOutput) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.log != nil {
		if w.partial > 0 {
			if i := bytes.IndexByte(b, '\n'); i >= 0 {
				// Publish the boundary before the newline becomes visible.
				// A reader may resume anywhere inside this line, including
				// well beyond the initial buffer. Missing proof makes it
				// skip the first fragment of its window conservatively.
				end := w.partial + int64(i+1)
				_ = writeAtomic(w.log.Name()+".gap", []byte(strconv.FormatInt(end, 10)))
				w.partial = 0
			} else {
				w.partial += int64(len(b))
			}
		}
		return w.log.Write(b)
	}
	return w.buf.Write(b)
}

// outputGap describes the lines interrupted by foreground elision, including
// the display marker itself. Offsets refer to the retained log. A suffix
// cut mid-line remains unsearchable through its next newline.
type outputGap struct {
	Start   int64 `json:"start"`
	End     int64 `json:"end"`
	Partial bool  `json:"partial,omitempty"`
}

func (w *shellOutput) promote(log *os.File, j *jobMeta) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	// Keep raw bytes across the switch, even in the middle of UTF-8.
	b := w.buf
	raw := b.raw()
	if len(b.tail) > b.tailMax {
		// Do not infer gaps by searching command output for marker text.
		tailStart := len(b.tail) - len(b.head)
		gap := &outputGap{Start: int64(bytes.LastIndexByte(b.head, '\n') + 1), End: int64(len(raw) - len(b.head))}
		if b.tail[tailStart-1] != '\n' {
			n := bytes.IndexByte(b.tail[tailStart:], '\n')
			if n < 0 {
				gap.End, gap.Partial = int64(len(raw)), true
				w.partial = gap.End
			} else {
				gap.End += int64(n + 1)
			}
		}
		j.Gap = gap
	}
	if _, err := io.WriteString(log, raw); err != nil {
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

func (s *yieldingShell) drain(ctx context.Context, owner *jobManager) error {
	<-s.exited
	// Disarm process-group cancellation before releasing the timer on
	// normal completion. Intentionally detached children may still exist.
	defer s.stop()
	if s.releaseGroup != nil {
		defer s.releaseGroup()
	}
	defer func() { s.result.TimedOut = s.processCtx.Err() == context.DeadlineExceeded }()
	// Foreground calls bound the final read just like runCommand. A published
	// job has already returned its handle. Keep its output and process group
	// until EOF or the job deadline, even if the shell itself has exited.
	if owner != nil {
		select {
		case err := <-s.copied:
			return err
		default:
		}
		release := owner.recordDrain(s.processCtx, s.job)
		defer release()
		select {
		case err := <-s.copied:
			return err
		case <-s.processCtx.Done():
			// Allow a final grace period after termination in case a
			// writer outside the process group still holds the pipe.
		}
	}
	timer := time.AfterFunc(killGrace+time.Second, func() { s.reader.Close() })
	defer timer.Stop()
	var err error
	select {
	case err = <-s.copied:
	case <-ctx.Done():
		s.stop()
		err = <-s.copied
	}
	if errors.Is(err, os.ErrClosed) {
		if owner != nil {
			return errors.New("output pipe still open after job termination")
		}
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
	// Keep Stop connected through launch, registration and metadata I/O.
	// Only the rename itself competes with Stop for ownership. A failed
	// rename leaves Stop active during the retry delay.
	var handoff sync.Mutex
	published := false
	unlink := context.AfterFunc(ctx, func() {
		handoff.Lock()
		defer handoff.Unlock()
		if !published {
			stop()
		}
	})
	defer unlink()
	publish := func(from, to string) error {
		handoff.Lock()
		defer handoff.Unlock()
		if err := ctx.Err(); err != nil {
			return err
		}
		err := os.Rename(from, to)
		published = err == nil
		return err
	}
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
		s.result.ExitCode, s.result.signal = p.wait()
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
				return h.jobs.publishShell(ctx, s, publish)
			}
		}
	}
	if err != nil || ctx.Err() != nil {
		stop()
	}
	err = errors.Join(err, s.drain(ctx, nil))
	s.result.Output = s.output.buf.String()
	return s.result, err
}

// A peer may signal inherited writers while the reaper holds .reap. If
// ownership cannot be established, keep the conservative finishing state.
func (m *jobManager) recordDrain(ctx context.Context, j jobMeta) func() {
	path := m.path(j.ID, ".drain")
	if proof := drainIdentity(ctx, j); len(proof) != 0 && writeAtomicContext(ctx, path, proof) == nil {
		return func() { _ = os.Remove(path) }
	}
	return func() {}
}

// Reserve an ID only after the initial wait. The log and reaper must both
// be ready before the metadata becomes visible to another client.
func (m *jobManager) publishShell(ctx context.Context, s *yieldingShell, publish func(string, string) error) (result, error) {
	j := &s.job
	id, err := m.allocate(j.AgentSession)
	if err != nil {
		s.stop()
		return result{}, errors.Join(err, s.drain(ctx, nil))
	}
	j.ID = id
	publishing := flock.New(m.path(id, ".reap"))
	log, err := openManagedLog(m.path(id, ".log"))
	if err == nil {
		err = publishing.Lock()
	}
	if err == nil {
		err = s.output.promote(log, j)
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		s.stop()
		err = errors.Join(err, s.drain(ctx, nil))
		if log != nil {
			log.Close()
		}
		_ = publishing.Close()
		m.removeFiles(id)
		return result{}, err
	}
	done := make(chan struct{})
	m.trackPipe(j, startedPipe{exited: s.exited, published: func() { _ = publishing.Close() }, wait: func() (int, int) {
		if err := errors.Join(s.drain(context.Background(), m), log.Close()); err != nil {
			_ = os.WriteFile(m.path(id, ".logerr"), []byte(err.Error()), 0600)
		}
		if s.result.TimedOut {
			_ = os.WriteFile(m.path(id, ".expired"), []byte(FormatDuration(j.limit())+"\n"), 0600)
		}
		return s.result.ExitCode, s.result.signal
	}}, done)
	if err := m.saveWith(ctx, *j, publish); err != nil {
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
