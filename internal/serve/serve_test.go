package serve

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/seanmmitchell/gomcp/internal/tools"
)

const token = "s3cret-token"

func newServer(t *testing.T) *mcp.Server {
	t.Helper()
	s := mcp.NewServer(&mcp.Implementation{Name: "gomcp-test", Version: "test"}, &mcp.ServerOptions{Instructions: "test host"})
	if _, err := tools.Register(s, tools.Config{}); err != nil {
		t.Fatal(err)
	}
	return s
}

// withToken adds the bearer header to every request.
type withToken struct {
	token string
	next  http.RoundTripper
}

func (w withToken) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+w.token)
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
	h, err := Handler(newServer(t), HTTPOptions{Token: token})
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
	if len(list.Tools) != 14 {
		t.Errorf("%d tools over HTTP, want 14", len(list.Tools))
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "guest_health"})
	if err != nil || res.IsError {
		t.Fatalf("guest_health over HTTP: %v %+v", err, res)
	}
	if text := res.Content[0].(*mcp.TextContent).Text; !strings.HasPrefix(text, "status:") {
		t.Errorf("guest_health = %q", text)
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

func TestHTTPShutdown(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- HTTP(ctx, newServer(t), HTTPOptions{Addr: addr, Token: token}) }()

	deadline := time.Now().Add(5 * time.Second)
	for {
		res, err := http.Get("http://" + addr + "/healthz")
		if err == nil {
			res.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("server did not start:", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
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
