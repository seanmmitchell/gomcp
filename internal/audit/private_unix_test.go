//go:build unix

package audit

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSQLiteFilePrivate: Open refuses an audit database that is a
// symlink, that others can read or write, or that lies in a directory
// others can write; such files may have been planted or read by another
// local user.
func TestSQLiteFilePrivate(t *testing.T) {
	refuse := func(path, want string) {
		t.Helper()
		st, err := Open(context.Background(), Options{Driver: "sqlite", DSN: path})
		if err == nil {
			st.Close()
			t.Errorf("%s was opened", path)
			return
		}
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q, want %q", err, want)
		}
	}
	base := t.TempDir()

	dir := filepath.Join(base, "link")
	os.Mkdir(dir, 0o700)
	target := filepath.Join(base, "target")
	os.Symlink(target, filepath.Join(dir, "audit.db"))
	refuse(filepath.Join(dir, "audit.db"), "symlink")
	if _, err := os.Lstat(target); err == nil {
		t.Error("the audit.db symlink was followed")
	}

	dir = filepath.Join(base, "readable")
	os.Mkdir(dir, 0o700)
	os.WriteFile(filepath.Join(dir, "audit.db"), nil, 0o600)
	os.Chmod(filepath.Join(dir, "audit.db"), 0o644)
	refuse(filepath.Join(dir, "audit.db"), "chmod 600")

	dir = filepath.Join(base, "shared")
	os.Mkdir(dir, 0o700)
	os.Chmod(dir, 0o777)
	refuse(filepath.Join(dir, "audit.db"), "chmod go-w")

	dir = filepath.Join(base, "wal")
	os.Mkdir(dir, 0o700)
	os.Symlink(target, filepath.Join(dir, "audit.db-wal"))
	refuse(filepath.Join(dir, "audit.db"), "symlink")
	if _, err := os.Lstat(target); err == nil {
		t.Error("the -wal symlink was followed")
	}
}
