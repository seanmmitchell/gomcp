package serve

import (
	"bufio"
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHostAndOriginPolicy(t *testing.T) {
	for _, tc := range []struct {
		allowed []string
		host    string
		origins []string
		want    int
	}{
		{nil, "192.0.2.10:8080", nil, 401},
		{nil, "localhost", []string{"http://LOCALHOST:9000"}, 401},
		{nil, "unlisted.invalid", nil, 403},
		{nil, "192.0.2.10", []string{"https://unlisted.invalid"}, 403},
		{nil, "localhost", []string{"null"}, 403},
		{nil, "localhost", []string{"https://localhost", "https://localhost"}, 403},
		{nil, "localhost", []string{"http://user@localhost"}, 403},
		{nil, "localhost", []string{"http://localhost/path"}, 403},
		{nil, "localhost", []string{""}, 403},
		{[]string{"mcp.example"}, "localhost", nil, 403},
		{[]string{"mcp.example"}, "mcp.example", []string{"https://mcp.example"}, 401},
		{[]string{"mcp.example"}, "mcp.example", []string{"https://MCP.example.:443"}, 401},
		{[]string{"mcp.example."}, "mcp.example.", []string{"https://mcp.example"}, 401},
		{[]string{"mcp.example"}, "mcp.example", []string{"https://mcp.example.."}, 403},
		{[]string{"mcp.example"}, "mcp.example", []string{"https://mcp.example:"}, 403},
		{[]string{"mcp.example"}, "mcp.example", []string{"https://mcp.example:65536"}, 403},
		{[]string{"mcp.example"}, "mcp.example", []string{"https://[mcp.example]"}, 403},
		{[]string{"::1"}, "[::1]", []string{"https://[::1]:8765"}, 401},
		{[]string{"::1"}, "[::1]", []string{"https://::1:8765"}, 403},
		{[]string{"mcp.example"}, "mcp.example", []string{"http://localhost"}, 403},
	} {
		h, err := Handler(newServer(t), HTTPOptions{Addr: "192.0.2.10:8080", Token: token, AllowedHosts: tc.allowed})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		req.Host = tc.host
		for _, origin := range tc.origins {
			req.Header.Add("Origin", origin)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != tc.want {
			t.Errorf("%+v: %d", tc, w.Code)
		}
	}
}

func TestDefaultIPv6Listener(t *testing.T) {
	const configured = "[2001:0db8:0:0:0:0:0:1]:8765"
	const advertised = "[2001:db8::1]:8765"
	h, err := Handler(newServer(t), HTTPOptions{Addr: configured, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{configured, advertised} {
		for _, tc := range []struct {
			path, origin string
			want         int
		}{
			{"/healthz", "", http.StatusOK},
			{"/mcp", "http://" + configured, http.StatusUnauthorized},
			{"/mcp", "https://" + advertised, http.StatusUnauthorized},
			{"/mcp", "https://[2001:db8::2]:8765", http.StatusForbidden},
		} {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			req.Host = host
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Errorf("Host %s path %s Origin %q got %d, want %d", host, tc.path, tc.origin, w.Code, tc.want)
			}
		}
	}
}

func TestScopedIPv6Listener(t *testing.T) {
	for _, ip := range []string{"fe80::1", "fe80:0:0:0:0:0:0:1"} {
		addr := "[" + ip + "%3]:8765"
		h, err := Handler(newServer(t), HTTPOptions{Addr: addr, Token: token})
		if err != nil {
			t.Fatal(err)
		}
		for _, host := range []string{ip, "fe80::1"} {
			for _, path := range []string{"/healthz", "/mcp"} {
				req, err := http.NewRequest(http.MethodGet, "http://["+host+"%253]:8765"+path, nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Origin", "http://[fe80::1]:8765")
				var wire bytes.Buffer
				if err := req.Write(&wire); err != nil {
					t.Fatal(err)
				}
				got, err := http.ReadRequest(bufio.NewReader(&wire))
				if err != nil {
					t.Fatal(err)
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, got)
				got.Body.Close()
				want := http.StatusUnauthorized
				if path == "/healthz" {
					want = http.StatusOK
				}
				if w.Code != want {
					t.Errorf("bind %s Host %s path %s got %d, want %d", addr, got.Host, path, w.Code, want)
				}
			}
		}
	}
}

func TestListenerURL(t *testing.T) {
	for _, tc := range []struct{ bind, want string }{
		{"[fe80::1%3]:8765", "https://[fe80::1%253]:8765/mcp"},
		{"[fe80::1%test0]:8765", "https://[fe80::1%25test0]:8765/mcp"},
		{"[2001:db8::1]:8765", "https://[2001:db8::1]:8765/mcp"},
		{"127.0.0.1:8765", "https://127.0.0.1:8765/mcp"},
	} {
		addr, err := net.ResolveTCPAddr("tcp", tc.bind)
		if err != nil {
			t.Fatal(err)
		}
		got := listenerURL("https", addr)
		if got != tc.want {
			t.Errorf("listenerURL(%q) = %q, want %q", tc.bind, got, tc.want)
		}
		if _, err := http.NewRequest(http.MethodPost, got, nil); err != nil {
			t.Error(err)
		}
	}
}

func TestAdvertisedOrigin(t *testing.T) {
	for _, zone := range []string{"3", "test0"} {
		addr := "[fe80:0:0:0:0:0:0:1%" + zone + "]:8765"
		tcp, err := net.ResolveTCPAddr("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		h, err := Handler(newServer(t), HTTPOptions{Addr: addr, Token: token})
		if err != nil {
			t.Fatal(err)
		}
		endpoint := listenerURL("https", tcp)
		req, err := http.NewRequest(http.MethodPost, endpoint, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", strings.TrimSuffix(endpoint, "/mcp"))
		var wire bytes.Buffer
		if err := req.Write(&wire); err != nil {
			t.Fatal(err)
		}
		incoming, err := http.ReadRequest(bufio.NewReader(&wire))
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, incoming)
		incoming.Body.Close()
		if w.Code != http.StatusUnauthorized {
			t.Errorf("bind %s Host %s Origin %s got %d", addr, incoming.Host, incoming.Header.Get("Origin"), w.Code)
		}
	}
}
