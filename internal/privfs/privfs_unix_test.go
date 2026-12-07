//go:build unix

package privfs

import (
	"os"
	"path/filepath"
	"testing"
)

func TestModes(t *testing.T) {
	base := safeBase(t)
	for _, c := range []struct {
		mode os.FileMode
		ok   bool
	}{
		{0o700, true},
		{0o755, true}, // readable is fine: the files in it are 0600
		{0o770, false},
		{0o777, false},
		{os.ModeSticky | 0o777, false}, // like /tmp
	} {
		dir := filepath.Join(base, c.mode.String())
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		os.Chmod(dir, c.mode) // past the umask
		err := MkdirAll(dir)
		if c.ok && err != nil {
			t.Errorf("directory %s: %v", c.mode, err)
		}
		if !c.ok {
			wantErr(t, err, "chmod go-w")
		}
	}

	for _, c := range []struct {
		mode os.FileMode
		ok   bool
	}{
		{0o600, true},
		{0o400, true},
		{0o640, false},
		{0o604, false},
		{0o666, false},
	} {
		path := filepath.Join(base, "file"+c.mode.String())
		os.WriteFile(path, nil, 0o600)
		os.Chmod(path, c.mode)
		var err error
		if c.mode&0o200 != 0 {
			var f *os.File
			if f, err = OpenFile(path); err == nil {
				f.Close()
			}
		} else {
			err = CheckFile(path)
		}
		if c.ok && err != nil {
			t.Errorf("file %s: %v", c.mode, err)
		}
		if !c.ok {
			wantErr(t, err, "chmod 600")
		}
	}
}

func TestOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		// Directories and files of another user: root's.
		wantErr(t, MkdirAll("/"), "owned by uid 0")
		wantErr(t, MkdirAll("/"), "run gomcp as uid 0")
		for _, f := range []string{"/etc/passwd", "/etc/group"} {
			if _, err := os.Lstat(f); err == nil {
				wantErr(t, CheckFile(f), "owned by uid 0")
				return
			}
		}
		t.Skip("no root-owned file to check")
	}
	// As root: hand a directory and a file to nobody.
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "audit.db")
	os.WriteFile(file, nil, 0o600)
	if err := os.Chown(file, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	if f, err := OpenFile(file); err == nil {
		f.Close()
		t.Error("another user's file was opened")
	} else {
		wantErr(t, err, "owned by uid 65534")
	}
	if err := os.Chown(dir, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	wantErr(t, MkdirAll(dir), "owned by uid 65534")
}

// TestParents: a directory under one that another user can change is
// refused: they could rename it away after the check and put their own
// in its place. /tmp-like sticky directories and the user's own
// group-writable ones are fine; the walk stops at the home directory.
func TestParents(t *testing.T) {
	testParents(t, safeBase(t))
}

// TestParentsViaSymlink: the same with the test directory reached through
// a symlink, as t.TempDir is on macOS (/var is a symlink to /private/var).
func TestParentsViaSymlink(t *testing.T) {
	base := safeBase(t)
	real := filepath.Join(base, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "base")
	symlink(t, real, link)
	testParents(t, link)
}

func testParents(t *testing.T, base string) {
	parent := filepath.Join(base, "parent")
	if err := os.Mkdir(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(parent, "a", "gomcp")
	try := func(mode os.FileMode, gid int, want string) {
		t.Helper()
		if gid >= 0 {
			if err := os.Chown(parent, -1, gid); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chmod(parent, mode); err != nil {
			t.Fatal(err)
		}
		err := MkdirAll(dir)
		if want == "" && err != nil {
			t.Errorf("parent %s (gid %d): %v", mode, gid, err)
		}
		if want != "" {
			wantErr(t, err, want)
		}
	}
	egid := os.Getegid()
	try(0o777, -1, "chmod go-w "+parent)
	try(0o757, -1, "chmod go-w "+parent)
	try(0o755, -1, "")
	try(os.ModeSticky|0o777, -1, "") // like /tmp
	try(0o775, egid, "")             // the user's own group
	for _, g := range must(os.Getgroups()) {
		if g != egid {
			try(0o775, g, "chmod go-w "+parent) // a group shared with others
			break
		}
	}
	try(0o755, egid, "")

	// The parents of the real directory behind a symlink count too: link
	// (in base) leads to parent/a, and parent is open to everyone. Only
	// the walk of the resolved path meets parent, so the error names it
	// resolved.
	link := filepath.Join(base, "link")
	symlink(t, filepath.Join(parent, "a"), link)
	if err := os.Chmod(parent, 0o777); err != nil {
		t.Fatal(err)
	}
	wantErr(t, MkdirAll(filepath.Join(link, "gomcp")), "chmod go-w "+must(filepath.EvalSymlinks(parent)))

	// The walk stops at the home directory: what is above it is the
	// system's. Outside the home directory it goes on to the root.
	home := filepath.Join(parent, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	if err := MkdirAll(filepath.Join(home, ".local", "state", "gomcp")); err != nil {
		t.Errorf("under the home directory: %v", err)
	}
	wantErr(t, MkdirAll(filepath.Join(parent, "b", "gomcp")), "chmod go-w "+parent)
	os.Chmod(parent, 0o700)
}

// TestParentOwner: as root, a directory under another user's is refused.
func TestParentOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to hand a directory to another user")
	}
	parent := filepath.Join(t.TempDir(), "parent")
	if err := os.Mkdir(parent, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(parent, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	wantErr(t, MkdirAll(filepath.Join(parent, "gomcp")), parent+" is owned by uid 65534")
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
