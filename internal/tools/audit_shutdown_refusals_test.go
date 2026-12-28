package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestForwardShutdownReceipt(t *testing.T) {
	audit := &memAudit{}
	calls := NewCalls()
	var forwarded atomic.Bool
	cs := connect(t, Config{Audit: audit, Calls: calls, Forward: func(context.Context, Invocation) (string, error) { forwarded.Store(true); return "", nil }})
	if !calls.Wait(time.Second) {
		t.Fatal("shutdown timed out")
	}
	path := filepath.Join(t.TempDir(), "late")
	fails(t, cs, "write_file", map[string]any{"path": path, "content": "x"}, "shutting down")
	if forwarded.Load() {
		t.Fatal("forwarded after shutdown")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("local write: %v", err)
	}
	recs := audit.all()
	if len(recs) != 1 || recs[0].OK || recs[0].Tool != "write_file" || !strings.Contains(recs[0].Error, "shutting down") {
		t.Fatalf("records: %+v", recs)
	}
}
