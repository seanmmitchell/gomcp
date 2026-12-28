package serve

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/seanmmitchell/gomcp/internal/tools"
)

const token = "s3cret-token"

func newServer(t *testing.T) *mcp.Server { return newAuditedServer(t, nil) }

func newAuditedServer(t *testing.T, a tools.Audit) *mcp.Server {
	t.Helper()
	s := mcp.NewServer(&mcp.Implementation{Name: "gomcp-test", Version: "test"}, &mcp.ServerOptions{Instructions: "test host"})
	if _, err := tools.Register(s, tools.Config{Audit: a, Transport: "http", DataDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	return s
}

// recorder keeps audit records in memory.
type recorder struct {
	mu   sync.Mutex
	recs []tools.CallRecord
}

func (r *recorder) Record(_ context.Context, c tools.CallRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recs = append(r.recs, c)
	return nil
}

func (r *recorder) Query(context.Context, tools.AuditQuery) ([]tools.CallRecord, error) {
	return nil, nil
}

// withToken adds the bearer header to every request.
type withToken struct {
	token string
	next  http.RoundTripper
}

func (w withToken) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+w.token)
	r.Header.Set(tools.RemoteHeader, "203.0.113.66:1") // must be overwritten
	return w.next.RoundTrip(r)
}

func status(t *testing.T, req *http.Request) int {
	t.Helper()
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	return res.StatusCode
}

func TestHandlerAuth(t *testing.T) {
	if _, err := Handler(newServer(t), HTTPOptions{}); err == nil {
		t.Fatal("a handler without a token was created")
	}
	rec := &recorder{}
	h, err := Handler(newAuditedServer(t, rec), HTTPOptions{Token: token})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h)
	defer ts.Close()

	body := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	for name, auth := range map[string]string{
		"none":     "",
		"wrong":    "Bearer nope",
		"basic":    "Basic " + token,
		"prefix":   "Bearer " + token[:4],
		"no space": "Bearer" + token,
	} {
		req, _ := http.NewRequest("POST", ts.URL+"/mcp", strings.NewReader(body))
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		if got := status(t, req); got != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", name, got)
		}
	}
	req, _ := http.NewRequest("GET", ts.URL+"/healthz", nil)
	if got := status(t, req); got != http.StatusOK {
		t.Errorf("healthz: status %d", got)
	}

	// A real client with the token lists and calls tools.
	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "test"}, nil)
	cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   ts.URL + "/mcp",
		HTTPClient: &http.Client{Transport: withToken{token, http.DefaultTransport}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if got := cs.InitializeResult().Instructions; got != "test host" {
		t.Errorf("instructions = %q", got)
	}
	list, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Tools) != len(tools.Names)-3 { // all but the session tools of stateful mode
		t.Errorf("%d tools over HTTP, want %d", len(list.Tools), len(tools.Names)-3)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "guest_health"})
	if err != nil || res.IsError {
		t.Fatalf("guest_health over HTTP: %v %+v", err, res)
	}
	if text := res.Content[0].(*mcp.TextContent).Text; !strings.HasPrefix(text, "status:") {
		t.Errorf("guest_health = %q", text)
	}
	// Unknown tools can fail at protocol level, unlike an ordinary tool
	// error. Both calls must have the transport's real client address.
	if _, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "missing_tool"}); err == nil {
		t.Fatal("unknown tool succeeded over HTTP")
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.recs) != 2 || rec.recs[0].Tool != "guest_health" ||
		rec.recs[1].Tool != "missing_tool" || rec.recs[1].Error != "unknown tool" {
		t.Fatalf("HTTP audit records = %+v", rec.recs)
	}
	for _, r := range rec.recs {
		if r.Transport != "http" || !strings.HasPrefix(r.Remote, "127.0.0.1:") {
			t.Errorf("audit record = %+v", r)
		}
	}
}

func TestAllowedHosts(t *testing.T) {
	h, err := Handler(newServer(t), HTTPOptions{Token: token, AllowedHosts: []string{"kali-vm", "10.0.0.5"}})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h)
	defer ts.Close()
	for host, want := range map[string]int{
		"kali-vm:8765":  http.StatusOK,
		"KALI-VM":       http.StatusOK,
		"10.0.0.5:8765": http.StatusOK,
		"evil.example":  http.StatusForbidden,
	} {
		req, _ := http.NewRequest("GET", ts.URL+"/healthz", nil)
		req.Host = host
		if got := status(t, req); got != want {
			t.Errorf("Host %s: status %d, want %d", host, got, want)
		}
	}
}

func TestAllowedHostsWithPort(t *testing.T) {
	// Entries written like the listen address: the port is ignored.
	h, err := Handler(newServer(t), HTTPOptions{Token: token, AllowedHosts: []string{"mcp-host:8765", "[::1]:8765", "[fe80::1]"}})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h)
	defer ts.Close()
	for host, want := range map[string]int{
		"mcp-host:8765":   http.StatusOK,
		"mcp-host":        http.StatusOK,
		"[::1]:8765":      http.StatusOK,
		"[fe80::1]:80":    http.StatusOK,
		"other-host:8765": http.StatusForbidden,
	} {
		req, _ := http.NewRequest("GET", ts.URL+"/healthz", nil)
		req.Host = host
		if got := status(t, req); got != want {
			t.Errorf("Host %s: status %d, want %d", host, got, want)
		}
	}
}

// Request uploads have a deadline. A tool may take much longer to respond.
func TestHTTPServerTimeouts(t *testing.T) {
	for _, tc := range []struct {
		timeout, wantRead, wantHeader time.Duration
	}{
		{0, 5 * time.Minute, 10 * time.Second},
		{3 * time.Second, 3 * time.Second, 3 * time.Second},
		{30 * time.Second, 30 * time.Second, 10 * time.Second},
	} {
		srv := newHTTPServer(http.NotFoundHandler(), tc.timeout)
		if srv.ReadTimeout != tc.wantRead || srv.ReadHeaderTimeout != tc.wantHeader || srv.WriteTimeout != 0 {
			t.Errorf("configured %v: read %v, header %v, write %v; want %v, %v, 0", tc.timeout,
				srv.ReadTimeout, srv.ReadHeaderTimeout, srv.WriteTimeout, tc.wantRead, tc.wantHeader)
		}
	}
}

func TestHTTPResponseAfterReadTimeout(t *testing.T) {
	for _, proto := range []int{1, 2} {
		t.Run("HTTP"+strconv.Itoa(proto), func(t *testing.T) {
			const readTimeout = 500 * time.Millisecond
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, err := io.ReadAll(r.Body)
				if err != nil || string(b) != "request" {
					http.Error(w, "incomplete body", http.StatusBadRequest)
					return
				}
				// Simulate work continuing after the request upload is complete.
				time.Sleep(2 * readTimeout)
				io.WriteString(w, "finished")
			})
			ts := httptest.NewUnstartedServer(handler)
			ts.Config = newHTTPServer(handler, readTimeout)
			ts.EnableHTTP2 = proto == 2
			ts.StartTLS()
			defer ts.Close()
			client := ts.Client()
			client.Timeout = 10 * time.Second
			res, err := client.Post(ts.URL, "text/plain", strings.NewReader("request"))
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			b, err := io.ReadAll(res.Body)
			if err != nil || res.ProtoMajor != proto || res.StatusCode != http.StatusOK || string(b) != "finished" {
				t.Fatalf("got %s %s, body %q, error %v", res.Proto, res.Status, b, err)
			}
		})
	}
}

func TestListenerWarning(t *testing.T) {
	// HTTP accepts an omitted logger.
	HTTPOptions{}.warnPlaintext(net.ParseIP("192.0.2.10"))
	for _, tc := range []struct {
		addr, cert string
		warn       bool
	}{
		{"127.0.0.1", "", false}, {"::1", "", false}, {"192.0.2.10", "", true}, {"::", "", true}, {"0.0.0.0", "", true}, {"192.0.2.10", "cert.pem", false},
	} {
		var log strings.Builder
		o := HTTPOptions{Logger: slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelWarn})), TLSCert: tc.cert}
		o.warnPlaintext(net.ParseIP(tc.addr))
		if strings.Contains(log.String(), "unencrypted") != tc.warn {
			t.Errorf("%+v: %q", tc, log.String())
		}
	}
}

func TestHTTPShutdown(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- HTTP(ctx, newServer(t), HTTPOptions{Addr: addr, Token: token, MaxConnections: 1}) }()

	// Keep the health check connection idle and verify that it uses the
	// listener's only slot before shutting down.
	client := &http.Client{Transport: &http.Transport{}, Timeout: 5 * time.Second}
	defer client.CloseIdleConnections()
	url := "http://" + addr + "/healthz"
	deadline := time.Now().Add(5 * time.Second)
	for {
		res, err := client.Get(url)
		if err == nil {
			_, err = io.Copy(io.Discard, res.Body)
			res.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("server did not start:", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	other := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second}
	if res, err := other.Get(url); err == nil {
		res.Body.Close()
		t.Fatal("second HTTP connection accepted while the first was idle")
	}
	client.CloseIdleConnections()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("server did not shut down")
	}
}

// notifier passes each audit record on.
type notifier chan tools.CallRecord

func (n notifier) Record(_ context.Context, c tools.CallRecord) error {
	n <- c
	return nil
}

func (notifier) Query(context.Context, tools.AuditQuery) ([]tools.CallRecord, error) {
	return nil, nil
}

func TestHTTPCallEndsWithRequest(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil && runtime.GOOS == "windows" {
		t.Skip("needs bash")
	}
	// "" is the client's default, the newest protocol version.
	for _, tc := range []struct{ name, version string }{{"2025-06-18", "2025-06-18"}, {"default", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			recs := make(notifier, 10)
			h, err := Handler(newAuditedServer(t, recs), HTTPOptions{Token: token})
			if err != nil {
				t.Fatal(err)
			}
			ts := httptest.NewServer(h)
			defer ts.Close()
			ctx := context.Background()
			client := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "test"}, nil)
			cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{
				Endpoint:   ts.URL + "/mcp",
				HTTPClient: &http.Client{Transport: withToken{token, http.DefaultTransport}},
			}, &mcp.ClientSessionOptions{ProtocolVersion: tc.version})
			if err != nil {
				t.Fatal(err)
			}
			defer cs.Close()

			// The client gives up on a long command: it aborts the request.
			dir := t.TempDir()
			callCtx, abort := context.WithCancel(ctx)
			defer abort()
			go cs.CallTool(callCtx, &mcp.CallToolParams{Name: "bash", Arguments: map[string]any{
				"command": "echo $$ > pid; exec sleep 30", "cwd": dir}})
			var pid int
			for deadline := time.Now().Add(10 * time.Second); pid == 0; time.Sleep(20 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the command did not start")
				}
				b, _ := os.ReadFile(filepath.Join(dir, "pid"))
				pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
			}
			aborted := time.Now()
			abort()

			// The call stops at once, and is recorded as failed because the
			// client closed the request, whatever the protocol version.
			select {
			case r := <-recs:
				if r.Tool != "bash" || r.OK || !strings.HasPrefix(r.Error, "the client closed the request: ") {
					t.Errorf("audit record = %+v; want a bash call stopped by the client", r)
				}
				if d := time.Since(aborted); d > 5*time.Second {
					t.Errorf("the call ended %s after the request", d)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the call still runs 10s after its request was aborted")
			}
			// The command is gone.
			if commandRunning(pid) {
				t.Errorf("command %d still runs", pid)
			}
		})
	}
}

// slowStart records the start of a call only when the test releases it.
type slowStart struct {
	notifier
	starting, release chan struct{}
}

func (s slowStart) Begin(context.Context, tools.CallRecord) (int64, error) {
	s.starting <- struct{}{}
	<-s.release
	return 1, nil
}

func (s slowStart) Finish(_ context.Context, _ int64, c tools.CallRecord) error {
	s.notifier <- c
	return nil
}

func TestHTTPCallAbortedWhileStarting(t *testing.T) {
	// "" is the client's default, the newest protocol version.
	for _, tc := range []struct{ name, version string }{{"2025-06-18", "2025-06-18"}, {"default", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			a := slowStart{notifier: make(notifier, 10), starting: make(chan struct{}, 1), release: make(chan struct{})}
			h, err := Handler(newAuditedServer(t, a), HTTPOptions{Token: token})
			if err != nil {
				t.Fatal(err)
			}
			gone := make(chan struct{}, 1) // a request ended before its handler returned
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer context.AfterFunc(r.Context(), func() {
					select {
					case gone <- struct{}{}:
					default:
					}
				})()
				h.ServeHTTP(w, r)
			}))
			defer ts.Close()
			ctx := context.Background()
			client := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "test"}, nil)
			cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{
				Endpoint:   ts.URL + "/mcp",
				HTTPClient: &http.Client{Transport: withToken{token, http.DefaultTransport}},
			}, &mcp.ClientSessionOptions{ProtocolVersion: tc.version})
			if err != nil {
				t.Fatal(err)
			}
			defer cs.Close()
			// Begin must return before the closes, which wait for its
			// request, also when the test fails.
			var once sync.Once
			release := func() { once.Do(func() { close(a.release) }) }
			defer release()

			// The client gives up while the call's start is being recorded:
			// the call does not run once it is.
			path := filepath.Join(t.TempDir(), "log.txt")
			callCtx, abort := context.WithCancel(ctx)
			defer abort()
			go cs.CallTool(callCtx, &mcp.CallToolParams{Name: "write_file", Arguments: map[string]any{
				"path": path, "content": "late", "append": true}})
			select {
			case <-a.starting:
			case <-time.After(10 * time.Second):
				t.Fatal("the call did not start")
			}
			abort()
			select {
			case <-gone:
			case <-time.After(10 * time.Second):
				t.Fatal("the request did not end")
			}
			release()
			select {
			case r := <-a.notifier:
				if r.OK || r.Error != "not run: the client closed the request" {
					t.Errorf("audit record = %+v; want a call not run", r)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the call was not recorded")
			}
			if _, err := os.Stat(path); err == nil {
				t.Error("write_file ran after its request ended")
			}
		})
	}
}
