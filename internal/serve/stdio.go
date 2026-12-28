package serve

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The SDK decoder stops permanently after a syntax error. Validate one
// bounded line at a time before handing valid frames to its IOTransport.
// The SDK still owns protocol negotiation, batches and response tracking.
func stdioTransport() *mcp.IOTransport {
	out := &stdioWriter{w: os.Stdout}
	return &mcp.IOTransport{Reader: newFrameReader(os.Stdin, out), Writer: out}
}

type stdioWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (w *stdioWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.w.Write(b)
}
func (*stdioWriter) Close() error { return nil }

type frameReader struct {
	io.Closer
	scan    *bufio.Scanner
	out     io.Writer
	pending []byte
}

func newFrameReader(in io.ReadCloser, out io.Writer) *frameReader {
	s := bufio.NewScanner(in)
	s.Buffer(nil, mcp.DefaultMaxLineLength+1)
	return &frameReader{Closer: in, scan: s, out: out}
}
func (r *frameReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(r.pending) == 0 {
		if !r.scan.Scan() {
			if err := r.scan.Err(); err != nil {
				return 0, err
			}
			return 0, io.EOF
		}
		line := bytes.Trim(r.scan.Bytes(), " \t\r")
		if len(line) == 0 {
			continue
		}
		var reply string
		switch {
		case !json.Valid(line) || tooDeep(line):
			reply = `{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"Parse error"}}`
		case !validEnvelope(line):
			reply = `{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Invalid Request"}}`
		}
		if reply != "" {
			if _, err := io.WriteString(r.out, reply+"\n"); err != nil {
				return 0, err
			}
			continue
		}
		// ScanLines strips the delimiter. The scanner owns the bytes until Scan.
		r.pending = append(line, '\n')
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

// Decode before the SDK queues any batch members. A bad member or repeated
// call ID would otherwise end the read loop and leave a partial batch.
func validEnvelope(line []byte) bool {
	if line[0] != '[' {
		_, err := jsonrpc.DecodeMessage(line)
		return err == nil
	}
	dec := json.NewDecoder(bytes.NewReader(line))
	if _, err := dec.Token(); err != nil || !dec.More() {
		return false
	}
	seen := make(map[jsonrpc.ID]bool)
	var raw json.RawMessage
	for dec.More() {
		if dec.Decode(&raw) != nil {
			return false
		}
		msg, err := jsonrpc.DecodeMessage(raw)
		if err != nil {
			return false
		}
		if req, ok := msg.(*jsonrpc.Request); ok && req.IsCall() {
			if seen[req.ID] {
				return false
			}
			seen[req.ID] = true
		}
	}
	return true
}

// Match the SDK's 1000-container limit. Syntax is already valid, so a
// backslash inside a string always escapes the following byte.
func tooDeep(line []byte) bool {
	depth := 0
	quoted := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if quoted {
			if c == '\\' {
				i++
			} else if c == '"' {
				quoted = false
			}
			continue
		}
		switch c {
		case '"':
			quoted = true
		case '[', '{':
			depth++
			if depth > 1000 {
				return true
			}
		case ']', '}':
			depth--
		}
	}
	return false
}
