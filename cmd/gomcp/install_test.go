package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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

func TestInstallAuditCredential(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("needs a POSIX shell")
	}
	installer, err := filepath.Abs(filepath.Join("..", "..", "deploy", "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile(installer)
	if err != nil {
		t.Fatal(err)
	}
	// Run the installer against a private filesystem tree and the shipped templates.
	scriptText := strings.NewReplacer("/etc/", "./etc/", "/usr/local/bin/", "./bin/").Replace(string(script))
	for _, tc := range []struct {
		name, version string
		hasDSN, want  bool
	}{
		{"credential on upgrade", "247", true, true},
		{"no credential file", "247", false, false},
		{"fresh TLS", "247", false, false},
		{"legacy systemd", "246", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "install.sh"), []byte(scriptText), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("SYSTEMD_VERSION", tc.version)
			t.Setenv("HAS_DSN", strconv.FormatBool(tc.hasDSN))
			cmd := exec.Command(sh, "-c", `set -eu
mkdir -p etc/gomcp etc/systemd/system bin
printf '%s\n' 'GOMCP_HTTP=127.0.0.1:8765' 'GOMCP_AUDIT_DB=postgres' > etc/gomcp/gomcp.env
if [ "$HAS_DSN" = true ]; then
    touch etc/gomcp/audit-dsn
    printf '%s\n' 'GOMCP_TLS_CERT=/cert.pem' 'GOMCP_TLS_KEY=/key.pem' >> etc/gomcp/gomcp.env
fi
printf '#!/bin/sh\necho test-token\n' > gomcp-fixture
chmod +x gomcp-fixture
id() { echo 0; }
chown() { :; }
sleep() { :; }
systemctl() {
	case "$1" in
	--version) echo "systemd $SYSTEMD_VERSION";;
	is-active) echo inactive;;
	esac
}
if ! command -v sha256sum >/dev/null; then sha256sum() { shasum -a 256 "$@"; }; fi
. ./install.sh
sha256sum -c ./etc/gomcp/call-units.sha256
`, filepath.ToSlash(installer), "--user", "serviceuser", "--binary", "./gomcp-fixture")
			cmd.Dir = dir
			fresh := tc.name == "fresh TLS"
			if fresh {
				cmd.Args = append(cmd.Args, "--force", "--listen", "127.0.0.1:8765", "--tls-cert", "/cert.pem", "--tls-key", "/key.pem")
			}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("install and verify unit checksums: %v\n%s", err, out)
			} else if strings.Contains(string(out), "https://127.0.0.1:8765/mcp") != (tc.hasDSN || fresh) {
				t.Fatalf("wrong URL for kept TLS configuration: %s", out)
			}
			if fresh {
				contents, err := os.ReadFile(filepath.Join(dir, "etc", "gomcp", "gomcp.env"))
				if err != nil || !strings.Contains(string(contents), "\nGOMCP_TLS_CERT=/cert.pem\nGOMCP_TLS_KEY=/key.pem\n") {
					t.Fatalf("TLS settings missing: %v", err)
				}
			}
			for _, unit := range []string{"gomcp.service", "gomcp-calls.service"} {
				b, err := os.ReadFile(filepath.Join(dir, "etc", "systemd", "system", unit))
				if err != nil {
					t.Fatal(err)
				}
				hasCredential := strings.Contains(string(b), "\nLoadCredential=audit-dsn:/etc/gomcp/audit-dsn\n")
				if hasCredential != tc.want {
					t.Errorf("%s has audit credential = %t, want %t", unit, hasCredential, tc.want)
				}
			}
		})
	}
}
