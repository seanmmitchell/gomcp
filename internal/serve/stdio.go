package serve

import (
	"bufio"
	"bytes"
	"encoding/json"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"io"
	"os"
	"sync"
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
		if !json.Valid(line) || tooDeep(line) {
			if _, err := io.WriteString(r.out, `{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"Parse error"}}`+"\n"); err != nil {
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
