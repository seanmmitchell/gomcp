package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The nonexistent binary stops the installer immediately after its account
// preflight. These fixtures never install files or contact the service manager.
func TestInstallAccountChange(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("needs a POSIX shell")
	}
	dir := t.TempDir()
	commands := map[string]string{
		"id":   `case "$*" in "-u") echo 0;; "-u newuser") echo 1001;; esac`,
		"stat": `echo "$SOCKET_UID"`,
		"ps":   `echo "$WORKER_UID"`,
		"systemctl": `case "$1:$2" in
is-active:gomcp-calls.socket) echo "$SOCKET_STATE";;
is-active:gomcp-calls.service) echo "$WORKER_STATE";;
show:gomcp-calls.service) echo 123;;
*) exit 1;;
esac`,
	}
	for name, body := range commands {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ name, socket, socketUID, worker, workerUID, want string }{
		{"new install", "inactive", "", "inactive", "", "no gomcp binary found"},
		{"same account", "active", "1001", "active", "1001", "no gomcp binary found"},
		{"old socket", "active", "1000", "inactive", "", "systemctl stop gomcp.service"},
		{"old process", "active", "1001", "active", "1000", "systemctl stop gomcp.service"},
		{"transition", "activating", "", "inactive", "", "retry when it settles"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SOCKET_STATE", tc.socket)
			t.Setenv("SOCKET_UID", tc.socketUID)
			t.Setenv("WORKER_STATE", tc.worker)
			t.Setenv("WORKER_UID", tc.workerUID)
			// Set PATH inside the shell: Git for Windows prepends its own
			// coreutils during shell startup.
			cmd := exec.Command(sh, "-c", `PATH="$(cd "$1" && pwd):$PATH"; export PATH; shift; . ./install.sh`,
				"install.sh", filepath.ToSlash(dir), "--user", "newuser", "--binary", filepath.Join(dir, "missing"))
			cmd.Dir = filepath.Join("..", "..", "deploy")
			if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), tc.want) {
				t.Fatalf("preflight: %s (%v), want %q", out, err, tc.want)
			}
		})
	}
}
