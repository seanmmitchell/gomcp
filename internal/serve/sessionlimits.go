package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	wirejson "github.com/segmentio/encoding/json"
)

// limitSessionCalls reserves one slot for each tools/call carrying a gomcp
// session argument. Install it inside bearer authentication in stateful mode.
func limitSessionCalls(s *mcp.Server, limit int, next http.Handler) http.Handler {
	if limit <= 0 {
		return next
	}
	limits := &sessionCallLimits{max: limit, active: make(map[string]int)}
	s.AddReceivingMiddleware(limits.guardDispatch)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Body == nil {
			next.ServeHTTP(w, r)
			return
		}
		// Let the SDK validate the HTTP headers before reading the upload.
		// Inspect the same read the SDK already performs, before dispatch.
		body := &admissionBody{
			ReadCloser: http.MaxBytesReader(w, r.Body, mcp.DefaultMaxRequestBodyBytes),
			limits:     limits,
			version:    r.Header.Get("Mcp-Protocol-Version"),
			length:     r.ContentLength,
		}
		defer body.Close()
		defer func() { limits.releaseRemaining(body.calls) }()
		r = r.WithContext(context.WithValue(r.Context(), limits, body))
		r.Body = body
		response := &admissionWriter{ResponseWriter: w, body: body}
		next.ServeHTTP(response, r)
		if body.denied && !response.protocolError {
			http.Error(w, errSessionCapacity.Error(), http.StatusTooManyRequests)
		}
	})
}

var errSessionCapacity = errors.New("too many concurrent calls for this session")

type admissionBody struct {
	io.ReadCloser
	limits    *sessionCallLimits
	version   string
	length    int64
	data      bytes.Buffer
	calls     map[string]int
	batch     bool
	done      bool
	denied    bool
	closeOnce sync.Once
	closeErr  error
}

func (b *admissionBody) Read(p []byte) (int, error) {
	if b.done {
		return 0, io.EOF
	}
	n, err := b.ReadCloser.Read(p)
	if n > 0 && (err == nil || err == io.EOF) {
		// Trust a declared size for allocation only once a substantial
		// fraction has arrived. Chunked uploads grow with the bytes read.
		if b.length > int64(b.data.Cap()) && b.length <= mcp.DefaultMaxRequestBodyBytes && int64(b.data.Len()+n) >= b.length/4 {
			b.data.Grow(int(b.length) - b.data.Len())
		}
		b.data.Write(p[:n])
	}
	if err == nil {
		return n, nil
	}
	b.done = true
	if err == io.EOF {
		payload := bytes.TrimSpace(b.data.Bytes())
		b.batch = len(payload) > 0 && payload[0] == '['
		calls := requestSessionCalls(b.data.Bytes(), b.version)
		if len(calls) > 0 {
			if b.limits.reserve(calls) {
				b.calls = calls
			} else {
				b.denied = true
			}
		}
	}
	b.data = bytes.Buffer{}
	return n, err
}

func (b *admissionBody) Close() error {
	b.closeOnce.Do(func() { b.closeErr = b.ReadCloser.Close() })
	return b.closeErr
}

// A request over quota still goes through the SDK's transport validation.
// Its receiving middleware blocks dispatch. Forward a transport error intact,
// or discard the SDK's response stream so ServeHTTP can send a single 429.
type admissionWriter struct {
	http.ResponseWriter
	body          *admissionBody
	headers       http.Header
	protocolError bool
}

func (w *admissionWriter) Header() http.Header {
	if !w.body.denied {
		return w.ResponseWriter.Header()
	}
	if w.headers == nil {
		w.headers = make(http.Header)
	}
	return w.headers
}

func (w *admissionWriter) WriteHeader(status int) {
	if w.body.denied {
		if status < http.StatusBadRequest {
			return
		}
		w.protocolError = true
		for key, values := range w.headers {
			w.ResponseWriter.Header()[key] = values
		}
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *admissionWriter) Write(data []byte) (int, error) {
	if w.body.denied && !w.protocolError {
		return len(data), nil
	}
	return w.ResponseWriter.Write(data)
}

func (w *admissionWriter) FlushError() error {
	if w.body.denied && !w.protocolError {
		return nil
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *admissionWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Each HTTP handler has its own counters. Its pointer also keys the reservation
// in the request context, so other transports and handlers sharing an MCP
// server never release slots from this one.
type sessionCallLimits struct {
	mu     sync.Mutex
	max    int
	active map[string]int
}

func (l *sessionCallLimits) reserve(calls map[string]int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for session, n := range calls {
		if n > l.max-l.active[session] {
			return false
		}
	}
	for session, n := range calls {
		l.active[session] += n
	}
	return true
}

func (l *sessionCallLimits) guardDispatch(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		body, _ := ctx.Value(l).(*admissionBody)
		if body != nil && body.denied {
			// This applies to every member of a denied batch, including
			// methods that do not themselves consume a session slot.
			return nil, errSessionCapacity
		}
		// A single-call request releases its slot as ServeHTTP returns. Only
		// batches need to identify a member before its siblings finish.
		if body == nil || !body.batch || body.calls == nil || method != "tools/call" {
			return next(ctx, method, req)
		}
		if call, ok := req.(*mcp.CallToolRequest); ok && call.Params != nil {
			var args struct {
				Session string `json:"session"`
			}
			if json.Unmarshal(call.Params.Arguments, &args) == nil && args.Session != "" {
				defer l.releaseCompleted(body.calls, args.Session)
			}
		}
		return next(ctx, method, req)
	}
}

func (l *sessionCallLimits) releaseCompleted(remaining map[string]int, session string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if remaining[session] > 0 {
		remaining[session]--
		l.release(session, 1)
	}
}

func (l *sessionCallLimits) releaseRemaining(remaining map[string]int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for session, n := range remaining {
		l.release(session, n)
	}
	clear(remaining)
}

// release subtracts from the shared count with l.mu held.
func (l *sessionCallLimits) release(session string, n int) {
	l.active[session] -= n
	if l.active[session] == 0 {
		delete(l.active, session)
	}
}

// A JSON-RPC envelope may contain a large upload inside params. Decode ordinary
// tool calls with the SDK's JSON parser and ID conversion, borrowing the raw
// params only while data is live. Leave other envelopes to the SDK.
func admissionCallParams(raw []byte) (json.RawMessage, bool) {
	if withinSDKDepth(raw) {
		var req struct {
			Version string          `json:"jsonrpc"`
			ID      any             `json:"id"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params"`
			Error   json.RawMessage `json:"error"`
		}
		_, err := wirejson.Parse(raw, &req, wirejson.ZeroCopy|wirejson.UseNumber|wirejson.DontMatchCaseInsensitiveStructFields)
		if err == nil && req.Version == "2.0" && req.Method == "tools/call" && req.Error == nil {
			if id, err := jsonrpc.MakeID(req.ID); err == nil && id.IsValid() {
				return req.Params, true
			}
		}
	}
	msg, err := jsonrpc.DecodeMessage(raw)
	if err != nil {
		return nil, false // the SDK rejects the entire malformed envelope
	}
	if req, ok := msg.(*jsonrpc.Request); ok && req.IsCall() && req.Method == "tools/call" {
		return req.Params, true
	}
	return nil, true
}

// The SDK checks a maximum nesting depth of 1000 before calling its recursive
// JSON decoder. When the total delimiters cannot prove that bound, defer to
// its checked decoder. Counting delimiters in string contents is conservative.
func withinSDKDepth(raw []byte) bool {
	return bytes.Count(raw, []byte{'{'})+bytes.Count(raw, []byte{'['}) <= 1000
}

func requestSessionCalls(data []byte, version string) map[string]int {
	batch := []json.RawMessage{data}
	if trimmed := bytes.TrimSpace(data); len(trimmed) > 0 && trimmed[0] == '[' {
		if version >= "2025-06-18" {
			return nil
		}
		batch = nil
		if withinSDKDepth(data) {
			if _, err := wirejson.Parse(data, &batch, wirejson.DontCopyRawMessage); err != nil {
				return nil
			}
		} else if json.NewDecoder(bytes.NewReader(data)).Decode(&batch) != nil {
			return nil
		}
	}
	var calls map[string]int
	for _, raw := range batch {
		params, valid := admissionCallParams(raw)
		if !valid {
			return nil
		}
		if params == nil {
			continue
		}
		// The SDK decodes these parameters before receiving middleware runs.
		// Reserve only calls that can reach it and release their own slot.
		var p mcp.CallToolParamsRaw
		var args struct {
			Session string `json:"session"`
		}
		if _, err := wirejson.Parse(params, &p, wirejson.DontCopyRawMessage|wirejson.DontMatchCaseInsensitiveStructFields); err != nil ||
			json.Unmarshal(p.Arguments, &args) != nil || args.Session == "" {
			continue
		}
		if calls == nil {
			calls = make(map[string]int)
		}
		calls[args.Session]++
	}
	return calls
}
