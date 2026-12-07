package tools

import (
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestRegisterNeedsDataDir: serving with no DataDir is an error, not a
// shared default such as /tmp/gomcp; listing the tools needs none.
func TestRegisterNeedsDataDir(t *testing.T) {
	srv := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "test"}, nil)
	if _, err := Register(srv, Config{}); err == nil {
		t.Error("Register served the tools without a data directory")
	}
	if c := (Config{}).withDefaults(); c.DataDir != "" {
		t.Errorf("default DataDir = %q, want none", c.DataDir)
	}
	if _, err := Register(nil, Config{}); err != nil {
		t.Errorf("listing the tools without a data directory: %v", err)
	}
}
