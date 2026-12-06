package tools

import (
	"context"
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

// begin registers a call. The returned context ends when ctx does or when
// Cancel is called; done must be called once the call has been recorded.
func (c *Calls) begin(ctx context.Context) (context.Context, func()) {
	if c == nil {
		return ctx, func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		cancel() // shutting down: the call fails at once
		return ctx, func() {}
	}
	c.wg.Add(1)
	c.mu.Unlock()
	stop := context.AfterFunc(c.ctx, cancel)
	return ctx, func() {
		stop()
		cancel()
		c.wg.Done()
	}
}

// stopping reports whether Cancel has been called.
func (c *Calls) stopping() bool {
	return c != nil && c.ctx.Err() != nil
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
