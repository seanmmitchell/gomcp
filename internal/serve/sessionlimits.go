package serve

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Match the SDK's loopback Host check before admission reads the request body.
func isLoopbackHost(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = strings.Trim(addr, "[]")
	}
	ip, _ := netip.ParseAddr(host)
	return ip.IsLoopback() || strings.EqualFold(host, "localhost")
}

// limitSessionCalls reserves one slot for each tools/call carrying a gomcp
// session argument. Install it inside bearer authentication in stateful mode.
func limitSessionCalls(limit int, next http.Handler) http.Handler {
	if limit <= 0 {
		return next
	}
	var mu sync.Mutex
	active := make(map[string]int)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		media, _, mediaErr := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if r.Method != http.MethodPost || r.Body == nil || mediaErr != nil || media != "application/json" {
			next.ServeHTTP(w, r)
			return
		}
		local, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
		if local != nil && isLoopbackHost(local.String()) && !isLoopbackHost(r.Host) {
			http.Error(w, fmt.Sprintf("Forbidden: invalid Host header %q", r.Host), http.StatusForbidden)
			return
		}
		// Enforce the SDK's bound before making a replayable copy, including
		// for chunked requests that have no declared content length.
		body := http.MaxBytesReader(w, r.Body, mcp.DefaultMaxRequestBodyBytes)
		data, err := io.ReadAll(body)
		body.Close()
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				http.Error(w, fmt.Sprintf("request body exceeds %d bytes", tooLarge.Limit), http.StatusRequestEntityTooLarge)
			} else {
				http.Error(w, "failed to read body", http.StatusBadRequest)
			}
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(data))
		calls := requestSessionCalls(data, r.Header.Get("Mcp-Protocol-Version"))
		if len(calls) > 0 {
			mu.Lock()
			for session, n := range calls {
				if n > limit-active[session] {
					mu.Unlock()
					http.Error(w, "too many concurrent calls for this session", http.StatusTooManyRequests)
					return
				}
			}
			for session, n := range calls {
				active[session] += n
			}
			mu.Unlock()
			defer func() {
				mu.Lock()
				for session, n := range calls {
					active[session] -= n
					if active[session] == 0 {
						delete(active, session)
					}
				}
				mu.Unlock()
			}()
		}
		next.ServeHTTP(w, r)
	})
}

func requestSessionCalls(data []byte, version string) map[string]int {
	var batch []json.RawMessage
	if trimmed := bytes.TrimSpace(data); len(trimmed) > 0 && trimmed[0] == '[' {
		// The SDK rejects batches starting with the 2025-06-18 protocol.
		if version >= "2025-06-18" || json.NewDecoder(bytes.NewReader(data)).Decode(&batch) != nil {
			return nil
		}
	} else {
		batch = []json.RawMessage{data}
	}
	var calls map[string]int
	for _, raw := range batch {
		msg, err := jsonrpc.DecodeMessage(raw)
		if err != nil {
			return nil // the SDK rejects the entire malformed envelope
		}
		req, ok := msg.(*jsonrpc.Request)
		if !ok || !req.IsCall() || req.Method != "tools/call" {
			continue
		}
		// The SDK matches request field names case-sensitively, while
		// tools.sessionArg reads the argument with encoding/json.
		var params map[string]json.RawMessage
		var args struct {
			Session string `json:"session"`
		}
		if json.Unmarshal(req.Params, &params) != nil ||
			json.Unmarshal(params["arguments"], &args) != nil || args.Session == "" {
			continue
		}
		if calls == nil {
			calls = make(map[string]int)
		}
		calls[args.Session]++
	}
	return calls
}
