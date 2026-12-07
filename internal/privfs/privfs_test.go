package privfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// symlink makes link point to target, or skips the test where the system
// does not allow it (Windows without developer mode).
func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("cannot create symlinks: %v", err)
		}
		t.Fatal(err)
	}
}

// safeBase returns a new directory whose parents pass checkParents, or
// skips the test (as root under a user's TMPDIR, say).
func safeBase(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	x := filepath.Join(base, "x") // checkParents resolves the whole path
	if err := os.Mkdir(x, 0o700); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(x)
	if err := checkParents(x); err != nil {
		t.Skipf("the test directory itself is not safe: %v", err)
	}
	return base
}

func wantErr(t *testing.T, err error, substr string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), substr) {
		t.Errorf("error = %v, want one containing %q", err, substr)
	}
}

func TestMkdirAll(t *testing.T) {
	base := safeBase(t)
	dir := filepath.Join(base, "a", "b")
	if err := MkdirAll(dir); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() {
		t.Fatalf("not created: %v", err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o700 {
		t.Errorf("mode = %04o, want 0700", fi.Mode().Perm())
	}
	if err := MkdirAll(dir); err != nil {
		t.Errorf("an existing private directory was refused: %v", err)
	}

	file := filepath.Join(base, "file")
	os.WriteFile(file, nil, 0o600)
	if err := CheckDir(file); err == nil {
		t.Error("a file was accepted as a directory")
	}
}

func TestMkdirAllRefusesSymlink(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	symlink(t, real, link)
	wantErr(t, MkdirAll(link), "symlink")
	// A trailing slash makes Lstat follow the link.
	wantErr(t, MkdirAll(link+string(filepath.Separator)), "symlink")
}

func TestOpenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.db")
	f, err := OpenFile(path)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("not created: %v", err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %04o, want 0600", fi.Mode().Perm())
	}
	f, err = OpenFile(path)
	if err != nil {
		t.Fatalf("an existing private file was refused: %v", err)
	}
	f.Close()

	if _, err := OpenFile(t.TempDir()); err == nil {
		t.Error("a directory was accepted as a file")
	}
	if err := CheckFile(filepath.Join(t.TempDir(), "none")); err != nil {
		t.Errorf("CheckFile of a missing file: %v", err)
	}
	if err := CheckFile(path); err != nil {
		t.Errorf("CheckFile of a private file: %v", err)
	}
}

func TestOpenFileRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	link := filepath.Join(dir, "audit.db")
	symlink(t, target, link)
	if f, err := OpenFile(link); err == nil {
		f.Close()
		t.Fatal("a symlink was opened")
	} else {
		wantErr(t, err, "symlink")
	}
	if _, err := os.Lstat(target); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the symlink's target was created: %v", err)
	}
	wantErr(t, CheckFile(link), "symlink")
}
