package audit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRejectPostgresAsSQLite(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	for _, dsn := range []string{"postgres://example-value@db.example.org/log", " POSTGRESQL://example-value@db.example.org/log", "user=example-value host=db", "timezone=UTC host=db user=example-value", "host = example-value", "dbname=example-value", "sslmode=require user=example-value",
		"sslpassword=example-value", "sslnegotiation=postgres", "sslcertmode=require", "sslsni=1",
		"krbspn=example-value", "krbsrvname=example-value", "min_protocol_version=3.0",
		"max_protocol_version=3.2", "require_auth=scram-sha-256",
		"statement_cache_capacity=64", "description_cache_capacity=128", "default_query_exec_mode=exec",
	} {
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
	for _, path := range []string{"logs=local.db", filepath.Join("logs=local", "archive=one two.db"), "audit run=one part=two.db", "./host=local.db", "./sslpassword=local.db"} {
		st, err := Open(t.Context(), Options{Driver: "sqlite", DSN: path})
		if err != nil {
			t.Errorf("%q: %v", path, err)
			continue
		}
		st.Close()
	}
}
