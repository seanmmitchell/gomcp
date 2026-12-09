package tools

import (
	"context"
	"errors"
)

// requestKey is the context key of the HTTP request a tool call came in on.
type requestKey struct{}

// WithRequest marks ctx as the context of the HTTP request that carries a
// tool call, so the call can end with the request (see linkRequest). The
// HTTP transport sets it on every request.
func WithRequest(ctx context.Context) context.Context {
	return context.WithValue(ctx, requestKey{}, ctx)
}

// ErrClientGone is the cause of the cancellation of a call whose HTTP
// request ended before it did.
var ErrClientGone = errors.New("the client closed the request")

// linkRequest returns a context that also ends when the HTTP request the
// call came in on ends: the client aborted it or went away, and the result
// can no longer be delivered. The MCP SDK does not cancel a call when its
// request ends, under any protocol version (gomcp leaves the SDK's
// PropagateRequestCancellation off, and it only covers newer versions), and
// a notifications/cancelled sent in another request of a stateless server
// cannot reach it, so without this a stopped call would run until its
// timeout. The SDK passes Value lookups through to the request's
// context. Over stdio there is no request: ctx is returned as is.
func linkRequest(ctx context.Context) (context.Context, context.CancelFunc) {
	req, ok := ctx.Value(requestKey{}).(context.Context)
	if !ok {
		return ctx, func() {}
	}
	ctx, cancel := context.WithCancelCause(ctx)
	stop := context.AfterFunc(req, func() { cancel(ErrClientGone) })
	return ctx, func() {
		stop()
		cancel(nil)
	}
}
