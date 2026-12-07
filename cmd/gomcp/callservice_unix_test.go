//go:build unix

package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Supply the same inherited listening fd and activation environment as
// systemd. The replacement MCP transport talks to the original pipe job.
func TestSocketWorkerSurvivesTransportRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	root, err := os.MkdirTemp("/tmp", "gomcp-call-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	socket := filepath.Join(root, "worker.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if err = os.Chmod(socket, 0600); err != nil {
		t.Fatal(err)
	}
	f, err := ln.File()
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	args := []string{"--data-dir", privateDir(t), "--job-backend", "pipe", "--shell", "sh -c"}
	// The shell only sets LISTEN_PID to its own PID and execs the argument vector.
	argv := append([]string{"-c", `export LISTEN_PID=$$; exec "$@"`, "sh", os.Args[0], "call-service"}, args...)
	worker := exec.Command("sh", argv...)
	worker.Env = append(os.Environ(), "GOMCP_TEST_MAIN=1", "LISTEN_FDS=1")
	worker.ExtraFiles = []*os.File{f}
	worker.Stderr = os.Stderr
	if err = worker.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = worker.Process.Kill(); _ = worker.Wait() }()
	t.Setenv("GOMCP_CALL_SOCKET", socket)
	submit, proc := restartClient(t, ctx, args...)
	out := restartCall(t, ctx, submit, "bash", map[string]any{"command": "read line; echo received-$line", "background": true, "timeout": 20})
	var id int
	if _, err = fmt.Sscanf(out, "started background job %d", &id); err != nil || id <= 0 {
		t.Fatal(out)
	}
	if err = proc.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	peer, _ := restartClient(t, ctx, args...)
	out = restartCall(t, ctx, peer, "job_input", map[string]any{"id": id, "input": "after-restart", "wait": 2})
	if !strings.Contains(out, "received-after-restart") {
		t.Fatal(out)
	}
	out = restartCall(t, ctx, peer, "job_output", map[string]any{"id": id, "offset": 0})
	if !strings.Contains(out, "exited 0") {
		t.Fatal(out)
	}
	restricted, _ := restartClient(t, ctx, append(args, "--read-only")...)
	reply, err := restricted.CallTool(ctx, &mcp.CallToolParams{Name: "list_directory"})
	if err != nil || !reply.IsError || !strings.Contains(reply.Content[0].(*mcp.TextContent).Text, "configuration differs") {
		t.Fatalf("policy mismatch: %+v, %v", reply, err)
	}
}
