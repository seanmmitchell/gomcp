package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/seanmmitchell/gomcp/internal/audit"
	"github.com/seanmmitchell/gomcp/internal/tools"
)

func runArgs(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run(context.Background(), args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestCommands(t *testing.T) {
	if code, out, _ := runArgs("version"); code != 0 || !strings.HasPrefix(out, "gomcp ") {
		t.Errorf("version: %d %q", code, out)
	}
	if code, out, _ := runArgs("token"); code != 0 || len(strings.TrimSpace(out)) != 64 {
		t.Errorf("token: %d %q", code, out)
	}
	code, out, _ := runArgs("tools", "--read-only")
	if code != 0 || !strings.Contains(out, "guest_health") || strings.Count(out, "\n") != 24 { // a header and every tool, the session tools too (off)
		t.Errorf("tools: %d\n%s", code, out)
	}
	if !strings.Contains(out, "bash            no") {
		t.Errorf("--read-only left bash on:\n%s", out)
	}
	if code, _, _ := runArgs("tools", "--disable", "nope"); code != 1 {
		t.Errorf("tools --disable nope: exit %d, want 1", code)
	}
	if code, out, _ := runArgs("help"); code != 0 || !strings.Contains(out, "Usage:") {
		t.Errorf("help: %d", code)
	}
	if code, _, errOut := runArgs("frobnicate"); code != 2 || !strings.Contains(errOut, "unknown command") {
		t.Errorf("unknown command: %d %q", code, errOut)
	}
	if code, _, _ := runArgs("serve", "--no-such-flag"); code != 2 {
		t.Errorf("bad flag: exit %d, want 2", code)
	}
	if code, _, errOut := runArgs("serve", "--http", "127.0.0.1:0"); code != 1 || !strings.Contains(errOut, "bearer token") {
		t.Errorf("--http without a token: %d %q", code, errOut)
	}
	if code, _, errOut := runArgs("serve", "--log-level", "loud"); code != 1 || !strings.Contains(errOut, "log-level") {
		t.Errorf("bad log level: %d %q", code, errOut)
	}
}

func TestReadToken(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "token")
	os.WriteFile(file, []byte("  abc123\n"), 0o600)
	if got, err := readToken("", file); err != nil || got != "abc123" {
		t.Errorf("token file: %q %v", got, err)
	}
	if _, err := readToken("x", file); err == nil {
		t.Error("both a token and a token file were accepted")
	}
	empty := filepath.Join(dir, "empty")
	os.WriteFile(empty, nil, 0o600)
	if _, err := readToken("", empty); err == nil {
		t.Error("an empty token file was accepted")
	}
	if got, _ := readToken(" tok ", ""); got != "tok" {
		t.Errorf("flag token = %q", got)
	}
}

func TestEnvDefaults(t *testing.T) {
	t.Setenv("GOMCP_READ_ONLY", "yes")
	t.Setenv("GOMCP_DISABLE", "journal, list_packages")
	t.Setenv("GOMCP_MAX_OUTPUT", "5000")
	t.Setenv("GOMCP_WAIT_HOSTS", "192.0.2.0/24, db.example.com")
	var o options
	fs := flagSet("serve", &o, &bytes.Buffer{})
	if err := fs.Parse([]string{"--max-output", "7000"}); err != nil {
		t.Fatal(err)
	}
	cfg := o.toolsConfig(nil)
	if !cfg.ReadOnly || len(cfg.Disabled) != 2 || cfg.Disabled[1] != "list_packages" || cfg.MaxOutput != 7000 ||
		len(cfg.WaitHosts) != 2 || cfg.WaitHosts[1] != "db.example.com" {
		t.Errorf("config from env and flags = %+v", cfg)
	}
}

func TestWaitHostsFlag(t *testing.T) {
	for _, cmd := range []string{"tools", "serve"} {
		code, _, errOut := runArgs(cmd, "--audit-db", "off", "--wait-hosts", "192.0.2.0/24,a b")
		if code != 1 || !strings.Contains(errOut, "--wait-hosts") {
			t.Errorf("%s with a bad --wait-hosts: %d %q", cmd, code, errOut)
		}
	}
	if code, _, errOut := runArgs("tools", "--wait-hosts", "192.0.2.0/24,db.example.com,*"); code != 0 {
		t.Errorf("tools with a good --wait-hosts: %d %q", code, errOut)
	}
}

func TestAuditCommand(t *testing.T) {
	// Made 0700 by gomcp: t.TempDir is group-writable under umask 002,
	// which gomcp refuses for its data directory.
	dir := filepath.Join(t.TempDir(), "state")
	t.Setenv("GOMCP_DATA_DIR", dir)
	if code, _, errOut := runArgs("audit"); code != 1 || !strings.Contains(errOut, "no audit database") {
		t.Fatalf("audit without a database: %d %q", code, errOut)
	}
	st, err := audit.Open(context.Background(), audit.Options{Driver: "sqlite", DSN: filepath.Join(dir, "audit.db"), MaxOutput: -1})
	if err != nil {
		t.Fatal(err)
	}
	st.Record(context.Background(), tools.CallRecord{Started: time.Now(), Host: "h1", Tool: "bash", Args: `{"command":"uptime"}`, OK: true, Output: "up 3 days"})
	st.Record(context.Background(), tools.CallRecord{Started: time.Now(), Host: "h1", Tool: "read_file", Args: `{"path":"/x"}`, Error: "no such file"})
	st.Close()

	code, out, errOut := runArgs("audit")
	if code != 0 || !strings.Contains(out, "bash") || !strings.Contains(out, "read_file") {
		t.Fatalf("audit: %d %q %q", code, out, errOut)
	}
	if _, out, _ := runArgs("audit", "--failed"); strings.Contains(out, "uptime") || !strings.Contains(out, "FAILED") {
		t.Errorf("audit --failed:\n%s", out)
	}
	if _, out, _ := runArgs("audit", "--id", "1"); !strings.Contains(out, "up 3 days") {
		t.Errorf("audit --id 1:\n%s", out)
	}
	if code, _, _ := runArgs("audit", "--id", "9"); code != 1 {
		t.Errorf("audit --id 9: exit %d, want 1", code)
	}
	if code, _, _ := runArgs("audit", "--audit-db", "off"); code != 1 {
		t.Errorf("audit with the log off: exit %d, want 1", code)
	}
	if code, _, errOut := runArgs("serve", "--audit-db", "mongo"); code != 1 || !strings.Contains(errOut, "unknown audit database") {
		t.Errorf("serve --audit-db mongo: %d %q", code, errOut)
	}
}
