package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	if code != 0 || !strings.Contains(out, "guest_health") || strings.Count(out, "\n") != 15 {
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
	var o options
	fs := flagSet("serve", &o, &bytes.Buffer{})
	if err := fs.Parse([]string{"--max-output", "7000"}); err != nil {
		t.Fatal(err)
	}
	cfg := o.toolsConfig(nil)
	if !cfg.ReadOnly || len(cfg.Disabled) != 2 || cfg.Disabled[1] != "list_packages" || cfg.MaxOutput != 7000 {
		t.Errorf("config from env and flags = %+v", cfg)
	}
}
