package main

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/seanmmitchell/gomcp/internal/audit"
	"github.com/seanmmitchell/gomcp/internal/tools"
)

func TestAuditMigrateCommand(t *testing.T) {
	dir := privateDir(t)
	t.Setenv("GOMCP_DATA_DIR", dir)
	t.Setenv("GOMCP_AUDIT_MIGRATE", "false") // the migrate command migrates anyway

	// Without migrations a new database is refused.
	os.WriteFile(filepath.Join(dir, "audit.db"), nil, 0o600)
	if code, _, errOut := runArgs("audit"); code != 1 || !strings.Contains(errOut, "gomcp audit migrate") {
		t.Errorf("audit on a database that is not set up: %d %q", code, errOut)
	}
	if code, out, errOut := runArgs("audit", "migrate"); code != 0 || !strings.Contains(out, "applied 3 migration(s); the audit schema is at version 3") {
		t.Errorf("audit migrate: %d %q %q", code, out, errOut)
	}
	if code, out, errOut := runArgs("audit", "migrate"); code != 0 || !strings.Contains(out, "up to date (version 3)") {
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
	// An empty or unknown value keeps a default of true.
	for v, want := range map[string]bool{"": true, " ": true, "ture": true, "0": false, "off": false, "No": false, "on": true} {
		t.Setenv("GOMCP_AUDIT_MIGRATE", v)
		if o := parse(); o.auditMigrate != want {
			t.Errorf("GOMCP_AUDIT_MIGRATE=%q: migrate %v, want %v", v, o.auditMigrate, want)
		}
	}
	t.Setenv("GOMCP_AUDIT_MIGRATE", "false")
	if o = parse("--audit-migrate", "--audit-required=false"); !o.auditMigrate || o.auditRequired {
		t.Errorf("flags beat the environment: migrate %v, required %v", o.auditMigrate, o.auditRequired)
	}

	t.Setenv("GOMCP_DATA_DIR", privateDir(t))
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

// TestHelperServe is gomcp serve, started by TestKilledCallIsAudited.
func TestHelperServe(t *testing.T) {
	args := os.Getenv("GOMCP_TEST_HELPER_SERVE")
	if args == "" {
		return
	}
	os.Exit(run(context.Background(), strings.Split(args, "\n"), os.Stdout, os.Stderr))
}

// A call that kills gomcp still leaves its record: it was written before
// the command ran, and shows as interrupted.
func TestKilledCallIsAudited(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("kills the server with kill -9 $PPID from bash")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not installed")
	}
	dir := privateDir(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperServe$")
	cmd.Env = append(os.Environ(), "GOMCP_TEST_HELPER_SERVE="+strings.Join([]string{"serve", "--data-dir", dir,
		"--job-backend", "pipe", "--tmux-socket", "gomcp-test-killed", "--log-level", "error"}, "\n"))
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	replies := bufio.NewReader(stdout)
	io.WriteString(stdin, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"e2e","version":"1"}}}`+"\n")
	if line, err := replies.ReadString('\n'); err != nil || !strings.Contains(line, `"id":1`) {
		t.Fatalf("initialize: %q %v; stderr: %s", line, err, stderr.String())
	}
	io.WriteString(stdin, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n")
	io.WriteString(stdin, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"bash","arguments":{"command":"echo started; kill -9 $PPID"}}}`+"\n")
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	select {
	case err := <-waited:
		if err == nil {
			t.Fatalf("gomcp exited cleanly; stderr: %s", stderr.String())
		}
	case <-time.After(60 * time.Second):
		t.Fatalf("gomcp was not killed; stderr: %s", stderr.String())
	}

	st, err := audit.Open(context.Background(), audit.Options{Driver: "sqlite", DSN: filepath.Join(dir, "audit.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	recs, err := st.Query(context.Background(), tools.AuditQuery{Failed: true})
	if err != nil || len(recs) != 1 {
		t.Fatalf("records of failed or unfinished calls: %+v (%v)", recs, err)
	}
	r := recs[0]
	if r.Tool != "bash" || !strings.Contains(r.Args, "kill -9 $PPID") || r.State != tools.StateInterrupted || r.PID != cmd.Process.Pid || r.Client != "e2e 1" {
		t.Errorf("the record of the call that killed gomcp: %+v", r)
	}
	t.Setenv("GOMCP_DATA_DIR", dir)
	if _, out, _ := runArgs("audit", "--id", "1"); !strings.Contains(out, "INTERRUPTED") || !strings.Contains(out, "kill -9") {
		t.Errorf("gomcp audit --id 1:\n%s", out)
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
