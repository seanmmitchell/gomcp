package serve

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestStdioInvalidEnvelope(t *testing.T) {
	const ping = `{"jsonrpc":"2.0","id":42,"method":"ping"}`
	for _, bad := range []string{"null", "{}", "[]", "[" + ping + ",{}]", "[" + ping + "," + ping + "]", `{"jsonrpc":"2.0","id":true,"method":"ping"}`} {
		var replies bytes.Buffer
		writer := &stdioWriter{w: &replies}
		in := io.NopCloser(strings.NewReader(bad + "\n[" + ping + "]\n"))
		tr := &mcp.IOTransport{Reader: newFrameReader(in, writer), Writer: writer}
		conn, err := tr.Connect(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		msg, err := conn.Read(t.Context())
		conn.Close()
		if req, ok := msg.(*jsonrpc.Request); err != nil || !ok || req.Method != "ping" {
			t.Errorf("after %s: got %v, %v", bad, msg, err)
			continue
		}
		if got := replies.String(); got != `{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"Invalid Request"}}`+"\n" {
			t.Errorf("after %s: %q", bad, got)
		}
	}
}

func TestStdioFrameRecovery(t *testing.T) {
	nested := func(n int) string { return strings.Repeat("[", n) + "0" + strings.Repeat("]", n) }
	valid := `{"jsonrpc":"2.0","id":42,"method":"ping"}`
	input := valid + "\r\n" + `{"jsonrpc":` + "\n" + nested(1001) + "\n" + valid + "\n"
	var replies bytes.Buffer
	writer := &stdioWriter{w: &replies}
	tr := &mcp.IOTransport{Reader: newFrameReader(io.NopCloser(strings.NewReader(input)), writer), Writer: writer}
	conn, err := tr.Connect(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for range 2 {
		msg, err := conn.Read(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if req, ok := msg.(*jsonrpc.Request); !ok || req.Method != "ping" {
			t.Fatalf("got %v", msg)
		}
	}
	if _, err := conn.Read(t.Context()); err != io.EOF {
		t.Fatalf("EOF: %v", err)
	}
	want := `{"jsonrpc":"2.0","id":null,"error":{"code":-32700,"message":"Parse error"}}` + "\n"
	if replies.String() != want+want {
		t.Fatalf("replies: %s", replies.String())
	}
	if tooDeep([]byte(nested(1000))) || tooDeep([]byte(`"escaped \"`+strings.Repeat("[", 1100)+`"`)) {
		t.Error("accepted depth or quoted brackets counted as excessive")
	}
}
