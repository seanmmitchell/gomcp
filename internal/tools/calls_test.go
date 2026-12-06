package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// On shutdown a call in flight is cancelled, its command killed, and the
// call recorded in the audit log before Wait returns.
func TestCallsShutdown(t *testing.T) {
	if !have("bash") {
		t.Skip("bash not installed")
	}
	audit := &memAudit{}
	calls := NewCalls()
	cs := connect(t, Config{Audit: audit, Calls: calls})

	type result struct {
		text  string
		isErr bool
		err   error
	}
	// The command creates a marker once it has printed, so the test does
	// not guess how long a login shell takes to start.
	marker := filepath.ToSlash(filepath.Join(t.TempDir(), "started"))
	resc := make(chan result, 1)
	go func() {
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "bash",
			Arguments: map[string]any{"command": "echo partial; : > '" + marker + "'; sleep 60", "timeout": 120}})
		if err != nil {
			resc <- result{err: err}
			return
		}
		var b strings.Builder
		for _, c := range res.Content {
			if tc, ok := c.(*mcp.TextContent); ok {
				b.WriteString(tc.Text)
			}
		}
		resc <- result{text: b.String(), isErr: res.IsError}
	}()
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the command did not start")
		}
	}

	start := time.Now()
	if !calls.Wait(15 * time.Second) {
		t.Fatal("the call did not end after Wait cancelled it")
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("Wait took %s: the command was not killed", d)
	}
	recs := audit.all()
	if len(recs) != 1 || recs[0].OK || !strings.Contains(recs[0].Error, "shutting down") || !strings.Contains(recs[0].Output, "partial") {
		t.Fatalf("audit records = %+v, want one failed bash call stopped by the shutdown, with its output", recs)
	}
	select {
	case r := <-resc:
		if r.err == nil && !r.isErr {
			t.Errorf("the call succeeded: %q", r.text)
		}
	case <-time.After(10 * time.Second):
		t.Error("the client got no reply")
	}
	// A call after shutdown fails at once.
	if _, isErr := call(t, cs, "bash", map[string]any{"command": "sleep 30"}); !isErr {
		t.Error("a call after shutdown ran")
	}
}
