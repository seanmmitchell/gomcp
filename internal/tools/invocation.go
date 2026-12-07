package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// Invocation carries one already validated tools/call across a private pipe.
// Identity comes from the accepting transport, separately from tool arguments.
type Invocation struct {
	Tool                    string
	Arguments               json.RawMessage
	Client, Session, Remote string
}

// Executor keeps one registry for concurrent calls, including the input
// handles of pipe jobs and the locks used to merge session shell state.
type Executor struct{ r *registry }

func NewExecutor(cfg Config) *Executor {
	r := newRegistry(nil, cfg)
	r.execute = make(map[string]func(context.Context, Invocation) (string, error))
	r.addAll()
	return &Executor{r}
}
func (e *Executor) Run(ctx context.Context, call Invocation) (string, error) {
	fn, ok := e.r.execute[call.Tool]
	if !ok {
		return "", fmt.Errorf("tool %q is disabled or unknown", call.Tool)
	}
	return fn(ctx, call)
}

// DrainJobs waits until pipe jobs owned by a disconnected transport have
// published their exit codes. Their original deadlines still apply.
func (e *Executor) DrainJobs(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		m := e.r.jobs
		m.mu.Lock()
		n := len(m.pipes)
		m.mu.Unlock()
		if n == 0 {
			return
		}
		m.expire(ctx)
		select {
		case <-tick.C:
		case <-ctx.Done():
			return
		}
	}
}
