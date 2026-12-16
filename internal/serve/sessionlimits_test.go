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
	req := httptest.NewRequest(http.MethodPost, "http://localhost/mcp", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	return req
}

func TestSessionCallAdmission(t *testing.T) {
	const a, b = "s000000000001", "s000000000002"
	limits := &sessionCallLimits{max: 2, active: make(map[string]int)}
	twoA := map[string]int{a: 2}
	if !limits.reserve(twoA) {
		t.Fatal("two calls should fit")
	}
	if limits.reserve(map[string]int{a: 1}) || limits.reserve(map[string]int{a: 1, b: 1}) {
		t.Fatal("over-capacity reservation accepted")
	}
	twoB := map[string]int{b: 2}
	if !limits.reserve(twoB) {
		t.Fatal("rejected batch consumed slots for an unrelated session")
	}
	limits.releaseRemaining(twoA)
	limits.releaseRemaining(twoB)
	if !limits.reserve(map[string]int{a: 2}) {
		t.Fatal("slots still occupied after request cleanup")
	}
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
	// Let the request reach the SDK's loopback check even with a Host allow-list.
	h, err := Handler(newServer(t), HTTPOptions{Token: token, Stateful: true, MaxConnectionsPerSession: 1, AllowedHosts: []string{"example.com"}})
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
	var handled atomic.Int32
	s.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "tools/call" || method == "ping" {
				handled.Add(1)
			}
			return next(ctx, method, req)
		}
	})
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
	call := sessionTestCall(2, session)
	const currentVersion = "2026-07-28"
	withMeta := func(version string) string {
		meta := fmt.Sprintf(`"_meta":{%q:%q,%q:{"name":"client","version":"1"},%q:{}},"name":`,
			mcp.MetaKeyProtocolVersion, version, mcp.MetaKeyClientInfo, mcp.MetaKeyClientCapabilities)
		return strings.Replace(call, `"name":`, meta, 1)
	}
	// This batch has a sessionless tool, an administrative method and a
	// call in a different session before the member that exhausts capacity.
	batch := "[" + strings.Join([]string{
		sessionTestCall(3, ""), `{"jsonrpc":"2.0","id":4,"method":"ping"}`,
		sessionTestCall(5, "s000000000002"), call,
	}, ",") + "]"
	badBatch := "[" + call + `,{"jsonrpc":"2.0","id":3,"method":"unknown/method"}]`
	for _, tc := range []struct {
		name, body, version, header, value string
		sdkStatus                          int
		beforeRead                         bool
	}{
		{"invalid Accept", call, "", "Accept", "text/plain", 400, true},
		{"unsupported version", call, "2024-01-01", "", "", 400, true},
		{"version metadata mismatch", withMeta("2025-06-18"), currentVersion, "", "", 400, false},
		{"method header mismatch", withMeta(currentVersion), currentVersion, "Mcp-Method", "ping", 400, false},
		{"last event ID on POST", call, "2025-03-26", "Last-Event-ID", "1", 400, false},
		{"unknown method in batch", badBatch, "2025-03-26", "", "", 400, false},
		{"valid legacy call", call, "2025-03-26", "", "", 200, false},
		{"valid current call", withMeta(currentVersion), currentVersion, "", "", 200, false},
		{"mixed batch", batch, "2025-03-26", "", "", 200, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			send := func(h http.Handler) *httptest.ResponseRecorder {
				req := sessionTestRequest(tc.body)
				req.Header.Set("Mcp-Protocol-Version", tc.version)
				if tc.version == currentVersion {
					req.Header.Set("Mcp-Method", "tools/call")
					req.Header.Set("Mcp-Name", "echo")
				}
				if tc.header != "" {
					req.Header.Set(tc.header, tc.value)
				}
				body := &countedSessionBody{Reader: req.Body}
				req.Body = body
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				if tc.beforeRead && body.reads != 0 {
					t.Errorf("body was read %d times before header rejection", body.reads)
				}
				return w
			}
			want := send(sdk)
			if want.Code != tc.sdkStatus {
				t.Fatalf("SDK returned HTTP %d, want %d: %s", want.Code, tc.sdkStatus, want.Body)
			}
			before := handled.Load()
			got := send(limited)
			if handled.Load() != before {
				t.Errorf("limited handler dispatched %d rejected batch members", handled.Load()-before)
			}
			if want.Code == http.StatusOK {
				const refused = "too many concurrent calls for this session\n"
				headers := got.Result().Header
				if got.Code != http.StatusTooManyRequests || got.Body.String() != refused || headers.Get("Content-Type") != "text/plain; charset=utf-8" {
					t.Errorf("expected one plain-text 429; got HTTP %d, %s, %q", got.Code, headers.Get("Content-Type"), got.Body)
				}
				for _, key := range []string{"Cache-Control", "Connection", "X-Accel-Buffering"} {
					if value := headers.Get(key); value != "" {
						t.Errorf("429 includes stream header %s=%q", key, value)
					}
				}
				if got.Flushed {
					t.Error("429 flushed the rejected response stream")
				}
			} else if got.Code != want.Code || got.Body.String() != want.Body.String() || got.Header().Get("Content-Type") != want.Header().Get("Content-Type") {
				t.Errorf("limited HTTP %d %q; SDK HTTP %d %q", got.Code, got.Body, want.Code, want.Body)
			}
		})
	}
}
