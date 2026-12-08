package tools

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestLinkRequest(t *testing.T) {
	// Over stdio there is no request: the context is left alone.
	base := context.Background()
	ctx, cancel := linkRequest(base)
	if ctx != base {
		t.Error("linkRequest without a request made a new context")
	}
	cancel()

	// Over HTTP the call ends with its request, also when the handler's
	// context is not cancelled with it (as the SDK's is not: gomcp leaves
	// PropagateRequestCancellation off).
	req, endReq := context.WithCancel(context.Background())
	ctx, cancel = linkRequest(context.WithoutCancel(WithRequest(req)))
	defer cancel()
	if ctx.Err() != nil {
		t.Fatal("the call ended before its request")
	}
	endReq()
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the call did not end with its request")
	}
	if !errors.Is(context.Cause(ctx), ErrClientGone) {
		t.Errorf("cause = %v, want %v", context.Cause(ctx), ErrClientGone)
	}

	// A call that ends first leaves the request alone.
	req, endReq = context.WithCancel(context.Background())
	defer endReq()
	ctx, cancel = linkRequest(WithRequest(req))
	cancel()
	if ctx.Err() == nil || req.Err() != nil {
		t.Errorf("after the call ended: call %v, request %v", ctx.Err(), req.Err())
	}
}
