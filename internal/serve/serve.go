// Package serve runs an MCP server over stdio or streamable HTTP.
//
// Over HTTP the MCP endpoint is /mcp (stateless streamable HTTP). Every
// request to it must carry "Authorization: Bearer <token>"; the token is
// compared in constant time. /healthz answers "ok" without a token, for
// load balancers and monitoring. A Host allow-list guards
// against DNS rebinding.
//
// The server is stateless: a tool call runs in the request that carries
// it and is cancelled when that request ends. A client stops a call by
// closing the request; a notifications/cancelled sent in another request
// has no effect.
package serve

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/seanmmitchell/gomcp/internal/tools"
)

const (
	DefaultHTTPReadTimeout              = 5 * time.Minute
	DefaultHTTPMaxConnections           = 400
	DefaultHTTPMaxConnectionsPerSession = 40
)

// HTTPOptions configures the HTTP transport.
type HTTPOptions struct {
	Addr                     string   // listen address, e.g. 10.0.0.5:8765
	Token                    string   // required bearer token
	AllowedHosts             []string // permitted Host header names (port ignored); empty derives local names
	TLSCert                  string   // optional certificate and key files for HTTPS
	TLSKey                   string
	ReadTimeout              time.Duration
	MaxConnections           int
	MaxConnectionsPerSession int
	Stateful                 bool // GoMCP tool sessions are enabled
	Logger                   *slog.Logger
}

// Stdio serves s on stdin/stdout until the client disconnects or ctx ends.
func Stdio(ctx context.Context, s *mcp.Server) error {
	err := s.Run(ctx, stdioTransport())
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// Handler returns the HTTP handler: /mcp behind the bearer token and the
// host check, and /healthz.
func Handler(s *mcp.Server, o HTTPOptions) (http.Handler, error) {
	if o.ReadTimeout < 0 || o.MaxConnections < 0 || o.MaxConnectionsPerSession < 0 {
		return nil, errors.New("HTTP read timeout and connection limits must be positive")
	}
	if o.Token == "" {
		return nil, errors.New("an HTTP server needs a bearer token")
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s },
		&mcp.StreamableHTTPOptions{Stateless: true, Logger: o.Logger})

	mux := http.NewServeMux()
	// The client address reaches the audit log through a header that only
	// the transport sets. A tool call ends with its request (the client
	// aborted it or went away), whatever the protocol version.
	withRemote := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set(tools.RemoteHeader, r.RemoteAddr)
		mcpHandler.ServeHTTP(w, r.WithContext(tools.WithRequest(r.Context())))
	})
	var calls http.Handler = withRemote
	if o.Stateful {
		limit := o.MaxConnectionsPerSession
		if limit == 0 {
			limit = DefaultHTTPMaxConnectionsPerSession
		}
		calls = limitSessionCalls(s, limit, calls)
	}
	mux.Handle("/mcp", bearer(o.Token, o.Logger, calls))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok\n"))
	})
	allowed := o.AllowedHosts
	if len(allowed) == 0 {
		allowed = defaultHosts(o.Addr)
		o.Logger.Info("using default HTTP hosts", "hosts", allowed)
	}
	return hosts(allowed, o.Logger, mux), nil
}

// HTTP serves s over streamable HTTP until ctx ends, then shuts down
// gracefully.
func HTTP(ctx context.Context, s *mcp.Server, o HTTPOptions) error {
	h, err := Handler(s, o)
	if err != nil {
		return err
	}
	if (o.TLSCert == "") != (o.TLSKey == "") {
		return errors.New("TLS needs both a certificate and a key")
	}
	ln, err := net.Listen("tcp", o.Addr)
	if err != nil {
		return err
	}
	o.warnPlaintext(ln.Addr().(*net.TCPAddr).IP)
	ln = limitConnections(ln, o.MaxConnections)
	srv := newHTTPServer(h, o.ReadTimeout)
	scheme := "http"
	if o.TLSCert != "" {
		scheme = "https"
	}
	if o.Logger != nil {
		o.Logger.Info("serving MCP", "url", listenerURL(scheme, ln.Addr()))
	}

	errc := make(chan error, 1)
	go func() {
		if o.TLSCert != "" {
			errc <- srv.ServeTLS(ln, o.TLSCert, o.TLSKey)
		} else {
			errc <- srv.Serve(ln)
		}
	}()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdown); err != nil {
		_ = srv.Close()
	}
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// URL.String escapes the percent sign of an IPv6 zone for use by clients.
func listenerURL(scheme string, addr net.Addr) string {
	u := url.URL{Scheme: scheme, Host: addr.String(), Path: "/mcp"}
	return u.String()
}

func newHTTPServer(h http.Handler, readTimeout time.Duration) *http.Server {
	if readTimeout == 0 {
		readTimeout = DefaultHTTPReadTimeout
	}
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: min(10*time.Second, readTimeout),
		ReadTimeout:       readTimeout,
		IdleTimeout:       2 * time.Minute,
		// No write timeout: a bash call may run for up to a day (--max-timeout).
	}
}

func (o HTTPOptions) warnPlaintext(ip net.IP) {
	if o.Logger != nil && o.TLSCert == "" && !ip.IsLoopback() {
		o.Logger.Warn("HTTP bearer tokens and traffic are unencrypted on this non-loopback listener. Configure TLS or use a loopback proxy")
	}
}

// bearer rejects requests without "Authorization: Bearer <token>".
func bearer(token string, log *slog.Logger, next http.Handler) http.Handler {
	want := sha256.Sum256([]byte(token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := ""
		if scheme, cred, ok := strings.Cut(r.Header.Get("Authorization"), " "); ok && strings.EqualFold(scheme, "Bearer") {
			got = strings.TrimSpace(cred)
		}
		// Hashing first makes the comparison constant-time in the length too.
		sum := sha256.Sum256([]byte(got))
		if got == "" || subtle.ConstantTimeCompare(sum[:], want[:]) != 1 {
			log.Warn("rejected request without a valid token", "remote", r.RemoteAddr, "path", r.URL.Path)
			w.Header().Set("WWW-Authenticate", `Bearer realm="gomcp"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// hosts rejects requests whose Host header is not in allowed (any port).
func hosts(allowed []string, log *slog.Logger, next http.Handler) http.Handler {
	if len(allowed) == 0 {
		return next
	}
	norm := make([]string, 0, len(allowed))
	for _, h := range allowed {
		// The port is ignored, in the entries as in the requests: an entry
		// may be written host:port or [v6]:port, like the listen address.
		h = strings.TrimSpace(h)
		if host, _, err := net.SplitHostPort(h); err == nil {
			h = host
		}
		norm = append(norm, originName(strings.ToLower(strings.Trim(h, "[]"))))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		host = originName(strings.ToLower(strings.Trim(host, "[]")))
		if host == "" || !slices.Contains(norm, host) {
			log.Warn("rejected request for a host not in the allow-list", "host", r.Host, "remote", r.RemoteAddr)
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if r.URL.Path != "/healthz" && !validOrigin(r.Header.Values("Origin"), norm) {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}
