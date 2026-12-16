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
