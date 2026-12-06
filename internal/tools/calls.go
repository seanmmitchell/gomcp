package tools

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Calls tracks the tool calls in flight, so a server that is shutting down
// can cancel them (killing the commands they run) and wait until each has
// finished and been recorded in the audit log before it closes the store
// and exits. The zero value is not usable; use NewCalls. A nil *Calls
// tracks nothing.
type Calls struct {
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	stopped bool
	stopAt  time.Time // when Cancel was first called
	wg      sync.WaitGroup
}

// NewCalls returns a tracker for Config.Calls.
func NewCalls() *Calls {
	ctx, cancel := context.WithCancel(context.Background())
	return &Calls{ctx: ctx, cancel: cancel}
}

// errShutdown is the cause of the cancellation of calls on shutdown, and
// the error of calls that arrive after it.
var errShutdown = errors.New("gomcp is shutting down")

// begin registers a call. The returned context ends when ctx does or when
// Cancel is called (with cause errShutdown); done must be called once the
// call has been recorded. After Cancel, begin fails with errShutdown and
// the call must not run: a tool that ignores its context (write_file,
// edit_file) would otherwise still change the host during shutdown.
func (c *Calls) begin(ctx context.Context) (context.Context, func(), error) {
	if c == nil {
		return ctx, func() {}, nil
	}
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return ctx, func() {}, errShutdown
	}
	c.wg.Add(1)
	c.mu.Unlock()
	ctx, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(c.ctx, func() { cancel(errShutdown) })
	return ctx, func() {
		stop()
		cancel(nil)
		c.wg.Done()
	}, nil
}

// stoppedByShutdown reports whether ctx (from begin) was cancelled because
// the server is shutting down.
func stoppedByShutdown(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), errShutdown)
}

// Cancel cancels every call in flight and every later one.
func (c *Calls) Cancel() {
	if c == nil {
		return
	}
	c.mu.Lock()
	if !c.stopped {
		c.stopped, c.stopAt = true, time.Now()
	}
	c.mu.Unlock()
	c.cancel()
}

// Wait cancels the calls in flight and waits for them to return until
// timeout after the first Cancel, so time already spent shutting down (say,
// the HTTP server draining) counts against it. It reports whether they all
// returned.
func (c *Calls) Wait(timeout time.Duration) bool {
	if c == nil {
		return true
	}
	c.Cancel()
	c.mu.Lock()
	left := time.Until(c.stopAt.Add(timeout))
	c.mu.Unlock()
	done := make(chan struct{})
	go func() {
		c.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(max(left, 100*time.Millisecond)):
		return false
	}
}
