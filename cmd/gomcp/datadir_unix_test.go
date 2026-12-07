//go:build unix

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDataDirMustBePrivate: serve refuses a data or jobs directory that
// another user could have made or can write, as /tmp/gomcp could be.
func TestDataDirMustBePrivate(t *testing.T) {
	serve := func(dir string) string {
		t.Helper()
		code, errOut := runCancelled("serve", "--data-dir", dir, "--audit-db", "off")
		if code != 1 {
			t.Errorf("serve --data-dir %s: exit %d, want 1 (%q)", dir, code, errOut)
		}
		return errOut
	}
	contains := func(got, want string) {
		t.Helper()
		if !strings.Contains(got, want) {
			t.Errorf("error %q, want %q", got, want)
		}
	}
	mkdir := func(dir string, mode os.FileMode) string {
		t.Helper()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		os.Chmod(dir, mode) // past the umask
		return dir
	}
	base := t.TempDir()

	// Writable by everyone, like a /tmp/gomcp another user made first.
	shared := mkdir(filepath.Join(base, "shared"), 0o777)
	contains(serve(shared), "chmod go-w "+shared)
	jobs := mkdir(filepath.Join(base, "jobs-shared", "jobs"), 0o777)
	contains(serve(filepath.Dir(jobs)), "chmod go-w "+jobs)

	// One serve does not use (read-only, no audit) is checked all the
	// same if it exists: wait_for reads job records from it.
	if code, errOut := runCancelled("serve", "--data-dir", shared, "--read-only", "--audit-db", "off"); code != 1 {
		t.Errorf("read-only serve --data-dir %s: exit %d, want 1 (%q)", shared, code, errOut)
	} else {
		contains(errOut, "chmod go-w "+shared)
	}

	// A symlinked data or jobs directory.
	real := mkdir(filepath.Join(base, "real"), 0o700)
	link := filepath.Join(base, "link")
	os.Symlink(real, link)
	contains(serve(link), "symlink")
	planted := mkdir(filepath.Join(base, "planted"), 0o700)
	os.Symlink(real, filepath.Join(planted, "jobs"))
	contains(serve(planted), "symlink")

	// Another user's directory.
	if os.Geteuid() != 0 {
		contains(serve("/"), "owned by uid 0")
	} else {
		other := mkdir(filepath.Join(base, "other"), 0o700)
		if err := os.Chown(other, 65534, 65534); err != nil {
			t.Fatal(err)
		}
		contains(serve(other), "owned by uid 65534")
	}

	// A planted audit.db symlink is refused, and its target never created.
	dir := mkdir(filepath.Join(base, "db"), 0o700)
	target := filepath.Join(base, "target")
	os.Symlink(target, filepath.Join(dir, "audit.db"))
	code, errOut := runCancelled("serve", "--data-dir", dir)
	if code != 1 || !strings.Contains(errOut, "symlink") {
		t.Errorf("serve with a symlinked audit.db: %d %q", code, errOut)
	}
	if _, err := os.Lstat(target); err == nil {
		t.Error("the audit.db symlink was followed")
	}
}
