package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/seanmmitchell/gomcp/internal/tools"
)

func TestAuditOffAliases(t *testing.T) {
	t.Setenv("GOMCP_DATA_DIR", t.TempDir())
	for _, db := range []string{"none", "", "off"} {
		// No panic: every alias of off is reported as off.
		if code, _, errOut := runArgs("audit", "--audit-db="+db); code != 1 || !strings.Contains(errOut, "audit log is off") {
			t.Errorf("audit --audit-db=%q: %d %q", db, code, errOut)
		}
		code, out, _ := runArgs("tools", "--audit-db="+db)
		if code != 0 || !strings.Contains(out, "audit_log") {
			t.Fatalf("tools --audit-db=%q: %d\n%s", db, code, out)
		}
		for _, l := range strings.Split(out, "\n") {
			if strings.HasPrefix(l, "audit_log ") && !strings.Contains(l, " no ") {
				t.Errorf("tools --audit-db=%q lists audit_log enabled: %q", db, l)
			}
		}
	}
	t.Setenv("GOMCP_AUDIT_DB", "none")
	if code, _, errOut := runArgs("audit"); code != 1 || !strings.Contains(errOut, "audit log is off") {
		t.Errorf("GOMCP_AUDIT_DB=none audit: %d %q", code, errOut)
	}
}

func TestParseSinceOverflow(t *testing.T) {
	for _, s := range []string{"213504d", "300000d", "9223372036854775807d"} {
		if d, err := tools.ParseSince(s); err == nil {
			t.Errorf("ParseSince(%q) = %s, want an error", s, d)
		}
	}
	if d, err := tools.ParseSince("106751d"); err != nil || d <= 0 {
		t.Errorf("ParseSince(106751d) = %s, %v", d, err)
	}
	if err := startRetention(t.Context(), nil, "213504d", nil); err == nil {
		t.Error("an overflowing --audit-retention was accepted")
	}
}

func TestSecretPrecedence(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "token")
	os.WriteFile(file, []byte("from-file\n"), 0o600)
	creds := t.TempDir()
	os.WriteFile(filepath.Join(creds, "token"), []byte("from-credential\n"), 0o600)

	resolve := func(env map[string]string, args ...string) (string, error) {
		t.Helper()
		for _, k := range []string{"GOMCP_TOKEN", "GOMCP_TOKEN_FILE", "CREDENTIALS_DIRECTORY"} {
			t.Setenv(k, env[k])
			if _, ok := env[k]; !ok {
				os.Unsetenv(k)
			}
		}
		var o options
		fs := flagSet("serve", &o, &bytes.Buffer{})
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		if err := pickSecret(fs, "token", &o.token, &o.tokenFile, "token"); err != nil {
			return "", err
		}
		return readToken(o.token, o.tokenFile)
	}
	for _, c := range []struct {
		name string
		env  map[string]string
		args []string
		want string
	}{
		{"flag file beats env token", map[string]string{"GOMCP_TOKEN": "from-env"}, []string{"--token-file", file}, "from-file"},
		{"flag token beats env file", map[string]string{"GOMCP_TOKEN_FILE": file}, []string{"--token", "from-flag"}, "from-flag"},
		{"env token beats env file", map[string]string{"GOMCP_TOKEN": "from-env", "GOMCP_TOKEN_FILE": file}, nil, "from-env"},
		{"env file", map[string]string{"GOMCP_TOKEN_FILE": file, "CREDENTIALS_DIRECTORY": creds}, nil, "from-file"},
		{"systemd credential", map[string]string{"CREDENTIALS_DIRECTORY": creds}, nil, "from-credential"},
		{"env token beats credential", map[string]string{"GOMCP_TOKEN": "from-env", "CREDENTIALS_DIRECTORY": creds}, nil, "from-env"},
		{"no credential file", map[string]string{"CREDENTIALS_DIRECTORY": dir + "/none"}, nil, ""},
	} {
		got, err := resolve(c.env, c.args...)
		if err != nil || got != c.want {
			t.Errorf("%s: %q, %v; want %q", c.name, got, err, c.want)
		}
	}
	if _, err := resolve(nil, "--token", "x", "--token-file", file); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Errorf("both flags: %v", err)
	}
}
