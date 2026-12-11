package serve

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func sessionTestCall(id int, session string) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"echo","arguments":{"session":%q}}}`, id, session)
}

func sessionTestRequest(body string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	return req
}

func TestSessionCallAdmission(t *testing.T) {
	const a, b = "s000000000001", "s000000000002"
	entered := make(chan struct{})
	h := limitSessionCalls(2, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Hold") != "" {
			close(entered)
			<-r.Context().Done()
		}
		w.WriteHeader(http.StatusOK)
	}))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Fill both slots for session a. Requests for unrelated sessions can proceed.
	first := sessionTestRequest("[" + sessionTestCall(1, a) + "," + sessionTestCall(2, a) + "]").WithContext(ctx)
	first.Header.Set("Hold", "1")
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(httptest.NewRecorder(), first)
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first call did not start")
	}

	check := func(body string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, sessionTestRequest(body))
		if w.Code != want {
			t.Errorf("status %d, want %d for %s", w.Code, want, body)
		}
	}
	batch := func(calls ...string) string { return "[" + strings.Join(calls, ",") + "]" }
	twoA := batch(sessionTestCall(2, a), sessionTestCall(3, a))
	check(sessionTestCall(2, a), http.StatusTooManyRequests)
	check(twoA, http.StatusTooManyRequests)
	check(batch(sessionTestCall(1, b), sessionTestCall(2, a), sessionTestCall(3, a)), http.StatusTooManyRequests)
	check(batch(sessionTestCall(1, b), sessionTestCall(2, b)), http.StatusOK)
	check(sessionTestCall(1, ""), http.StatusOK)
	check(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, http.StatusOK)

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled call did not end")
	}
	check(twoA, http.StatusOK)
}

func TestHandlerSessionCallAdmission(t *testing.T) {
	const session = "s000000000001"
	body := "[" + sessionTestCall(1, session) + "," + sessionTestCall(2, session) + "]"
	for _, tc := range []struct {
		name       string
		stateful   bool
		limit      int
		authorized bool
		version    string
		status     int
		calls      int32
	}{
		{"stateful limit", true, 1, true, "2025-03-26", 429, 0},
		{"stateful capacity", true, 2, true, "2025-03-26", 200, 2},
		{"stateless", false, 1, true, "2025-03-26", 200, 2},
		{"requires bearer token", true, 1, false, "2025-03-26", 401, 0},
		{"protocol rejects batches", true, 1, true, "2025-06-18", 400, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			s := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v1"}, nil)
			type input struct {
				Session string `json:"session"`
			}
			mcp.AddTool(s, &mcp.Tool{Name: "echo"}, func(context.Context, *mcp.CallToolRequest, input) (*mcp.CallToolResult, any, error) {
				calls.Add(1)
				return &mcp.CallToolResult{}, nil, nil
			})
			h, err := Handler(s, HTTPOptions{Token: token, Stateful: tc.stateful, MaxConnectionsPerSession: tc.limit})
			if err != nil {
				t.Fatal(err)
			}
			req := sessionTestRequest(body)
			req.Header.Set("Mcp-Protocol-Version", tc.version)
			if !tc.authorized {
				req.Header.Del("Authorization")
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != tc.status || calls.Load() != tc.calls {
				t.Errorf("HTTP %d, %d calls; want %d, %d: %s", w.Code, calls.Load(), tc.status, tc.calls, w.Body)
			}
		})
	}
}

func TestSessionLimitPreservesLoopbackHostCheck(t *testing.T) {
	h, err := Handler(newServer(t), HTTPOptions{Token: token, Stateful: true, MaxConnectionsPerSession: 1})
	if err != nil {
		t.Fatal(err)
	}
	const session = "s000000000001"
	req := sessionTestRequest("[" + sessionTestCall(1, session) + "," + sessionTestCall(2, session) + "]")
	req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}))
	req.Host = "example.com"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Errorf("HTTP %d for a non-loopback Host, want 403", w.Code)
	}
}

type countedSessionBody struct {
	io.Reader
	closed int
}

func (b *countedSessionBody) Close() error {
	b.closed++
	return nil
}

func TestSessionAdmissionBody(t *testing.T) {
	h := limitSessionCalls(1, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil || n != mcp.DefaultMaxRequestBodyBytes {
			t.Errorf("downstream read %d bytes: %v", n, err)
		}
		r.Body.Close()
	}))
	for _, n := range []int{mcp.DefaultMaxRequestBodyBytes, mcp.DefaultMaxRequestBodyBytes + 1} {
		req := sessionTestRequest("")
		req.ContentLength = -1
		body := &countedSessionBody{Reader: strings.NewReader(strings.Repeat(" ", n))}
		req.Body = body
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		want := http.StatusOK
		if n > mcp.DefaultMaxRequestBodyBytes {
			want = http.StatusRequestEntityTooLarge
		}
		if w.Code != want || body.closed != 1 {
			t.Errorf("%d bytes: HTTP %d, %d closes; want %d and one close", n, w.Code, body.closed, want)
		}
	}
}
