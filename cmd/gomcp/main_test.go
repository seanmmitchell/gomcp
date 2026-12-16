package main

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/seanmmitchell/gomcp/internal/audit"
	"github.com/seanmmitchell/gomcp/internal/tools"
)

func TestMain(m *testing.M) {
	// The CLI subprocesses and their workers need the settings supplied by
	// the test, including any overrides made with t.Setenv.
	if os.Getenv("GOMCP_TEST_MAIN") == "1" || (len(os.Args) == 2 && os.Args[1] == "call-worker") {
		main()
	}

	// Start the suite with CLI defaults. Inheriting a service's HTTP
	// settings can turn a stdio helper into a listener, or make the
	// missing-token check serve indefinitely.
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if isCLISetting(key) {
			if err := os.Unsetenv(key); err != nil {
				panic(err)
			}
		}
	}
	// The parent race runtime is already initialized. Avoid a one-second
	// exit sleep for each child we wait for, respecting explicit options.
	if os.Getenv("GORACE") == "" {
		if err := os.Setenv("GORACE", "atexit_sleep_ms=0"); err != nil {
			panic(err)
		}
	}
	os.Exit(m.Run())
}

func TestCLIWithInheritedSettings(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCommands$")
	cmd.Env = append(os.Environ(), "GOMCP_TOKEN=fixture", "GOMCP_DATA_DIR="+privateDir(t), "GOMCP_AUDIT_DB=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("TestCommands with inherited settings: %v\n%s", err, out)
	}
}

// isCLISetting reports the variables TestMain unsets: the CLI's own settings
// plus the systemd credential directory that supplies them.
func isCLISetting(name string) bool {
	name = strings.ToUpper(name)
	return strings.HasPrefix(name, "GOMCP_") || name == "JOB_HANDOFF" || name == "CREDENTIALS_DIRECTORY"
}

// runArgs runs a command with a deadline: a regression that blocks would
// otherwise hang the package until the go test timeout.
func runArgs(args ...string) (int, string, string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var out, errb bytes.Buffer
	code := run(ctx, args, &out, &errb)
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
	if code, errOut := runCancelled("serve", "--http", "127.0.0.1:0"); code != 1 || !strings.Contains(errOut, "bearer token") {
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
	t.Setenv("GOMCP_WAIT_TARGETS", "192.0.2.0/24, db.example.com")
	t.Setenv("GOMCP_WAIT_MODE", "allow")
	var o options
	fs := flagSet("serve", &o, &bytes.Buffer{})
	if err := fs.Parse([]string{"--max-output", "7000"}); err != nil {
		t.Fatal(err)
	}
	cfg := o.toolsConfig(nil)
	if !cfg.ReadOnly || len(cfg.Disabled) != 2 || cfg.Disabled[1] != "list_packages" || cfg.MaxOutput != 7000 ||
		len(cfg.WaitTargets) != 2 || cfg.WaitTargets[1] != "db.example.com" || cfg.WaitMode != tools.WaitModeAllow {
		t.Errorf("config from env and flags = %+v", cfg)
	}
}

func TestWaitHostsFlag(t *testing.T) {
	for _, cmd := range []string{"tools", "serve"} {
		code, _, errOut := runArgs(cmd, "--audit-db", "off", "--wait-hosts", "192.0.2.0/24,a b")
		if code != 1 || !strings.Contains(errOut, "--wait-targets") {
			t.Errorf("%s with a bad --wait-hosts: %d %q", cmd, code, errOut)
		}
	}
	if code, _, errOut := runArgs("tools", "--wait-hosts", "192.0.2.0/24,db.example.com,*"); code != 0 {
		t.Errorf("tools with a good --wait-hosts: %d %q", code, errOut)
	}
	// The old name still works and says it is one.
	_, _, errOut := runArgs("tools", "--wait-hosts", "192.0.2.0/24")
	if !strings.Contains(errOut, "deprecated") || !strings.Contains(errOut, "--wait-targets") {
		t.Errorf("no deprecation warning for --wait-hosts: %q", errOut)
	}
	// --wait-targets wins over it when both are given.
	if o := parseTools(t, "--wait-hosts", "192.0.2.1", "--wait-targets", "198.51.100.7"); o.waitTargets != "198.51.100.7" {
		t.Errorf("targets with both flags = %q", o.waitTargets)
	}
}

// parseTools runs the tools flags without running the command, so a test can
// see what the options settled to.
func parseTools(t *testing.T, args ...string) *options {
	t.Helper()
	o := &options{}
	fs := flagSet("tools", o, &bytes.Buffer{})
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	o.waitWarns = o.takeWaitTargets(givenFlags(fs))
	return o
}

// TestLegacyWaitHostsSelectsAllow: a deployment configured only through the
// deprecated name keeps reaching its hosts. With the new local default the
// list would otherwise be parsed and ignored, while the warning claimed it
// still worked. An explicit mode stays authoritative.
func TestLegacyWaitHostsSelectsAllow(t *testing.T) {
	if o := parseTools(t, "--wait-hosts", "192.0.2.7"); o.waitMode != string(tools.WaitModeAllow) || o.waitTargets != "192.0.2.7" {
		t.Errorf("--wait-hosts alone: mode %q targets %q, want allow and the list", o.waitMode, o.waitTargets)
	}
	t.Setenv("GOMCP_WAIT_HOSTS", "192.0.2.7")
	if o := parseTools(t); o.waitMode != string(tools.WaitModeAllow) || o.waitTargets != "192.0.2.7" {
		t.Errorf("GOMCP_WAIT_HOSTS alone: mode %q targets %q, want allow and the list", o.waitMode, o.waitTargets)
	}
	// An explicit mode is not overridden by the legacy name.
	if o := parseTools(t, "--wait-hosts", "192.0.2.7", "--wait-mode", "block"); o.waitMode != string(tools.WaitModeBlock) {
		t.Errorf("explicit mode with --wait-hosts: %q, want block", o.waitMode)
	}
	if o := parseTools(t, "--wait-hosts", "192.0.2.7", "--wait-mode", "open"); o.waitMode != string(tools.WaitModeOpen) {
		t.Errorf("explicit mode with --wait-hosts: %q, want open", o.waitMode)
	}
	t.Setenv("GOMCP_WAIT_MODE", "local")
	if o := parseTools(t); o.toolsConfig(nil).WaitMode != tools.WaitModeLocal {
		t.Errorf("explicit GOMCP_WAIT_MODE=local with legacy hosts: mode %q, want local", o.waitMode)
	}
}

// TestWaitTargetsFlagClears: a given flag outranks its variable even when it
// is empty, so an inherited list can be cleared from the command line.
func TestWaitTargetsFlagClears(t *testing.T) {
	t.Setenv("GOMCP_WAIT_TARGETS", "192.0.2.1")
	if o := parseTools(t); o.waitTargets != "192.0.2.1" {
		t.Errorf("inherited targets = %q", o.waitTargets)
	}
	if o := parseTools(t, "--wait-targets="); o.waitTargets != "" {
		t.Errorf("cleared targets = %q, want none", o.waitTargets)
	}
	// Clearing the alias while the new variable is set leaves its value.
	t.Setenv("GOMCP_WAIT_HOSTS", "198.51.100.9")
	if o := parseTools(t); o.waitTargets != "192.0.2.1" || o.waitMode != string(tools.WaitModeLocal) {
		t.Errorf("both environment lists set: mode %q, targets %q, want local and the new list", o.waitMode, o.waitTargets)
	}
	if o := parseTools(t, "--wait-hosts="); o.waitTargets != "192.0.2.1" {
		t.Errorf("cleared --wait-hosts = %q, want the new variable's value", o.waitTargets)
	}
	t.Setenv("GOMCP_WAIT_TARGETS", "")
	if o := parseTools(t, "--wait-hosts="); o.waitTargets != "" {
		t.Errorf("both cleared = %q, want none", o.waitTargets)
	}
	// Clearing the new flag does not resurrect the deprecated one.
	t.Setenv("GOMCP_WAIT_TARGETS", "")
	if o := parseTools(t, "--wait-targets=", "--wait-mode", "allow"); o.waitTargets != "" {
		t.Errorf("cleared flag with the alias set = %q, want none", o.waitTargets)
	}
}

// TestWaitModeCanonical: the mode is stored as the policy reads it, because
// the execution service compares a fingerprint of the configuration and
// would reject every call from a server that spelled it otherwise.
func TestWaitModeCanonical(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"LOCAL", "local"}, {" Allow ", "allow"}, {"BLOCK", "block"}, {"", "local"},
	} {
		if o := parseTools(t, "--wait-mode", c.in); o.waitMode != c.want {
			t.Errorf("%q: mode %q, want %q", c.in, o.waitMode, c.want)
		}
	}
	t.Setenv("GOMCP_WAIT_MODE", "OPEN")
	if o := parseTools(t); o.waitMode != "open" {
		t.Errorf("GOMCP_WAIT_MODE=OPEN: mode %q, want open", o.waitMode)
	}
	// The unused-targets warning sees the canonical mode, so LOCAL does warn.
	t.Setenv("GOMCP_WAIT_MODE", "LOCAL")
	if w := waitTargetsUnused(tools.Config{WaitMode: tools.WaitMode(parseTools(t, "--wait-targets", "192.0.2.1").waitMode), WaitTargets: []string{"192.0.2.1"}}); w == "" {
		t.Error("no unused-targets warning for mode LOCAL")
	}
}

// Failures only: a valid "serve" runs until its context ends, which for
// runArgs is never.
func TestWaitModeFlag(t *testing.T) {
	for _, cmd := range []string{"tools", "serve"} {
		if code, _, errOut := runArgs(cmd, "--audit-db", "off", "--wait-mode", "sometimes"); code != 1 ||
			!strings.Contains(errOut, "--wait-mode") || !strings.Contains(errOut, "allow") {
			t.Errorf("%s with a bad --wait-mode: %d %q", cmd, code, errOut)
		}
		// In block a name would have to be resolved to be refused.
		if code, _, errOut := runArgs(cmd, "--audit-db", "off", "--wait-mode", "block", "--wait-targets", "db.example.com"); code != 1 ||
			!strings.Contains(errOut, "host name") {
			t.Errorf("%s with a name in block: %d %q", cmd, code, errOut)
		}
	}
	for _, args := range [][]string{
		{"tools"},
		{"tools", "--wait-mode", "allow", "--wait-targets", "192.0.2.0/24,db.example.com,*"},
		{"tools", "--wait-mode", "block", "--wait-targets", "169.254.169.254,10.0.0.0/8"},
		{"tools", "--wait-mode", "open", "--wait-targets", "a b"}, // unused, so unchecked
	} {
		if code, _, errOut := runArgs(append(args, "--audit-db", "off")...); code != 0 {
			t.Errorf("%v: %d %q", args, code, errOut)
		}
	}
	// The mode comes from its variable, and is read apart from case.
	t.Setenv("GOMCP_WAIT_MODE", "OPEN")
	if code, _, errOut := runArgs("tools", "--audit-db", "off"); code != 0 {
		t.Errorf("GOMCP_WAIT_MODE=OPEN: %d %q", code, errOut)
	}
}

// TestWaitTargetsUnused: rules a mode ignores are warned about at startup,
// since the waits then fail as if they were unset.
func TestWaitTargetsUnused(t *testing.T) {
	if code, _, errOut := runArgs("tools", "--audit-db", "off", "--wait-targets", "192.0.2.0/24"); code != 0 ||
		!strings.Contains(errOut, "--wait-mode allow") {
		t.Errorf("rules without a mode: %d %q", code, errOut)
	}
	if code, _, errOut := runArgs("tools", "--audit-db", "off", "--wait-targets", "192.0.2.0/24", "--wait-mode", "allow"); code != 0 ||
		strings.Contains(errOut, "not used") {
		t.Errorf("rules in allow: %d %q", code, errOut)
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

// A GOMCP_* boolean that is neither true nor false stops gomcp unless its
// flag is given: GOMCP_AUDIT_REQUIRED=y must not leave the server failing
// open, nor GOMCP_READ_ONLY=y leave bash on.
func TestEnvBooleans(t *testing.T) {
	parse := func(args ...string) (options, error) {
		var o options
		fs := flagSet("serve", &o, &bytes.Buffer{})
		if err := fs.Parse(args); err != nil {
			return o, err
		}
		return o, o.checkEnv(fs)
	}
	for v, want := range map[string]bool{"": false, " ": false, "1": true, "TRUE": true, " yes ": true, "on": true, "0": false, "Off": false, "no": false, "f": false} {
		t.Setenv("GOMCP_AUDIT_REQUIRED", v)
		if o, err := parse(); err != nil || o.auditRequired != want {
			t.Errorf("GOMCP_AUDIT_REQUIRED=%q: %v (%v), want %v", v, o.auditRequired, err, want)
		}
	}
	// A bad value of a variable that turns on a protection is an error.
	for _, env := range []string{"GOMCP_AUDIT_REQUIRED", "GOMCP_READ_ONLY", "GOMCP_AUDIT_MIGRATE"} {
		for _, v := range []string{"y", "enabled", "true # fail closed", "2"} {
			t.Setenv(env, v)
			if _, err := parse(); err == nil || !strings.Contains(err.Error(), env) {
				t.Errorf("%s=%q: %v, want an error", env, v, err)
			}
		}
		t.Setenv(env, "")
	}
	// One of a variable that grants more is read as false, with a warning,
	// as before: a gomcp.env kept by an upgrade keeps working.
	for _, c := range []struct {
		env, flag string
		get       func(options) bool
	}{
		{"GOMCP_SUDO", "--sudo", func(o options) bool { return o.sudo }},
		{"GOMCP_AUDIT_LOG_ALL_HOSTS", "--audit-log-all-hosts", func(o options) bool { return o.auditAllHosts }},
		{"GOMCP_AUDIT_LOG_DETAILS", "--audit-log-details", func(o options) bool { return o.auditLogDetails }},
	} {
		for _, v := range []string{"y", "true  # full view", "2"} {
			t.Setenv(c.env, v)
			var o options
			fs := flagSet("serve", &o, &bytes.Buffer{})
			if err := fs.Parse(nil); err != nil {
				t.Fatal(err)
			}
			w := o.envWarnings(fs)
			if err := o.checkEnv(fs); err != nil || c.get(o) || len(w) != 1 || !strings.Contains(w[0], c.env+"=") || !strings.Contains(w[0], "read as false") {
				t.Errorf("%s=%q: %v (%v), warnings %q; want false and a warning", c.env, v, c.get(o), err, w)
			}
			// The flag replaces the variable, and its warning.
			o = options{}
			fs = flagSet("serve", &o, &bytes.Buffer{})
			if err := fs.Parse([]string{c.flag}); err != nil {
				t.Fatal(err)
			}
			if w := o.envWarnings(fs); len(w) != 0 || !c.get(o) {
				t.Errorf("%s=%q with its flag: %v, warnings %q", c.env, v, c.get(o), w)
			}
		}
		t.Setenv(c.env, "")
	}
	// (A serve that got past it would return at once, in a directory of
	// the test.)
	t.Setenv("GOMCP_DATA_DIR", privateDir(t))
	t.Setenv("GOMCP_AUDIT_REQUIRED", "y")
	if code, stderr := runCancelled("serve"); code != 1 || !strings.Contains(stderr, `GOMCP_AUDIT_REQUIRED="y"`) {
		t.Errorf("serve with GOMCP_AUDIT_REQUIRED=y: exit %d, %s", code, stderr)
	}
	t.Setenv("GOMCP_AUDIT_REQUIRED", "")
	t.Setenv("GOMCP_SUDO", "true  # full view")
	// (It gets past the check, and stops on its cancelled context.)
	if _, stderr := runCancelled("serve"); !strings.Contains(stderr, `level=WARN msg="GOMCP_SUDO=\"true  # full view\" is neither true nor false: read as false`) || strings.Contains(stderr, "gomcp: GOMCP_SUDO") {
		t.Errorf("serve with a commented GOMCP_SUDO: %s", stderr)
	}
	if code, _, stderr := runArgs("tools"); code != 0 || !strings.Contains(stderr, "gomcp: warning: GOMCP_SUDO=") {
		t.Errorf("tools with a commented GOMCP_SUDO: exit %d, %s", code, stderr)
	}
	t.Setenv("GOMCP_SUDO", "")
	// The flag replaces the variable.
	for _, c := range []struct {
		arg  string
		want bool
	}{{"--audit-required", true}, {"--audit-required=false", false}} {
		if o, err := parse(c.arg); err != nil || o.auditRequired != c.want {
			t.Errorf("%s with GOMCP_AUDIT_REQUIRED=y: %v (%v)", c.arg, o.auditRequired, err)
		}
	}
}
