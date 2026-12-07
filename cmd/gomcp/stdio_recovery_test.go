package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/seanmmitchell/gomcp/internal/audit"
	"github.com/seanmmitchell/gomcp/internal/tools"
)

// Close the actual stdin pipe with a call in flight. This is how MCP clients
// initiate a graceful restart. Only an explicit cancellation should stop it.
func TestStdioRestartAndExplicitCancellation(t *testing.T) {
	t.Setenv("GOMCP_CALL_SOCKET", "")
	for _, explicit := range []bool{false, true} {
		name := "EOF"
		if explicit {
			name = "cancel notification"
		}
		t.Run(name, func(t *testing.T) {
			ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
			defer stop()
			dir := privateDir(t)
			gate := filepath.Join(t.TempDir(), "release")
			defer os.WriteFile(gate, nil, 0600)
			cmd := exec.CommandContext(ctx, os.Args[0], "serve", "--data-dir", dir)
			cmd.Env = append(os.Environ(), "GOMCP_TEST_MAIN=1")
			in, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			out, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			exited := make(chan struct{})
			var waitErr error
			go func() { waitErr = cmd.Wait(); close(exited) }()
			t.Cleanup(func() { _ = cmd.Process.Kill(); <-exited })

			client := mcp.NewClient(&mcp.Implementation{Name: "stdio-restart-test", Version: "1"}, nil)
			cs, err := client.Connect(ctx, &mcp.IOTransport{Reader: out, Writer: in}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer cs.Close()
			request, cancel := context.WithCancel(ctx)
			defer cancel()
			go func() {
				_, _ = cs.CallTool(request, &mcp.CallToolParams{Name: "wait_for", Arguments: map[string]any{"file": gate, "timeout": 20}})
			}()
			store, err := audit.Open(ctx, audit.Options{Driver: "sqlite", DSN: filepath.Join(dir, "audit.db")})
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			query := tools.AuditQuery{Tool: "wait_for"}
			untilRestart(t, func() bool {
				rows, err := store.Query(ctx, query)
				if err == nil && len(rows) == 1 && rows[0].State == tools.StateRunning {
					query.ID = rows[0].ID
					return true
				}
				return false
			})
			if explicit {
				cancel() // sends notifications/cancelled on stdio
				untilRestart(t, func() bool {
					rows, err := store.Query(ctx, query)
					return err == nil && len(rows) == 1 && rows[0].State == "" && strings.Contains(rows[0].Error, "context canceled")
				})
			}
			if err := in.Close(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-exited:
				if waitErr != nil {
					t.Fatal(waitErr)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("stdio frontend did not exit after EOF")
			}
			if !explicit {
				if err := os.WriteFile(gate, nil, 0600); err != nil {
					t.Fatal(err)
				}
				untilRestart(t, func() bool {
					rows, err := store.Query(ctx, query)
					return err == nil && len(rows) == 1 && rows[0].OK && strings.Contains(rows[0].Output, ": yes")
				})
			}
		})
	}
}
