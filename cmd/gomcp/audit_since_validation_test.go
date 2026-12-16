package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAuditSinceBeforeOpen(t *testing.T) {
	for _, more := range [][]string{nil, {"--id", "5"}} {
		file := filepath.Join(t.TempDir(), "new.db")
		args := append([]string{"audit", "--audit-db=sqlite", "--audit-dsn", file, "--since", "bogus"}, more...)
		if code, _, diag := runArgs(args...); code != 1 || !strings.Contains(diag, "bad duration") {
			t.Errorf("bad --since: %d %s", code, diag)
		}
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Errorf("database touched: %v", err)
		}
	}
}
