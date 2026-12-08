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

// Supply the same inherited listening fd and activation environment as systemd.
func startSocketWorker(t *testing.T, args ...string) {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "gomcp-call-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	socket := filepath.Join(root, "worker.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	if err = os.Chmod(socket, 0600); err != nil {
		t.Fatal(err)
	}
	f, err := ln.File()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	// The shell only sets LISTEN_PID to its own PID and execs the argument vector.
	argv := append([]string{"-c", `export LISTEN_PID=$$; exec "$@"`, "sh", os.Args[0], "call-service"}, args...)
	worker := exec.Command("sh", argv...)
	worker.Env = append(os.Environ(), "GOMCP_TEST_MAIN=1", "LISTEN_FDS=1")
	worker.ExtraFiles = []*os.File{f}
	worker.Stderr = os.Stderr
	if err = worker.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = worker.Process.Kill(); _ = worker.Wait() })
	t.Setenv("GOMCP_CALL_SOCKET", socket)
}

// The replacement MCP transport talks to the original pipe job.
func TestSocketWorkerSurvivesTransportRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	args := []string{"--data-dir", privateDir(t), "--job-backend", "pipe", "--shell", "sh -c"}
	startSocketWorker(t, args...)
	submit, proc := restartClient(t, ctx, args...)
	out := restartCall(t, ctx, submit, "bash", map[string]any{"command": "read line; echo received-$line", "background": true, "timeout": 20})
	var id int
	if _, err := fmt.Sscanf(out, "started background job %d", &id); err != nil || id <= 0 {
		t.Fatal(out)
	}
	if err := proc.Process.Kill(); err != nil {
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

// Each connection's first forwarded call has ID 1. Cancel one while both
// are live and complete a later call out of order on the surviving stream.
func TestSocketWorkerKeepsCallsSeparate(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	dir, work := privateDir(t), t.TempDir()
	args := []string{"--data-dir", dir, "--read-only"}
	startSocketWorker(t, args...)
	first, _ := restartClient(t, ctx, args...)
	second, _ := restartClient(t, ctx, args...)
	db := workerTestDB(t, dir)

	startWait := func(ctx context.Context, client *mcp.ClientSession, name string) <-chan error {
		done := make(chan error, 1)
		go func() {
			path := filepath.Join(work, name)
			reply, err := client.CallTool(ctx, &mcp.CallToolParams{Name: "wait_for", Arguments: map[string]any{"file": path, "timeout": 30}})
			if err == nil && (reply.IsError || len(reply.Content) == 0 || !strings.Contains(reply.Content[0].(*mcp.TextContent).Text, path+" to exist: yes")) {
				err = fmt.Errorf("unexpected wait result for %s: %+v", name, reply.Content)
			}
			done <- err
		}()
		return done
	}
	request, abort := context.WithCancel(ctx)
	defer abort()
	canceled := startWait(request, first, "cancel-me")
	survivor := startWait(ctx, second, "release-me")
	untilRestart(t, func() bool {
		var calls, processes int
		err := db.QueryRowContext(ctx, "SELECT count(*), count(DISTINCT pid) FROM tool_calls WHERE tool='wait_for' AND NOT finished").Scan(&calls, &processes)
		return err == nil && calls == 2 && processes == 1
	})
	abort()
	select {
	case err := <-canceled:
		if err == nil {
			t.Fatal("canceled wait succeeded")
		}
	case <-ctx.Done():
		t.Fatal("canceled call did not return")
	}
	// The client SDK returns on local cancellation before the worker
	// finalizes the receipt. Wait for the worker's view before releasing B.
	untilRestart(t, func() bool {
		var n int
		err := db.QueryRowContext(ctx, "SELECT count(*) FROM tool_calls WHERE tool='wait_for' AND args LIKE '%cancel-me%' AND finished AND NOT ok AND error LIKE '%context canceled%'").Scan(&n)
		return err == nil && n == 1
	})
	if err := os.WriteFile(filepath.Join(work, "visible"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if out := restartCall(t, ctx, second, "list_directory", map[string]any{"path": work}); !strings.Contains(out, "visible") {
		t.Fatalf("reply to the later call: %s", out)
	}
	if err := os.WriteFile(filepath.Join(work, "release-me"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-survivor:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("surviving call did not finish")
	}
	var count, successes int
	if err := db.QueryRowContext(ctx, "SELECT count(*), count(CASE WHEN finished AND ok THEN 1 END) FROM tool_calls WHERE tool='wait_for'").Scan(&count, &successes); err != nil || count != 2 || successes != 1 {
		t.Fatalf("wait receipts: count=%d, successful=%d, err=%v", count, successes, err)
	}
}
