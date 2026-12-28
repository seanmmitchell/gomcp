package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAuditRetentionValidation(t *testing.T) {
	for _, value := range []string{" 0", " none ", " ", "90d ", " 720h"} {
		_, diag := runCancelled("serve", "--data-dir", t.TempDir(), "--audit-retention", value, "--audit-db=sqlite")
		if strings.Contains(diag, "--audit-retention") {
			t.Errorf("%q: %s", value, diag)
		}
	}
	for _, db := range []string{"sqlite", "off"} {
		dir := t.TempDir()
		file := filepath.Join(dir, "new.db")
		code, diag := runCancelled("serve", "--data-dir", dir, "--audit-db", db, "--audit-dsn", file, "--audit-retention", "typo")
		if code != 1 || !strings.Contains(diag, "--audit-retention") || !strings.Contains(diag, "none") {
			t.Errorf("%s: %d %s", db, code, diag)
		}
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Errorf("database touched: %v", err)
		}
	}
}
