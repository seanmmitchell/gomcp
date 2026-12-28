package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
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
	return restartClientLogged(t, ctx, nil, args...)
}

func restartClientLogged(t *testing.T, ctx context.Context, stderr io.Writer, args ...string) (*mcp.ClientSession, *exec.Cmd) {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"serve"}, args...)...)
	// TestMain cleared the host's settings, so what is here is the test's own
	// (t.Setenv) and must reach the child.
	cmd.Env = append(os.Environ(), "GOMCP_TEST_MAIN=1")
	cmd.Stderr = stderr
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

func startRecoverySession(t *testing.T, ctx context.Context, c *mcp.ClientSession, topic string) string {
	t.Helper()
	out := restartCall(t, ctx, c, "session_start", map[string]any{"topic": topic})
	id := regexp.MustCompile("s[0-9a-f]{12}").FindString(out)
	if id == "" {
		t.Fatalf("no session ID in %q", out)
	}
	return id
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
	logs, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close()
	logged := make(chan string, 1)
	go func() { b, _ := io.ReadAll(logs); logged <- string(b) }()
	args = append(args, "--log-level", "error")
	submit, proc := restartClientLogged(t, ctx, writer, args...)
	writer.Close()
	health := restartCall(t, ctx, submit, "guest_health", nil)
	if !strings.Contains(health, "0 open") || !strings.Contains(health, "active calls=0, execution processes=0, active sessions=0") {
		t.Fatal(health)
	}
	id := startRecoverySession(t, ctx, submit, "restart recovery")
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
	stateless, _ := restartClient(t, ctx, "--data-dir", dir, "--mode", "stateless")
	if text := restartCall(t, ctx, stateless, "guest_health", nil); !strings.Contains(text, "1 open") || !strings.Contains(text, "active sessions=1") {
		t.Fatal(text)
	}
	if err := proc.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case text := <-logged:
		if strings.Contains(text, "level=INFO") {
			t.Fatalf("worker ignored --log-level: %s", text)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("worker held the dead transport's stderr open")
	}
	reconnected, _ := restartClient(t, ctx, append(args, "--audit-retention", "1ms")...)
	if s := restartCall(t, ctx, reconnected, "session_list", nil); !strings.Contains(s, id) {
		t.Fatal(s)
	}
	health = restartCall(t, ctx, reconnected, "guest_health", nil)
	if !strings.Contains(health, "1 open") {
		t.Fatal(health)
	}
	if !strings.Contains(health, "active calls=2, execution processes=1, active sessions=1") {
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

// Both workers use the same session, and one worker owns a second session.
// Each count changes independently as the disconnected worker finishes calls.
func TestGuestHealthCountsWorkersAndSessions(t *testing.T) {
	t.Setenv("GOMCP_CALL_SOCKET", "")
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	args := []string{"--data-dir", privateDir(t), "--mode", "stateful", "--read-only"}
	first, proc := restartClient(t, ctx, args...)
	second, _ := restartClient(t, ctx, args...)
	shared := startRecoverySession(t, ctx, first, "shared work")
	separate := startRecoverySession(t, ctx, first, "separate work")

	work := t.TempDir()
	startWait := func(client *mcp.ClientSession, session, name string) {
		path := filepath.Join(work, name)
		t.Cleanup(func() { _ = os.WriteFile(path, nil, 0600) })
		go func() {
			_, _ = client.CallTool(ctx, &mcp.CallToolParams{Name: "wait_for", Arguments: map[string]any{"session": session, "file": path, "timeout": 35}})
		}()
	}
	startWait(first, shared, "first-shared")
	startWait(first, separate, "first-separate")
	startWait(second, shared, "second-shared")
	check := func(calls, processes, sessions int) {
		t.Helper()
		want := fmt.Sprintf("active calls=%d, execution processes=%d, active sessions=%d", calls, processes, sessions)
		var last string
		defer func() {
			if t.Failed() {
				t.Logf("wanted %s; last health report:\n%s", want, last)
			}
		}()
		untilRestart(t, func() bool {
			last = restartCall(t, ctx, second, "guest_health", nil)
			return strings.Contains(last, want+"\n") && strings.Contains(last, "2 open")
		})
	}
	release := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(work, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	check(3, 2, 2)
	if err := proc.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	check(3, 2, 2)
	release("first-separate")
	check(2, 2, 1)
	release("first-shared")
	check(1, 1, 1)
	release("second-shared")
	check(0, 0, 0)
}

func TestBackgroundJobHealthAfterRestart(t *testing.T) {
	t.Setenv("GOMCP_CALL_SOCKET", "")
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	dir, work := privateDir(t), privateDir(t)
	shell, command := "sh -c", "while [ ! -f release ]; do sleep 0.1; done"
	if runtime.GOOS == "windows" {
		shell = "powershell.exe -NoProfile -NonInteractive -Command"
		command = "while (!(Test-Path release)) { Start-Sleep -Milliseconds 100 }"
	}
	args := []string{"--data-dir", dir, "--shell", shell, "--job-backend", "pipe"}
	release := filepath.Join(work, "release")
	defer os.WriteFile(release, nil, 0600)
	cs, proc := restartClient(t, ctx, args...)
	out := restartCall(t, ctx, cs, "bash", map[string]any{"background": true, "command": command, "cwd": work, "timeout": 30})
	if !strings.Contains(out, "started background job 1") {
		t.Fatal(out)
	}
	if err := proc.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	front, _ := restartClient(t, ctx, args...)
	jobCount := regexp.MustCompile(`(?m)^jobs:\s+(\d+) running$`)
	check := func(want string) bool {
		health := restartCall(t, ctx, front, "guest_health", nil)
		m := jobCount.FindStringSubmatch(health)
		return len(m) == 2 && m[1] == want && strings.Contains(health, "active calls=0")
	}
	untilRestart(t, func() bool { return check("1") })
	if err := os.WriteFile(release, nil, 0600); err != nil {
		t.Fatal(err)
	}
	untilRestart(t, func() bool { return check("0") })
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
	cfg := newCallClient(t.Context(), tools.Config{DataDir: dir, Audit: a}, db, "", slog.LevelInfo).cfg
	policy, err := cfg.fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "output")
	args, _ := json.Marshal(map[string]any{"path": path, "content": "once", "append": true})
	f, _ := json.Marshal(workerFrame{ID: 7, Call: &tools.Invocation{Tool: "write_file", Arguments: args}})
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

// A retransmitted or older call ID ends that stream. The earlier accepted
// call must run exactly once even when the second frame arrives immediately.
func TestWorkerRejectsNonIncreasingCallIDs(t *testing.T) {
	for _, next := range []uint64{7, 6} {
		t.Run(fmt.Sprintf("7_then_%d", next), func(t *testing.T) {
			cfg := workerConfig{Config: tools.Config{DataDir: privateDir(t)}}
			policy, err := cfg.fingerprint()
			if err != nil {
				t.Fatal(err)
			}
			var wire bytes.Buffer
			enc := json.NewEncoder(&wire)
			if err := enc.Encode(workerHello{Policy: policy}); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "output")
			for i, id := range []uint64{7, next} {
				args, err := json.Marshal(map[string]any{"path": path, "content": strconv.Itoa(i), "append": true})
				if err != nil {
					t.Fatal(err)
				}
				if err := enc.Encode(workerFrame{ID: id, Call: &tools.Invocation{Tool: "write_file", Arguments: args}}); err != nil {
					t.Fatal(err)
				}
			}
			err = serveCalls(t.Context(), cfg, tools.NewExecutor(cfg.Config), json.NewDecoder(&wire), json.NewEncoder(io.Discard))
			if err == nil || !strings.Contains(err.Error(), "invalid call sequence") {
				t.Fatalf("out-of-sequence handoff: %v", err)
			}
			if b, err := os.ReadFile(path); err != nil || string(b) != "0" {
				t.Fatalf("expected only the first append, got %q, %v", b, err)
			}
		})
	}
}

// Hold SQLite's writer lock across a complete handoff. The first receipt
// cannot exist until after the transport disconnects.
func TestWorkerDisconnectBeforeAuditBegin(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	dir := privateDir(t)
	settings := state{dataDir: dir, auditDB: "sqlite", auditMigrate: true, auditOutput: 1024}
	observer, err := openAudit(ctx, settings, settings.auditOutput, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	lock, err := workerTestDB(t, dir).Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err := lock.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	defer lock.ExecContext(context.Background(), "ROLLBACK")

	cfg := tools.Config{DataDir: dir, Transport: "stdio", AuditRequired: true}
	front := newCallClient(ctx, cfg, settings, "", slog.LevelError)
	defer front.close()
	path := filepath.Join(t.TempDir(), "output")
	args, err := json.Marshal(map[string]any{"path": path, "content": "once", "append": true})
	if err != nil {
		t.Fatal(err)
	}
	call := tools.Invocation{Tool: "write_file", Client: "original-client", Arguments: args}
	if _, _, err := front.send(ctx, workerFrame{Call: &call}, nil, make(chan workerReply, 1)); err != nil {
		t.Fatal(err)
	}
	front.close()
	query := tools.AuditQuery{Tool: call.Tool}
	if rows, err := observer.Query(ctx, query); err != nil || len(rows) != 0 {
		t.Fatalf("before releasing the write lock: receipts=%+v, err=%v", rows, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("call ran before its required receipt was written: stat error %v", err)
	}
	if _, err := lock.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	untilRestart(t, func() bool {
		rows, err := observer.Query(ctx, query)
		return err == nil && len(rows) == 1 && rows[0].OK && rows[0].Client == call.Client
	})
	if b, err := os.ReadFile(path); err != nil || string(b) != "once" {
		t.Fatalf("expected one append from the disconnected client, got %q, %v", b, err)
	}
}

// A worker can stay alive and stop reading. A partial write must not hold
// the pending-call mutex, block a queued caller's cancellation or prevent shutdown.
func TestStalledWorkerWrite(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		client := newCallClient(t.Context(), tools.Config{}, state{}, "", slog.LevelInfo)
		local, peer := net.Pipe()
		t.Cleanup(func() { peer.Close(); client.close() })
		s := &workerStream{conn: local, enc: json.NewEncoder(local), pending: make(map[uint64]chan workerReply)}
		client.stream = s
		go client.read(s, json.NewDecoder(local))
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { _, err := client.run(ctx, tools.Invocation{Tool: "wait_for"}); done <- err }()
		// Read just the first byte so the writer definitely holds a partial frame.
		if _, err := io.ReadFull(peer, make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		queued, stop := context.WithTimeout(t.Context(), 50*time.Millisecond)
		queuedDone := make(chan error, 1)
		go func() { _, err := client.run(queued, tools.Invocation{Tool: "wait_for"}); queuedDone <- err }()
		select {
		case err := <-queuedDone:
			if err != context.DeadlineExceeded {
				t.Fatalf("queued write: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("queued caller remained blocked after its deadline")
		}
		stop()
		if shutdown {
			closed := make(chan struct{})
			go func() { client.close(); close(closed) }()
			select {
			case <-closed:
			case <-time.After(2 * time.Second):
				t.Fatal("shutdown blocked on a stalled worker")
			}
		} else {
			cancel()
		}
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "audit_log") {
				t.Fatalf("partial frame: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("writer remained blocked")
		}
		cancel()
	}
}

func TestForwardedRequestCancellation(t *testing.T) {
	dir := privateDir(t)
	db := state{dataDir: dir, auditDB: "sqlite", auditMigrate: true}
	a, err := openAudit(t.Context(), db, 1024, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	client := newCallClient(t.Context(), tools.Config{DataDir: dir, Audit: a, Transport: "http"}, db, "", slog.LevelError)
	defer client.close()
	request, abort := context.WithCancel(t.Context())
	defer abort()
	ctx := tools.WithRequest(request)
	args, _ := json.Marshal(map[string]any{"file": filepath.Join(t.TempDir(), "absent"), "timeout": 20})
	done := make(chan error, 1)
	go func() { _, err := client.run(ctx, tools.Invocation{Tool: "wait_for", Arguments: args}); done <- err }()
	untilRestart(t, func() bool {
		rows, err := a.Query(t.Context(), tools.AuditQuery{Tool: "wait_for"})
		return err == nil && len(rows) == 1
	})
	abort()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("wait succeeded after cancellation")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancel did not reach worker")
	}
	rows, err := a.Query(t.Context(), tools.AuditQuery{Tool: "wait_for"})
	if err != nil || len(rows) != 1 || !strings.Contains(rows[0].Error, tools.ErrClientGone.Error()) {
		t.Fatalf("cancellation receipt: %+v, %v", rows, err)
	}
}

func TestWorkerPolicySnapshotsAuditCredential(t *testing.T) {
	path := filepath.Join(t.TempDir(), "database")
	cfg := state{auditDB: "postgres", auditDSNFile: path}
	resolve := func(value string) workerConfig {
		t.Helper()
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
		st, err := cfg.resolveAuditFile()
		if err != nil {
			t.Fatal(err)
		}
		return newCallClient(t.Context(), tools.Config{}, st, "", slog.LevelInfo).cfg
	}
	worker := resolve("database-a")
	a, err := worker.fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	front := resolve("database-b")
	b, err := front.fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	stillA, err := worker.fingerprint()
	if err != nil || a == b || a != stillA {
		t.Fatalf("rotating the credential did not distinguish the running worker: %v", err)
	}
}

func TestAutomaticWorkerRequiresStockUnit(t *testing.T) {
	const path = "/etc/systemd/system/gomcp.service"
	props := "FragmentPath=" + path + "\nDropInPaths=\nNeedDaemonReload=no\n"
	if !stockUnit(props, path) {
		t.Fatal("stock units should use the independent worker")
	}
	for _, edited := range []string{strings.Replace(props, "DropInPaths=", "DropInPaths=/etc/systemd/system/gomcp.service.d/policy.conf", 1), strings.Replace(props, "=no", "=yes", 1), strings.Replace(props, path, "/run/systemd/system/gomcp.service", 1), strings.Replace(props, "DropInPaths=\n", "", 1)} {
		if stockUnit(edited, path) {
			t.Fatalf("unknown or modified unit accepted: %s", edited)
		}
	}
}
