package serve

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAllowedAbsoluteHost(t *testing.T) {
	for _, entry := range []string{".", ".:8080", "", "mcp.example.."} {
		h, err := Handler(newServer(t), HTTPOptions{Token: token, AllowedHosts: []string{entry}})
		if err != nil {
			t.Fatal(err)
		}
		for _, host := range []string{".", ".:8080", "", "mcp.example.."} {
			req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
			req.Host = host
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != http.StatusForbidden {
				t.Errorf("invalid entry %q with host %q: %d", entry, host, w.Code)
			}
		}
	}
	for _, entry := range []string{"mcp.example", "MCP.example.:8080"} {
		h, err := Handler(newServer(t), HTTPOptions{Token: token, AllowedHosts: []string{entry}})
		if err != nil {
			t.Fatal(err)
		}
		for host, want := range map[string]int{"mcp.example": 200, "MCP.EXAMPLE.": 200, "mcp.example.:8080": 200, "mcp.example..": 403, "other.example.": 403} {
			req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
			req.Host = host
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != want {
				t.Errorf("%s with %s: %d, want %d", host, entry, w.Code, want)
			}
		}
	}
}

func TestDefaultAbsoluteHost(t *testing.T) {
	h, err := Handler(newServer(t), HTTPOptions{Token: token, Addr: "127.0.0.1:8765"})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/healthz", "/mcp"} {
		for _, host := range []string{"", ".", ".:8080", "localhost..", "localhost."} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Host = host
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			want := http.StatusForbidden
			if host == "localhost." {
				want = http.StatusOK
				if path == "/mcp" {
					want = http.StatusUnauthorized
				}
			}
			if w.Code != want {
				t.Errorf("%s host %q: got %d, want %d", path, host, w.Code, want)
			}
		}
	}
}
