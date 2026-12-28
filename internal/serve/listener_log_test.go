package serve

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"strings"
	"testing"
)

func TestHTTPStartupLog(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var logs bytes.Buffer
	err := HTTP(ctx, newServer(t), HTTPOptions{Addr: "127.0.0.1:0", Token: token, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	out := logs.String()
	if !strings.Contains(out, "health=http://127.0.0.1:") || strings.Contains(out, ":0/healthz") || !strings.Contains(out, "/healthz") {
		t.Fatalf("expected bound health URL in %q", out)
	}
}

func TestHTTPListenerLog(t *testing.T) {
	for _, tc := range []struct {
		ip   string
		warn bool
	}{
		{"127.0.0.1", false}, {"0.0.0.0", false}, {"::", false},
		{"127.0.0.2", true}, {"::1", true}, {"192.0.2.1", true},
	} {
		var buf bytes.Buffer
		addr := &net.TCPAddr{IP: net.ParseIP(tc.ip), Port: 8765}
		logHTTPListener(slog.New(slog.NewTextHandler(&buf, nil)), "https", addr)
		out := buf.String()
		base := "https://" + net.JoinHostPort(tc.ip, "8765")
		if !strings.Contains(out, "url="+base+"/mcp") || !strings.Contains(out, "health="+base+"/healthz") ||
			strings.Contains(out, "does not cover 127.0.0.1") != tc.warn {
			t.Errorf("%s: %s", tc.ip, out)
		}
	}
}
