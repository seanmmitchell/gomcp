package serve

import (
	"bytes"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"io"
	"strings"
	"testing"
)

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
