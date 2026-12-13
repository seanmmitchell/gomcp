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
)

func TestBashDisconnectBeforeHandoffWithoutAudit(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("requires bash")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	dir, work := privateDir(t), privateDir(t)
	t.Setenv("JOB_HANDOFF", "")
	cs, proc := restartClient(t, ctx, "--data-dir", dir, "--shell", "bash -c", "--audit-required=false", "--audit-db", "off")
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = cs.CallTool(ctx, &mcp.CallToolParams{Name: "bash", Arguments: map[string]any{
			"cwd": work, "command": "echo running > started; sleep 2; echo late > finished",
		}})
	}()
	untilRestart(t, func() bool {
		_, err := os.Stat(filepath.Join(work, "started"))
		return err == nil
	})
	// A graceful client Close waits for the in-flight RPC. Drop its
	// transport instead, so the worker receives EOF during execution.
	if err := proc.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-done
	time.Sleep(2100 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(work, "finished")); !os.IsNotExist(err) {
		t.Fatalf("disconnected foreground command continued: %v", err)
	}
}

func TestBashHandoffWithoutAudit(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("requires bash")
	}
	t.Setenv("GOMCP_CALL_SOCKET", "")
	t.Setenv("JOB_HANDOFF", "300ms")
	for _, mode := range []string{"automatic", "explicit"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
			defer cancel()
			dir, work := privateDir(t), privateDir(t)
			args := []string{"--data-dir", dir, "--shell", "bash -c", "--audit-required=false", "--audit-db", "off", "--job-backend", "pipe"}
			cs, _ := restartClient(t, ctx, args...)
			in := map[string]any{"cwd": work, "command": "echo live; for ((i=0; i<80; ++i)); do [ -f release ] && break; sleep .1; done; echo complete", "timeout": 12}
			if mode == "explicit" {
				in["background_on_timeout"] = true
				in["timeout"] = 1
			}
			msg := restartCall(t, ctx, cs, "bash", in)
			if !strings.Contains(msg, "background job 1") {
				t.Fatal(msg)
			}
			if err := cs.Close(); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(work, "release"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			peer, _ := restartClient(t, ctx, args...)
			out := restartCall(t, ctx, peer, "job_output", map[string]any{"id": 1, "wait": 10, "wait_for": "never"})
			if !strings.Contains(out, "live\ncomplete") || !strings.Contains(out, "exited 0") {
				t.Fatalf("lost acknowledged job: %s", out)
			}
			if _, err := os.Stat(filepath.Join(dir, "audit.db")); !os.IsNotExist(err) {
				t.Fatalf("unexpected audit store: %v", err)
			}
		})
	}
}
