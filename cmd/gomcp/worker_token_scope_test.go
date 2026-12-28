package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestTransportTokenScope(t *testing.T) {
	t.Setenv("GOMCP_CALL_SOCKET", "")
	t.Setenv("CREDENTIALS_DIRECTORY", "")
	t.Setenv("GOMCP_TOKEN", "")
	t.Setenv("GOMCP_TOKEN_FILE", "")
	dir := t.TempDir()
	for _, args := range [][]string{nil, {"--token-file", filepath.Join(dir, "missing")}} {
		code, diag := runCancelled(append([]string{"call-service", "--http=:8080", "--data-dir", dir, "--audit-db=off"}, args...)...)
		if code != 1 || !strings.Contains(diag, "call-service needs the audit database") {
			t.Errorf("call-service: %d %q", code, diag)
		}
	}
	_, diag := runCancelled("serve", "--http=", "--tls-key=key.pem", "--data-dir", dir, "--audit-db=off")
	if !strings.Contains(diag, "--tls-key") {
		t.Errorf("missing warning: %s", diag)
	}
}
