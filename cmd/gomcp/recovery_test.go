package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/seanmmitchell/gomcp/internal/tools"
)

func restartClient(t *testing.T, ctx context.Context, args ...string) (*mcp.ClientSession, *exec.Cmd) {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"serve"}, args...)...)
	cmd.Env = append(os.Environ(), "GOMCP_TEST_MAIN=1")
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "restart-test", Version: "1"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs, cmd
}
func restartCall(t *testing.T, ctx context.Context, c *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	r, err := c.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	if r.IsError || len(r.Content) == 0 {
		t.Fatalf("%s: %+v", name, r.Content)
	}
	return r.Content[0].(*mcp.TextContent).Text
}
func untilRestart(t *testing.T, fn func() bool) {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(40 * time.Millisecond) {
		if fn() {
			return
		}
	}
	t.Fatal("timed out waiting for the recorded call")
}

// Exercise real MCP processes, including discovery of IDs whose transport
// replies were lost. Both calls are submitted only once, before the kill.
func TestRecoverShellWaitAndSession(t *testing.T) {
	t.Setenv("GOMCP_CALL_SOCKET", "")
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	dir, work := privateDir(t), privateDir(t)
	shell, command := "sh -c", "echo once >> runs; while [ ! -f release ]; do sleep 0.1; done; echo original-shell-output"
	if runtime.GOOS == "windows" {
		shell = "powershell.exe -NoProfile -NonInteractive -Command"
		command = "Add-Content runs once; while (!(Test-Path release)) { Start-Sleep -Milliseconds 100 }; Write-Output original-shell-output"
	}
	args := []string{"--data-dir", dir, "--workspace-dir", work, "--mode", "stateful", "--shell", shell, "--job-backend", "pipe"}
	submit, proc := restartClient(t, ctx, args...)
	health := restartCall(t, ctx, submit, "guest_health", nil)
	if !strings.Contains(health, "0 open") || !strings.Contains(health, "active calls=0, execution processes=0, active sessions=0") {
		t.Fatal(health)
	}
	id := regexp.MustCompile("s[0-9a-f]{12}").FindString(restartCall(t, ctx, submit, "session_start", map[string]any{"topic": "restart recovery"}))
	if id == "" {
		t.Fatal("no session ID")
	}
	release := filepath.Join(work, id, "release")
	t.Cleanup(func() { _ = os.WriteFile(release, nil, 0600) })
	for tool, input := range map[string]map[string]any{
		"bash":     {"command": command, "timeout": 30, "session": id},
		"wait_for": {"file": "release", "timeout": 30, "session": id},
	} {
		go func() { _, _ = submit.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: input}) }()
	}
	peer, _ := restartClient(t, ctx, args...)
	runs := filepath.Join(work, id, "runs")
	untilRestart(t, func() bool { b, _ := os.ReadFile(runs); return strings.TrimSpace(string(b)) == "once" })
	// Wait for both acceptances before killing the transport. A replacement
	// must keep the same audit IDs all the way through completion.
	ids := make(map[string]int)
	for _, name := range []string{"bash", "wait_for"} {
		untilRestart(t, func() bool {
			table := restartCall(t, ctx, peer, "audit_log", map[string]any{"session": id, "tool": name, "in_session": id})
			rows := strings.Split(table, "\n")
			if len(rows) < 3 {
				return false
			}
			fields := strings.Fields(rows[1])
			if len(fields) == 0 {
				return false
			}
			n, err := strconv.Atoi(fields[0])
			if err != nil {
				return false
			}
			ids[name] = n
			return true
		})
	}
	if err := proc.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	reconnected, _ := restartClient(t, ctx, args...)
	if s := restartCall(t, ctx, reconnected, "session_list", nil); !strings.Contains(s, id) {
		t.Fatal(s)
	}
	health = restartCall(t, ctx, reconnected, "guest_health", nil)
	if !strings.Contains(health, "1 open") {
		t.Fatal(health)
	}
	if (runtime.GOOS == "linux" || runtime.GOOS == "windows") && !strings.Contains(health, "active calls=2, execution processes=1, active sessions=1") {
		t.Fatal(health)
	}
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for name, n := range ids {
		want := "original-shell-output"
		if name == "wait_for" {
			want = ": yes"
		}
		untilRestart(t, func() bool {
			row := restartCall(t, ctx, reconnected, "audit_log", map[string]any{"session": id, "id": n})
			return strings.Contains(row, "output:") && strings.Contains(strings.Split(row, "output:")[1], want)
		})
		table := restartCall(t, ctx, reconnected, "audit_log", map[string]any{"session": id, "tool": name, "in_session": id})
		if !strings.Contains(table, "[1 calls,") {
			t.Fatal(table)
		}
	}
	b, err := os.ReadFile(runs)
	if err != nil || strings.TrimSpace(string(b)) != "once" {
		t.Fatalf("shell executions: %q, %v", b, err)
	}
	health = restartCall(t, ctx, reconnected, "guest_health", nil)
	if !strings.Contains(health, "active calls=0, execution processes=0, active sessions=0") {
		t.Fatal(health)
	}
}

// A transport can die before the worker has even decoded its request. A torn
// frame starts nothing. A whole frame followed immediately by EOF runs once.
func TestCallHandoffAtDisconnect(t *testing.T) {
	dir := privateDir(t)
	db := state{dataDir: dir, auditDB: "sqlite", auditMigrate: true}
	a, err := openAudit(t.Context(), db, 1024, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	cfg := newCallClient(t.Context(), tools.Config{DataDir: dir, Audit: a}, db, "").cfg
	policy, err := cfg.fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "output")
	args, _ := json.Marshal(map[string]any{"path": path, "content": "once", "append": true})
	f, _ := json.Marshal(workerFrame{7, &tools.Invocation{Tool: "write_file", Arguments: args}})
	for _, whole := range []bool{false, true} {
		var wire bytes.Buffer
		if err := json.NewEncoder(&wire).Encode(workerHello{Policy: policy}); err != nil {
			t.Fatal(err)
		}
		if whole {
			wire.Write(f)
		} else {
			wire.Write(f[:len(f)-1])
		}
		err := serveCalls(t.Context(), cfg, tools.NewExecutor(cfg.Config), json.NewDecoder(&wire), json.NewEncoder(io.Discard))
		rows, qerr := a.Query(t.Context(), tools.AuditQuery{Tool: "write_file"})
		if qerr != nil {
			t.Fatal(qerr)
		}
		if !whole {
			if err == nil || len(rows) != 0 {
				t.Fatalf("partial handoff: %v, %v", err, rows)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("partial handoff created output")
			}
		} else {
			b, rerr := os.ReadFile(path)
			if err != nil || rerr != nil || len(rows) != 1 || !rows[0].OK || string(b) != "once" {
				t.Fatalf("complete handoff: %q, %v, %v, %+v", b, err, rerr, rows)
			}
		}
	}
}
