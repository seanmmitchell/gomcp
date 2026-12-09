//go:build unix

package privfs

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestModes(t *testing.T) {
	base := safeBase(t)
	for _, c := range []struct {
		mode os.FileMode
		ok   bool
	}{
		{0o700, true},
		// Readable is fine: gomcp creates the files in it 0600 (tmux job
		// files that an older gomcp made keep their mode until pruned).
		{0o755, true},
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

// TestParentsSymlinkOwner: as root, a path through another user's symlink
// is refused, also in a sticky directory and in a link's target: the
// link's owner can still remove it there and put their own directory in
// its place.
func TestParentsSymlinkOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to hand a symlink to another user")
	}
	base := safeBase(t)
	real := filepath.Join(base, "real")
	sticky := filepath.Join(base, "sticky")
	for _, d := range []string{real, sticky} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// 1775: Linux's fs.protected_symlinks guards only world-writable
	// sticky directories, so the kernel still follows the link.
	if err := os.Chmod(sticky, os.ModeSticky|0o775); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(sticky, "link")
	symlink(t, real, link)
	if err := os.Lchown(link, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(must(filepath.EvalSymlinks(sticky)), "link") + " is a symlink owned by uid 65534"
	wantErr(t, MkdirAll(filepath.Join(link, "gomcp")), want)
	own := filepath.Join(base, "own")
	symlink(t, link, own)
	wantErr(t, MkdirAll(filepath.Join(own, "gomcp")), want)

	if err := os.Lchown(link, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := MkdirAll(filepath.Join(own, "gomcp")); err != nil {
		t.Errorf("through root's own symlinks: %v", err)
	}
}

// TestParentsLinkDir: the directory that holds a symlink in a link's
// target is checked too, as whoever can write it can replace the link.
func TestParentsLinkDir(t *testing.T) {
	base := safeBase(t)
	real := filepath.Join(base, "real")
	open := filepath.Join(base, "open")
	for _, d := range []string{real, open} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	symlink(t, real, filepath.Join(open, "m"))
	link := filepath.Join(base, "link")
	symlink(t, filepath.Join(open, "m"), link)
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}
	wantErr(t, MkdirAll(filepath.Join(link, "gomcp")), "chmod go-w "+must(filepath.EvalSymlinks(open)))
	if err := os.Chmod(open, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := MkdirAll(filepath.Join(link, "gomcp")); err != nil {
		t.Errorf("with the link's directory closed: %v", err)
	}
}

// TestParentsLinkDirParents: the directories above one that holds a
// symlink in a link's target, or that a ".." there leaves, are checked
// too: whoever can write open below could rename sub away and put their
// own sub, with their own m, in its place.
func TestParentsLinkDirParents(t *testing.T) {
	for _, c := range []struct {
		name   string
		target func(base string) string // what link points to
		open   string                   // the directory that others can write
	}{
		{"absolute", func(base string) string { return filepath.Join(base, "open", "sub", "m") }, "open"},
		{"relative", func(string) string { return "open/sub/m" }, "open"},
		{"dotdot", func(string) string { return "s/a/../b/m" }, "s"},
	} {
		t.Run(c.name, func(t *testing.T) {
			base := safeBase(t)
			real := filepath.Join(base, "real")
			holder := filepath.Join(base, "open", "sub")
			if c.open == "s" {
				holder = filepath.Join(base, "s", "b")
				if err := os.MkdirAll(filepath.Join(base, "s", "a"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for _, d := range []string{real, holder} {
				if err := os.MkdirAll(d, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			symlink(t, real, filepath.Join(holder, "m"))
			link := filepath.Join(base, "link")
			symlink(t, c.target(base), link)
			open := filepath.Join(base, c.open)
			if err := os.Chmod(open, 0o777); err != nil {
				t.Fatal(err)
			}
			wantErr(t, MkdirAll(filepath.Join(link, "gomcp")), "chmod go-w "+must(filepath.EvalSymlinks(open)))
			if err := os.Chmod(open, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := MkdirAll(filepath.Join(link, "gomcp")); err != nil {
				t.Errorf("with %s closed: %v", c.open, err)
			}
		})
	}
}

// TestParentsLinkDirAboveHome: a directory that holds a symlink on the way
// to the home directory is checked, but not what is above it: like the
// home directory's own parents, that is the system's.
func TestParentsLinkDirAboveHome(t *testing.T) {
	base := safeBase(t)
	open, real := filepath.Join(base, "open"), filepath.Join(base, "real")
	holder := filepath.Join(open, "h")
	for _, d := range []string{holder, filepath.Join(real, "home")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	symlink(t, real, filepath.Join(holder, "l"))
	t.Setenv("HOME", filepath.Join(holder, "l", "home"))
	if err := os.Chmod(open, 0o777); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(open, 0o700)
	if err := MkdirAll(filepath.Join(holder, "l", "home", ".local", "state", "gomcp")); err != nil {
		t.Errorf("open above the home directory: %v", err)
	}
	if err := os.Chmod(holder, 0o777); err != nil {
		t.Fatal(err)
	}
	wantErr(t, MkdirAll(filepath.Join(holder, "l", "home", "gomcp2")), "chmod go-w "+must(filepath.EvalSymlinks(holder)))
}

// TestParentsDotDot: as root, a link whose target goes into another
// user's directory and back up with ".." is refused: in a sticky
// directory that user can still put a symlink in its place, and the ".."
// then leads elsewhere.
func TestParentsDotDot(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to hand a directory to another user")
	}
	base := safeBase(t)
	sticky := filepath.Join(base, "sticky")
	a, real := filepath.Join(sticky, "a"), filepath.Join(sticky, "real")
	for _, d := range []string{sticky, a, real} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(sticky, os.ModeSticky|0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(a, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "link")
	symlink(t, a+"/../real", link)
	wantErr(t, MkdirAll(filepath.Join(link, "gomcp")), must(filepath.EvalSymlinks(a))+" is owned by uid 65534")

	if err := os.Chown(a, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := MkdirAll(filepath.Join(link, "gomcp")); err != nil {
		t.Errorf("with a owned by root: %v", err)
	}
}

// TestResolve: resolve finds what filepath.EvalSymlinks does.
func TestResolve(t *testing.T) {
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "a", "b", "c"), 0o700); err != nil {
		t.Fatal(err)
	}
	// The targets are written out, as filepath.Join would clean away
	// their "." and "..". A ".." after a link goes up from where the link
	// leads: back is a/b/c, where cleaning "rel/./../b/c/." gives b/c.
	symlink(t, "a/b", filepath.Join(base, "rel"))
	symlink(t, filepath.Join(base, "a"), filepath.Join(base, "abs"))
	symlink(t, "../../rel/c", filepath.Join(base, "a", "b", "up"))
	symlink(t, "abs/b/up/./../c", filepath.Join(base, "chain"))
	symlink(t, "rel/./../b/c/.", filepath.Join(base, "back"))
	symlink(t, "loop", filepath.Join(base, "loop"))
	for _, p := range []string{
		filepath.Join(base, "a", "b", "c"),
		filepath.Join(base, "rel", "c"),
		filepath.Join(base, "abs", "b"),
		filepath.Join(base, "a", "b", "up"),
		filepath.Join(base, "chain"),
		filepath.Join(base, "back"),
		base,
		"/",
	} {
		want := must(filepath.EvalSymlinks(p))
		if got, _, err := resolve(p, os.Geteuid()); got != want || err != nil {
			t.Errorf("resolve(%s) = %q, %v, want %q", p, got, err, want)
		}
	}
	// The directories to check include base, which holds back and rel,
	// and a/b, which the ".." leaves.
	real := must(filepath.EvalSymlinks(base))
	_, dirs, _ := resolve(filepath.Join(base, "back"), os.Geteuid())
	for _, d := range []string{real, filepath.Join(real, "a", "b")} {
		if !slices.Contains(dirs, d) {
			t.Errorf("resolve(back) dirs = %q, want %s among them", dirs, d)
		}
	}
	wantErr(t, errOf(resolve(filepath.Join(base, "loop"), os.Geteuid())), "too many levels")
	wantErr(t, errOf(resolve(filepath.Join(base, "none"), os.Geteuid())), "no such file")
}

// TestResolveLinkOwner: resolve refuses a symlink owned by neither root
// nor the given uid. As a normal user the test's own link stands in for
// another user's, by passing a uid other than its owner's; as root that
// does not work (root's links are always accepted), and
// TestParentsSymlinkOwner covers it.
func TestResolveLinkOwner(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root's own link is always accepted")
	}
	base := t.TempDir()
	link := filepath.Join(base, "link")
	symlink(t, base, link)
	other := os.Geteuid() + 1
	want := fmt.Sprintf("%s is a symlink owned by uid %d", filepath.Join(must(filepath.EvalSymlinks(base)), "link"), os.Geteuid())
	wantErr(t, errOf(resolve(link, other)), want)
	if _, _, err := resolve(link, os.Geteuid()); err != nil {
		t.Errorf("resolve through the user's own link: %v", err)
	}
}

// errOf returns the error of a call that returns two values and an error.
func errOf[T, U any](_ T, _ U, err error) error { return err }

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
