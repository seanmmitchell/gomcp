package serve

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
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
	h := limitSessionCalls(newServer(t), 2, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		r.Body.Close()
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
	reads, closed int
}

func (b *countedSessionBody) Read(p []byte) (int, error) {
	b.reads++
	return b.Reader.Read(p)
}

func (b *countedSessionBody) Close() error {
	b.closed++
	return nil
}

func TestSessionAdmissionBody(t *testing.T) {
	h, err := Handler(newServer(t), HTTPOptions{Token: token, Stateful: true, MaxConnectionsPerSession: 1})
	if err != nil {
		t.Fatal(err)
	}
	const list = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	for _, n := range []int{mcp.DefaultMaxRequestBodyBytes, mcp.DefaultMaxRequestBodyBytes + 1} {
		req := sessionTestRequest("")
		req.ContentLength = -1
		body := &countedSessionBody{Reader: strings.NewReader(list + strings.Repeat(" ", n-len(list)))}
		req.Body = body
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		want := http.StatusOK
		if n > mcp.DefaultMaxRequestBodyBytes {
			want = http.StatusRequestEntityTooLarge
		}
		if want == http.StatusOK && !strings.Contains(w.Body.String(), `"tools":`) {
			t.Error("exact-limit request did not return the tool catalog")
		}
		if w.Code != want || body.closed != 1 {
			t.Errorf("%d bytes: HTTP %d, %d closes; want %d and one close", n, w.Code, body.closed, want)
		}
	}
	body := &countedSessionBody{Reader: iotest.ErrReader(io.ErrUnexpectedEOF)}
	req := sessionTestRequest("")
	req.Body = body
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || body.closed != 1 {
		t.Errorf("body read error: HTTP %d, %d closes; want 400 and one close", w.Code, body.closed)
	}
}

func TestSessionBatchReleasesCompletedCall(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
		wantError    bool
	}{
		{"echo", `"name":"echo"`, false},
		{"unknown tool", `"name":"unknown_tool"`, true},
		{"invalid tool name type", `"name":3`, true},
		{"invalid metadata type", `"name":"echo","_meta":3`, true},
	} {
		t.Run(tc.name, func(t *testing.T) { testSessionBatchCompletion(t, tc.fields, tc.wantError) })
	}
}

func testSessionBatchCompletion(t *testing.T, fastFields string, wantError bool) {
	t.Helper()
	const fast, held = "s000000000001", "s000000000002"
	release := make(chan struct{})
	s := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v1"}, nil)
	type input struct {
		Session string `json:"session"`
	}
	mcp.AddTool(s, &mcp.Tool{Name: "echo"}, func(_ context.Context, req *mcp.CallToolRequest, in input) (*mcp.CallToolResult, any, error) {
		if in.Session == held && req.GetID().Raw() == int64(2) {
			<-release
		}
		return &mcp.CallToolResult{}, nil, nil
	})
	h, err := Handler(s, HTTPOptions{Token: token, Stateful: true, MaxConnectionsPerSession: 1})
	if err != nil {
		t.Fatal(err)
	}
	// Two HTTP handlers on the same SDK server have independent limits.
	other, err := Handler(s, HTTPOptions{Token: token, Stateful: true, MaxConnectionsPerSession: 1})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h)
	defer ts.Close()
	defer close(release)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// An SSE response carries each completed call even while the rest of
	// the batch is running. Wait for the fast member's response first.
	firstCall := strings.Replace(sessionTestCall(1, fast), `"name":"echo"`, fastFields, 1)
	body := "[" + firstCall + "," + sessionTestCall(2, held) + "]"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header = sessionTestRequest("").Header
	res, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("batch status = %d", res.StatusCode)
	}
	scanner := bufio.NewScanner(res.Body)
	for scanner.Scan() && !strings.HasPrefix(scanner.Text(), "data:") {
	}
	if !strings.Contains(scanner.Text(), `"id":1`) {
		t.Fatalf("missing result for fast call: %q (error %v)", scanner.Text(), scanner.Err())
	}

	if strings.Contains(scanner.Text(), `"error"`) != wantError {
		t.Fatalf("expected SDK error = %t, got %q", wantError, scanner.Text())
	}
	w := httptest.NewRecorder()
	other.ServeHTTP(w, sessionTestRequest(sessionTestCall(3, held)).WithContext(ctx))
	if w.Code != http.StatusOK {
		t.Errorf("independent handler: HTTP %d, want 200", w.Code)
	}
	for session, want := range map[string]int{fast: http.StatusOK, held: http.StatusTooManyRequests} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, sessionTestRequest(sessionTestCall(3, session)).WithContext(ctx))
		if w.Code != want {
			t.Errorf("session %s: HTTP %d, want %d", session, w.Code, want)
		}
	}
}

func TestSessionCompletionAfterRequestEnd(t *testing.T) {
	const session = "s000000000001"
	limits := &sessionCallLimits{max: 1, active: make(map[string]int)}
	ended := map[string]int{session: 1}
	if !limits.reserve(ended) {
		t.Fatal("first reservation refused")
	}
	limits.releaseRemaining(ended)
	current := map[string]int{session: 1}
	if !limits.reserve(current) {
		t.Fatal("request cleanup left its slot occupied")
	}
	// A cancelled call can return after another request has taken its slot.
	limits.releaseCompleted(ended, session)
	if limits.reserve(map[string]int{session: 1}) {
		t.Fatal("late completion freed the current request's slot")
	}
	limits.releaseCompleted(current, session)
	limits.releaseRemaining(current)
	if len(limits.active) != 0 {
		t.Fatalf("completed session counts: %v", limits.active)
	}
}

func TestSessionLimitPreservesSDKHeaderErrors(t *testing.T) {
	const session = "s000000000001"
	started, release := make(chan struct{}), make(chan struct{})
	s := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v1"}, nil)
	type input struct {
		Session string `json:"session"`
	}
	mcp.AddTool(s, &mcp.Tool{Name: "echo"}, func(_ context.Context, req *mcp.CallToolRequest, _ input) (*mcp.CallToolResult, any, error) {
		if req.GetID().Raw() == int64(1) {
			close(started)
			<-release
		}
		return &mcp.CallToolResult{}, nil, nil
	})
	limited, err := Handler(s, HTTPOptions{Token: token, Stateful: true, MaxConnectionsPerSession: 1})
	if err != nil {
		t.Fatal(err)
	}
	sdk := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{Stateless: true})
	done := make(chan struct{})
	go func() {
		defer close(done)
		limited.ServeHTTP(httptest.NewRecorder(), sessionTestRequest(sessionTestCall(1, session)))
	}()
	defer func() {
		close(release)
		<-done
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first tool call did not occupy the only slot")
	}
	for _, tc := range []struct{ header, value string }{
		{"Accept", "text/plain"},
		{"Mcp-Protocol-Version", "2024-01-01"},
	} {
		t.Run(tc.header, func(t *testing.T) {
			send := func(h http.Handler) *httptest.ResponseRecorder {
				req := sessionTestRequest(sessionTestCall(2, session))
				req.Header.Set(tc.header, tc.value)
				body := &countedSessionBody{Reader: req.Body}
				req.Body = body
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				if body.reads != 0 {
					t.Errorf("body was read %d times before rejecting %s", body.reads, tc.header)
				}
				return w
			}
			want := send(sdk)
			got := send(limited)
			if want.Code != http.StatusBadRequest || got.Code != want.Code || got.Body.String() != want.Body.String() {
				t.Errorf("limited HTTP %d %q; SDK HTTP %d %q", got.Code, got.Body, want.Code, want.Body)
			}
		})
	}
}
