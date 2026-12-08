package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/seanmmitchell/gomcp/internal/audit"
	"github.com/seanmmitchell/gomcp/internal/tools"
)

func TestAuditMigrateCommand(t *testing.T) {
	dir := privateDir(t)
	t.Setenv("GOMCP_DATA_DIR", dir)
	t.Setenv("GOMCP_AUDIT_MIGRATE", "false")

	// Without migrations a new database is refused.
	os.WriteFile(filepath.Join(dir, "audit.db"), nil, 0o600)
	if code, _, errOut := runArgs("audit"); code != 1 || !strings.Contains(errOut, "gomcp audit migrate") {
		t.Errorf("audit on a database that is not set up: %d %q", code, errOut)
	}
	// The migrate command always migrates: told not to, it stops.
	for _, c := range []struct {
		env  string
		args []string
		says string
	}{
		{"false", []string{"audit", "migrate"}, "GOMCP_AUDIT_MIGRATE=false says"},
		{" Off", []string{"audit", "migrate"}, "GOMCP_AUDIT_MIGRATE=Off says"},
		{"false", []string{"audit", "migrate", "--audit-migrate=false"}, "--audit-migrate=false says"},
	} {
		t.Setenv("GOMCP_AUDIT_MIGRATE", c.env)
		code, out, errOut := runArgs(c.args...)
		if code != 1 || out != "" || !strings.Contains(errOut, "always migrates, and "+c.says) || !strings.Contains(errOut, "gomcp audit --audit-migrate=false") {
			t.Errorf("%v: %d %q %q", c.args, code, out, errOut)
		}
	}
	if code, _, _ := runArgs("audit"); code != 1 {
		t.Errorf("audit after audit migrate was told not to migrate: exit %d, want 1", code)
	}
	// Its help says so too, not that false only checks the schema.
	if _, _, errOut := runArgs("audit", "migrate", "-h"); strings.Contains(errOut, "false only checks") || !strings.Contains(errOut, "must stay true") {
		t.Errorf("audit migrate -h: %q", errOut)
	}
	if _, _, errOut := runArgs("audit", "-h"); !strings.Contains(errOut, "false only checks") {
		t.Errorf("audit -h: %q", errOut)
	}
	if code, out, errOut := runArgs("audit", "migrate", "--audit-migrate=true"); code != 0 || !strings.Contains(out, "applied 4 migration(s); the audit schema is at version 4") {
		t.Errorf("audit migrate: %d %q %q", code, out, errOut)
	}
	if code, out, errOut := runArgs("audit", "migrate", "--audit-migrate"); code != 0 || !strings.Contains(out, "up to date (version 4)") {
		t.Errorf("audit migrate again: %d %q %q", code, out, errOut)
	}
	if code, out, errOut := runArgs("audit"); code != 0 || !strings.Contains(out, "no tool calls") {
		t.Errorf("audit without migrating, after audit migrate: %d %q %q", code, out, errOut)
	}
	if code, _, _ := runArgs("audit", "migrate", "now"); code != 2 {
		t.Errorf("audit migrate now: exit %d, want 2", code)
	}
	// migrate comes first: after a flag it is not taken for a filter.
	if code, out, errOut := runArgs("audit", "--since", "1h", "migrate"); code != 2 || out != "" || !strings.Contains(errOut, `unexpected argument "migrate"`) {
		t.Errorf("audit --since 1h migrate: %d %q %q", code, out, errOut)
	}
	if code, _, errOut := runArgs("audit", "migrate", "--audit-db", "off"); code != 1 || !strings.Contains(errOut, "off") {
		t.Errorf("audit migrate with the log off: %d %q", code, errOut)
	}
}

func TestAuditFlags(t *testing.T) {
	parse := func(args ...string) options {
		t.Helper()
		var o options
		if err := flagSet("serve", &o, &bytes.Buffer{}).Parse(args); err != nil {
			t.Fatal(err)
		}
		return o
	}
	o := parse()
	if cfg := o.toolsConfig(nil); cfg.AuditRequired || cfg.AuditAllHosts || cfg.AuditLogDetails || !o.auditMigrate {
		t.Errorf("defaults: required %v, all hosts %v, details %v, migrate %v", cfg.AuditRequired, cfg.AuditAllHosts, cfg.AuditLogDetails, o.auditMigrate)
	}
	t.Setenv("GOMCP_AUDIT_REQUIRED", "1")
	t.Setenv("GOMCP_AUDIT_LOG_ALL_HOSTS", "true")
	t.Setenv("GOMCP_AUDIT_LOG_DETAILS", "yes")
	t.Setenv("GOMCP_AUDIT_MIGRATE", "false")
	o = parse()
	if cfg := o.toolsConfig(nil); !cfg.AuditRequired || !cfg.AuditAllHosts || !cfg.AuditLogDetails || o.auditMigrate {
		t.Errorf("from the environment: required %v, all hosts %v, details %v, migrate %v", cfg.AuditRequired, cfg.AuditAllHosts, cfg.AuditLogDetails, o.auditMigrate)
	}
	// An empty value keeps a default of true; one that is neither true nor
	// false is an error, unless the flag is given.
	for v, want := range map[string]bool{"": true, " ": true, "0": false, "off": false, "No": false, "on": true} {
		t.Setenv("GOMCP_AUDIT_MIGRATE", v)
		var o options
		fs := flagSet("serve", &o, &bytes.Buffer{})
		if err := fs.Parse(nil); err != nil {
			t.Fatal(err)
		}
		if err := o.checkEnv(fs); err != nil || o.auditMigrate != want {
			t.Errorf("GOMCP_AUDIT_MIGRATE=%q: migrate %v (%v), want %v", v, o.auditMigrate, err, want)
		}
	}
	t.Setenv("GOMCP_DATA_DIR", privateDir(t))
	t.Setenv("GOMCP_AUDIT_MIGRATE", "ture")
	for _, args := range [][]string{{"audit"}, {"audit", "migrate"}, {"tools"}} {
		if code, _, errOut := runArgs(args...); code != 1 || !strings.Contains(errOut, `GOMCP_AUDIT_MIGRATE="ture"`) {
			t.Errorf("%v with GOMCP_AUDIT_MIGRATE=ture: %d %q", args, code, errOut)
		}
	}
	t.Setenv("GOMCP_AUDIT_MIGRATE", "false")
	if o = parse("--audit-migrate", "--audit-required=false"); !o.auditMigrate || o.auditRequired {
		t.Errorf("flags beat the environment: migrate %v, required %v", o.auditMigrate, o.auditRequired)
	}

	if code, _, errOut := runArgs("serve", "--audit-db", "off", "--audit-required"); code != 1 || !strings.Contains(errOut, "--audit-required needs the audit log") {
		t.Errorf("--audit-required without an audit log: %d %q", code, errOut)
	}
}

// gomcp audit lists every host's calls (--host picks one) and prints
// stored values escaped.
func TestAuditCommandHostsAndEscapes(t *testing.T) {
	dir := privateDir(t)
	t.Setenv("GOMCP_DATA_DIR", dir)
	st, err := audit.Open(context.Background(), audit.Options{Driver: "sqlite", DSN: filepath.Join(dir, "audit.db"), MaxOutput: -1, MaxArgs: -1})
	if err != nil {
		t.Fatal(err)
	}
	st.Record(context.Background(), tools.CallRecord{Started: time.Now(), Host: "h1", Tool: "bash", Args: `{"command":"uptime"}`, OK: true,
		Client: "evil\n2\t2026-12-06 09:00:00\th2\tbash\tok", Output: "up\x1b[2J\x1b]0;owned\x07 3 days\nid: 9"})
	st.Record(context.Background(), tools.CallRecord{Started: time.Now(), Host: "h2", Tool: "read_file", Args: `{"path":"/x"}`, Error: "no such file"})
	st.Close()

	code, out, errOut := runArgs("audit")
	if code != 0 || strings.Count(out, "\n") != 3 || !strings.Contains(out, "h1") || !strings.Contains(out, "h2") || strings.ContainsAny(out, "\x1b\t") {
		t.Fatalf("audit: %d %q %q", code, out, errOut)
	}
	if _, out, _ := runArgs("audit", "--host", "h2"); strings.Contains(out, "uptime") || !strings.Contains(out, "read_file") {
		t.Errorf("audit --host h2:\n%s", out)
	}
	_, out, _ = runArgs("audit", "--id", "1")
	if strings.ContainsAny(out, "\x1b\x07\t") || !strings.Contains(out, `up\x1b[2J\x1b]0;owned\x07 3 days`) || !strings.Contains(out, "\n  id: 9") {
		t.Errorf("audit --id 1:\n%s", out)
	}
}

// TestHelperServe runs the CLI for stdio integration tests.
func TestHelperServe(t *testing.T) {
	args := os.Getenv("GOMCP_TEST_HELPER_SERVE")
	if args == "" {
		return
	}
	os.Exit(run(context.Background(), strings.Split(args, "\n"), os.Stdout, os.Stderr))
}

// Killing the execution process interrupts its original receipt. The
// transport stays up and can report the loss without resubmitting the wait.
func TestKilledCallIsAudited(t *testing.T) {
	t.Setenv("GOMCP_CALL_SOCKET", "")
	dir := privateDir(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cs, front := restartClient(t, ctx, "--data-dir", dir, "--job-backend", "pipe")
	st, err := audit.Open(ctx, audit.Options{Driver: "sqlite", DSN: filepath.Join(dir, "audit.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	done := make(chan string, 1)
	go func() {
		reply, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "wait_for", Arguments: map[string]any{"file": filepath.Join(dir, "never-created"), "timeout": 25}})
		if err != nil || !reply.IsError || len(reply.Content) == 0 {
			done <- ""
			return
		}
		done <- reply.Content[0].(*mcp.TextContent).Text
	}()
	query := tools.AuditQuery{Tool: "wait_for"}
	var original tools.CallRecord
	untilRestart(t, func() bool {
		rows, err := st.Query(ctx, query)
		if err != nil || len(rows) != 1 {
			return false
		}
		original = rows[0]
		return original.State == tools.StateRunning
	})
	// This private database belongs to the test and contains exactly one
	// call. Only its worker, never the test or transport, may be stopped.
	if original.PID <= 1 || original.PID == front.Process.Pid || original.PID == os.Getpid() || original.Client != "restart-test 1" {
		t.Fatalf("unexpected worker: %+v", original)
	}
	worker, err := os.FindProcess(original.PID)
	if err != nil {
		t.Fatal(err)
	}
	defer worker.Release()
	if err := worker.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case reason := <-done:
		if !strings.Contains(reason, "worker disconnected") {
			t.Fatalf("lost worker reply: %q", reason)
		}
	case <-ctx.Done():
		t.Fatal("transport did not report the lost worker")
	}
	untilRestart(t, func() bool {
		rows, err := st.Query(ctx, query)
		return err == nil && len(rows) == 1 && rows[0].ID == original.ID && rows[0].State == tools.StateInterrupted
	})
	if out := restartCall(t, ctx, cs, "guest_health", nil); !strings.Contains(out, "active calls=0") {
		t.Fatal(out)
	}
	// A new forwarded call on the same live transport needs a new worker.
	// Make the interrupted wait's condition true. It must never be replayed.
	path := filepath.Join(dir, "never-created")
	restartCall(t, ctx, cs, "write_file", map[string]any{"path": path, "content": "replacement worker", "append": true})
	if b, err := os.ReadFile(path); err != nil || string(b) != "replacement worker" {
		t.Fatalf("new worker output: %q, %v", b, err)
	}
	writes, err := st.Query(ctx, tools.AuditQuery{Tool: "write_file"})
	if err != nil || len(writes) != 1 || !writes[0].OK || writes[0].PID == front.Process.Pid {
		t.Fatalf("replacement worker receipt: %+v, %v", writes, err)
	}
	if rows, err := st.Query(ctx, query); err != nil || len(rows) != 1 || rows[0].ID != original.ID || rows[0].State != tools.StateInterrupted {
		t.Fatalf("interrupted wait after worker replacement: %+v, %v", rows, err)
	}
	t.Setenv("GOMCP_DATA_DIR", dir)
	if _, out, _ := runArgs("audit", "--id", strconv.FormatInt(original.ID, 10)); !strings.Contains(out, "INTERRUPTED") || !strings.Contains(out, "never-created") {
		t.Fatal(out)
	}
}

// privateDir is a t.TempDir that gomcp accepts as a data or database
// directory: t.TempDir is group-writable under umask 002.
func privateDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}
