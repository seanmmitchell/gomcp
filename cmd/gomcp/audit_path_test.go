package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDefaultAuditPathWithEquals(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("GOMCP_AUDIT_DSN", "")
	t.Setenv("GOMCP_AUDIT_DSN_FILE", "")
	if code, _, diag := runArgs("audit", "migrate", "--audit-migrate=true", "--audit-db=sqlite", "--data-dir=./host=local"); code != 0 {
		t.Fatalf("migrate: %d %s", code, diag)
	}
	if _, err := os.Stat(filepath.Join("host=local", "audit.db")); err != nil {
		t.Fatal(err)
	}
}
