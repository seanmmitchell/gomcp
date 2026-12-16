package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallerIPv6Listen(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("needs a POSIX shell")
	}
	b, err := os.ReadFile(filepath.Join("..", "..", "deploy", "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	// Exercise only the installer preflight. Never run the installation.
	_, script, ok := strings.Cut(string(b), `host="${listen%:*}"`)
	block, _, end := strings.Cut(script, "# Every global address")
	if !ok || !end {
		t.Fatal("missing listen preflight")
	}
	for addr, valid := range map[string]bool{"::1:8765": false, "2001:db8::5:8765": false, "[::1]:8765": true, "[::]:8765": true, "127.0.0.1:8765": true, ":8765": true} {
		cmd := exec.Command(sh, "-c", `set -eu
die(){ echo "$*"; exit 1; }
env_file=fixture
listen=$1
host="${listen%:*}"
`+block, "fixture", addr)
		out, err := cmd.CombinedOutput()
		if (err == nil) != valid || !valid && !strings.Contains(string(out), "brackets") {
			t.Errorf("%s: %v %s", addr, err, out)
		}
	}
}
