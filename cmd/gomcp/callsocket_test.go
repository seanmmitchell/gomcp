package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stubSystemctl points the package seams at a fake systemctl that prints the
// given properties in order, one unit per call.
func stubSystemctl(t *testing.T, props []string) string {
	t.Helper()
	dir := t.TempDir()
	// The script prints the property block matching the unit name.
	var body string
	for i, name := range []string{"gomcp.service", "gomcp-calls.service", "gomcp-calls.socket"} {
		body += "if [ \"$4\" = \"" + name + "\" ]; then printf '%s' '" + props[i] + "'; exit 0; fi\n"
	}
	body += "exit 1\n"
	script := filepath.Join(dir, "systemctl")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	sums := filepath.Join(dir, "call-units.sha256")
	// Hash the stub for real: sha256sum --check fails on an empty list, and a
	// made-up digest would never match.
	sum, err := fileHash(script)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sums, []byte(sum+"  "+script+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldSysctl, oldSums, oldRoot := systemctlPath, unitSums, unitRoot
	systemctlPath, unitSums, unitRoot = script, sums, "/etc/systemd/system/"
	t.Cleanup(func() { systemctlPath, unitSums, unitRoot = oldSysctl, oldSums, oldRoot })
	return script
}

// A site that adds a drop-in to either call unit (a KillMode, a Slice,
// resource limits) is no longer "stock". That must degrade to same-unit
// workers rather than refusing to start: a refusal is invisible from the
// client, which only sees a dead socket, and takes down bash, the file tools
// and every host tool except guest_health.
func TestCallSocketOtherSettingsIsRecoverable(t *testing.T) {
	const stock = "FragmentPath=ROOTNAME\nDropInPaths=\nNeedDaemonReload=no\n"
	const dropIn = "FragmentPath=ROOTNAME\nDropInPaths=/etc/systemd/system/NAME.d/x.conf\nNeedDaemonReload=no\n"
	unit := func(body, name string) string {
		out := strings.ReplaceAll(body, "ROOT", "/etc/systemd/system/")
		return strings.ReplaceAll(out, "NAME", name)
	}
	names := []string{"gomcp.service", "gomcp-calls.service", "gomcp-calls.socket"}

	cases := []struct {
		name  string
		which int // index of the unit that carries the drop-in, -1 for none
		want  string
	}{
		{name: "stock units keep the socket", which: -1, want: "/run/gomcp-calls/worker.sock"},
		{name: "drop-in on the worker falls back", which: 1, want: ""},
		{name: "drop-in on the front falls back", which: 0, want: ""},
		{name: "drop-in on the socket falls back", which: 2, want: ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var props []string
			for i, n := range names {
				body := stock
				if i == c.which {
					body = dropIn
				}
				props = append(props, unit(body, n))
			}
			stubSystemctl(t, props)
			got, err := callSocket(context.Background(), "auto", slog.New(slog.DiscardHandler))
			if got != c.want {
				t.Errorf("callSocket = %q, want %q", got, c.want)
			}
			if c.want == "" && !errors.Is(err, errOtherSettings) {
				t.Errorf("fallback error = %v, want errOtherSettings", err)
			}
			if c.want != "" && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

// An explicit setting is returned as-is without probing systemd at all.
func TestCallSocketExplicitSetting(t *testing.T) {
	systemctlPath = "/nonexistent/systemctl"
	got, err := callSocket(context.Background(), "/run/custom.sock", slog.New(slog.DiscardHandler))
	if got != "/run/custom.sock" || err != nil {
		t.Fatalf("callSocket = %q, %v", got, err)
	}
}

// fileHash returns the hex SHA-256 of a file, for the sums fixture.
func fileHash(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
