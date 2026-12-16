package audit

import (
	"os"
	"strings"
	"testing"
)

func TestRejectPostgresAsSQLite(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	for _, dsn := range []string{"postgres://example-value@db.example.org/log", " POSTGRESQL://example-value@db.example.org/log", "user=example-value host=db", "timezone=UTC host=db user=example-value", "host = example-value", "dbname=example-value", "sslmode=require user=example-value"} {
		st, err := Open(t.Context(), Options{Driver: "sqlite", DSN: dsn})
		if err == nil {
			st.Close()
			t.Errorf("accepted %q", dsn)
		} else if !strings.Contains(err.Error(), "--audit-db postgres") || strings.Contains(err.Error(), "example-value") {
			t.Errorf("unexpected error: %v", err)
		}
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatalf("left files %v, error %v", files, err)
	}
	st, err := Open(t.Context(), Options{Driver: "sqlite", DSN: "logs=local.db"})
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
}
