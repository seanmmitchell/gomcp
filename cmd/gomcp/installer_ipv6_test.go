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
	_, script, ok := strings.Cut(string(b), "# A kept gomcp.env decides")
	block, _, end := strings.Cut("# A kept gomcp.env decides"+script, "# Every global address")
	if !ok || !end {
		t.Fatal("missing listen preflight")
	}
	for addr, valid := range map[string]bool{"::1:8765": false, "2001:db8::5:8765": false, "[::1]:8765": true, "[::]:8765": true, "127.0.0.1:8765": true, ":8765": true} {
		for _, kept := range []bool{false, true} {
			dir := t.TempDir()
			arg := addr
			if kept {
				arg = ""
				if err := os.WriteFile(filepath.Join(dir, "fixture"), []byte("GOMCP_HTTP=\""+addr+"\"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command(sh, "-c", `set -eu
die(){ echo "$*"; exit 1; }
env_file=fixture
force=0
tls_cert=
tls_key=
kept_tls_path(){ :; }
listen=$1
`+block+`printf "%s" "$listen"`, "fixture", arg)
			cmd.Dir = dir
			out, err := cmd.CombinedOutput()
			if valid && string(out) != addr || (err == nil) != valid || !valid && !strings.Contains(string(out), "brackets") {
				t.Errorf("%s kept=%t: %v %s", addr, kept, err, out)
			}
		}
	}
}
