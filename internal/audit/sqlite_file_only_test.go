package audit

import (
	"os"
	"strings"
	"testing"
)

func TestRejectSQLiteURI(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	for _, dsn := range []string{"file:example-value", "file:example-value?mode=rwc", "example-value.db?mode=rw", ":memory:"} {
		st, err := Open(t.Context(), Options{Driver: "sqlite", DSN: dsn})
		if err == nil {
			st.Close()
			t.Errorf("accepted %q", dsn)
		} else if !strings.Contains(err.Error(), "plain file path") || strings.Contains(err.Error(), "example-value") {
			t.Errorf("unexpected error: %v", err)
		}
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatalf("left files %v, error %v", files, err)
	}

}
