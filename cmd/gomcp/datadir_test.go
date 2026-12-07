package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// runCancelled runs args with a cancelled context, so a serve that gets
// past its checks returns instead of serving.
func runCancelled(args ...string) (int, string) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var out, errb bytes.Buffer
	code := run(ctx, args, &out, &errb)
	return code, errb.String()
}

// noHome clears every variable a home directory could come from and makes
// the user database lookup fail.
func noHome(t *testing.T) {
	for _, k := range []string{"XDG_STATE_HOME", "HOME", "USERPROFILE", "LocalAppData"} {
		t.Setenv(k, "")
	}
	t.Setenv("GOMCP_DATA_DIR", "x") // restored after the test,
	os.Unsetenv("GOMCP_DATA_DIR")   // unset during it
	old := currentUser
	currentUser = func() (*user.User, error) { return nil, errors.New("no user database") }
	t.Cleanup(func() { currentUser = old })
}

func TestDataDirWithoutHome(t *testing.T) {
	noHome(t)
	if d := defaultDataDir(); d != "" {
		t.Fatalf("defaultDataDir() = %q without a home directory, want none (never a shared temp directory)", d)
	}
	for _, args := range [][]string{
		{"serve", "--audit-db", "off"},
		{"serve"},
		{"audit"},
	} {
		if code, errOut := runCancelled(args...); code != 1 || !strings.Contains(errOut, "set --data-dir") {
			t.Errorf("%v without a home directory: %d %q", args, code, errOut)
		}
	}
	// The tools still list without one.
	if code, out, _ := runArgs("tools"); code != 0 || !strings.Contains(out, "bash") {
		t.Errorf("tools without a home directory: %d\n%s", code, out)
	}

	// The user database supplies the home directory when $HOME is unset.
	home := filepath.Join(t.TempDir(), "home")
	currentUser = func() (*user.User, error) { return &user.User{HomeDir: home}, nil }
	if d, want := defaultDataDir(), filepath.Join(home, ".local", "state", "gomcp"); d != want {
		t.Errorf("defaultDataDir() = %q, want %q", d, want)
	}
	// XDG_STATE_HOME wins when absolute; a relative one is ignored.
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	if d := defaultDataDir(); d != filepath.Join(state, "gomcp") {
		t.Errorf("defaultDataDir() = %q with XDG_STATE_HOME=%s", d, state)
	}
	t.Setenv("XDG_STATE_HOME", "relative")
	if d := defaultDataDir(); !filepath.IsAbs(d) {
		t.Errorf("defaultDataDir() = %q with a relative XDG_STATE_HOME", d)
	}
}

func TestEmptyDataDir(t *testing.T) {
	t.Setenv("GOMCP_DATA_DIR", "")
	for _, args := range [][]string{
		{"serve", "--audit-db", "off"},
		{"serve"},
		{"audit"},
	} {
		if code, errOut := runCancelled(args...); code != 1 || !strings.Contains(errOut, "is empty") {
			t.Errorf("GOMCP_DATA_DIR= %v: %d %q", args, code, errOut)
		}
	}
	t.Setenv("GOMCP_DATA_DIR", t.TempDir())
	for _, args := range [][]string{
		{"serve", "--audit-db", "off", "--data-dir="},
		{"serve", "--data-dir", ""},
		{"audit", "--data-dir="},
	} {
		if code, errOut := runCancelled(args...); code != 1 || !strings.Contains(errOut, "is empty") {
			t.Errorf("%v: %d %q", args, code, errOut)
		}
	}
	// An empty --audit-dsn-file falls back to <data-dir>/audit.db, which
	// must not become ./audit.db either.
	empty := filepath.Join(t.TempDir(), "dsn")
	os.WriteFile(empty, nil, 0o600)
	t.Setenv("GOMCP_DATA_DIR", "")
	if code, errOut := runCancelled("audit", "--audit-dsn-file", empty); code != 1 || !strings.Contains(errOut, "no data directory") {
		t.Errorf("audit with an empty DSN file and no data directory: %d %q", code, errOut)
	}
	if _, err := os.Stat("audit.db"); err == nil {
		t.Error("an empty data directory put audit.db in the current directory")
	}
}

func TestServeCreatesDataDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state", "gomcp")
	code, errOut := runCancelled("serve", "--data-dir", dir, "--audit-db", "off")
	if strings.Contains(errOut, "data directory") {
		t.Fatalf("serve: %d %q", code, errOut)
	}
	for _, d := range []string{dir, filepath.Join(dir, "jobs")} {
		if fi, err := os.Lstat(d); err != nil || !fi.IsDir() {
			t.Errorf("%s was not created at startup: %v", d, err)
		}
	}
}

// TestDataDirOnlyWhenUsed: serve creates the data directory only for the
// default SQLite audit database or the job tools, and the jobs directory
// only for the job tools.
func TestDataDirOnlyWhenUsed(t *testing.T) {
	base := filepath.Join(t.TempDir(), "state")
	for i, c := range []struct {
		args      []string
		dir, jobs bool
	}{
		{[]string{"--read-only", "--audit-db", "off"}, false, false},
		{[]string{"--disable", "bash", "--audit-db", "off"}, false, false},
		{[]string{"--read-only", "--audit-dsn", filepath.Join(base, "db", "audit.db")}, false, false},
		{[]string{"--read-only"}, true, false},
		{[]string{"--audit-db", "off"}, true, true},
	} {
		dir := filepath.Join(base, strconv.Itoa(i))
		code, errOut := runCancelled(append([]string{"serve", "--data-dir", dir}, c.args...)...)
		if strings.Contains(errOut, "data directory") {
			t.Errorf("%v: %d %q", c.args, code, errOut)
			continue
		}
		if _, err := os.Lstat(dir); (err == nil) != c.dir {
			t.Errorf("%v: data directory created %v, want %v", c.args, err == nil, c.dir)
		}
		if _, err := os.Lstat(filepath.Join(dir, "jobs")); (err == nil) != c.jobs {
			t.Errorf("%v: jobs directory created %v, want %v", c.args, err == nil, c.jobs)
		}
	}
}
