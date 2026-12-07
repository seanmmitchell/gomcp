//go:build unix

package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Run real stdio servers and an independently owned worker. The first
// server dies while the task runs, the second exits before it finishes.
func TestDurableJobSurvivesRestart(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("needs tmux")
	}
	// Unix sockets have a short pathname limit, especially on macOS.
	root, err := filepath.EvalSymlinks("/tmp")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(root, "gomcp-durable-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	task := filepath.Join(dir, "report")
	script := `#!/bin/sh
echo run >> "$0.runs"
echo initial-output
while [ ! -f "$0.release" ]; do sleep 0.05; done
echo final-output
exit 23
`
	if err := os.WriteFile(task, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	connect := func() (*mcp.ClientSession, *exec.Cmd) {
		t.Helper()
		cmd := exec.Command(os.Args[0], "serve", "--data-dir", dir, "--durable-jobs-dir", dir, "--audit-db", "off", "--job-backend", "pipe")
		cmd.Env = append(os.Environ(), "GOMCP_TEST_MAIN=1")
		cmd.Stderr = os.Stderr
		client := mcp.NewClient(&mcp.Implementation{Name: "restart-test", Version: "1"}, nil)
		session, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = session.Close() })
		return session, cmd
	}
	call := func(cs *mcp.ClientSession, tool string, args map[string]any, wantError bool) string {
		t.Helper()
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Content) == 0 {
			t.Fatalf("%s returned no content", tool)
		}
		text := res.Content[0].(*mcp.TextContent).Text
		if res.IsError != wantError {
			t.Fatalf("%s: %s (isError %t)", tool, text, res.IsError)
		}
		return text
	}
	cs, server := connect()
	launch := map[string]any{"command": "report", "durable": true}
	if out := call(cs, "bash", launch, true); !strings.Contains(out, "independent tmux worker") {
		t.Fatal(out)
	}
	socket := filepath.Join(dir, "durable.sock")
	worker := exec.Command("tmux", "-D", "-f", os.DevNull, "-S", socket)
	worker.Stderr = os.Stderr
	if err := worker.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = worker.Process.Signal(syscall.SIGTERM); _ = worker.Wait() }()
	waitFor := func(path string) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			if _, err := os.Stat(path); err == nil {
				return
			}
		}
		t.Fatalf("timed out waiting for %s", path)
	}
	waitFor(socket)
	started := call(cs, "bash", launch, false)
	var id int
	if _, err := fmt.Sscanf(started, "started durable job %d", &id); err != nil {
		t.Fatal(started)
	}
	args := map[string]any{"id": id}
	out := call(cs, "job_output", map[string]any{"id": id, "offset": 0, "wait_for": "initial-output", "wait": 5}, false)
	if !strings.Contains(out, "initial-output") {
		t.Fatal(out)
	}
	if err := server.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cs.Close()

	cs, _ = connect()
	if out := call(cs, "job_list", nil, false); !strings.Contains(out, "running (durable)") {
		t.Fatal(out)
	}
	if out := call(cs, "job_input", map[string]any{"id": id, "input": "hello"}, true); !strings.Contains(out, "do not accept input") {
		t.Fatal(out)
	}
	if err := cs.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(task+".release", nil, 0600); err != nil {
		t.Fatal(err)
	}
	waitFor(filepath.Join(dir, "jobs", strconv.Itoa(id)+".exit"))

	cs, _ = connect()
	if out := call(cs, "wait_for", map[string]any{"job": id, "timeout": 5}, false); !strings.Contains(out, "exited 23") {
		t.Fatal(out)
	}
	if out := call(cs, "job_output", args, false); !strings.Contains(out, "final-output") || strings.Contains(out, "initial-output") {
		t.Fatal(out)
	}
	if runs, err := os.ReadFile(task + ".runs"); err != nil || string(runs) != "run\n" {
		t.Fatalf("executions: %q, %v", runs, err)
	}
	call(cs, "job_kill", map[string]any{"id": id, "remove": true}, false)
	call(cs, "job_output", args, true)
}
