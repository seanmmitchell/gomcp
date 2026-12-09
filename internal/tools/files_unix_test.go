//go:build unix

package tools

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestFIFOIsRefused(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "ctl")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	cs := connect(t, Config{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		fails(t, cs, "read_file", map[string]any{"path": fifo}, "named pipe")
		fails(t, cs, "wait_for", map[string]any{"file": fifo, "pattern": "x", "timeout": 1}, "named pipe")
		fails(t, cs, "search_text", map[string]any{"path": fifo, "pattern": "x"}, "named pipe")
		fails(t, cs, "write_file", map[string]any{"path": fifo, "content": "x"}, "named pipe")
		fails(t, cs, "write_file", map[string]any{"path": fifo, "content": "x", "append": true}, "named pipe")
		fails(t, cs, "edit_file", map[string]any{"path": fifo, "old_text": "x", "new_text": "y"}, "named pipe")
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("a tool blocked opening a FIFO")
	}
}

func TestUnreadableArtifact(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires an unprivileged user")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "artifact")
	if err := os.WriteFile(path, []byte("marker\n"), 0); err != nil {
		t.Fatal(err)
	}
	cs := connect(t, Config{})
	for _, tool := range []string{"read_file", "search_text", "wait_for"} {
		args := map[string]any{"path": path}
		if tool == "search_text" {
			args["pattern"] = "marker"
		} else if tool == "wait_for" {
			args = map[string]any{"file": path, "pattern": "marker", "existing": true, "timeout": 1}
		}
		fails(t, cs, tool, args, "private, readable copy")
	}
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	fails(t, cs, "list_directory", map[string]any{"path": dir}, "server runs as")
	contains(t, ok(t, cs, "file_info", map[string]any{"path": dir}), "unreadable", "server runs as")
	fails(t, cs, "wait_for", map[string]any{"file": path, "timeout": 1}, "server runs as")
}

func TestWriteFileSetuidBits(t *testing.T) {
	cs := connect(t, Config{})
	dir := t.TempDir()
	for mode, want := range map[string]fs.FileMode{
		"4755": 0o755 | fs.ModeSetuid,
		"2755": 0o755 | fs.ModeSetgid,
	} {
		path := filepath.Join(dir, "f"+mode)
		ok(t, cs, "write_file", map[string]any{"path": path, "content": "x", "mode": mode})
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := st.Mode() & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky); got != want {
			t.Errorf("mode %s: file has %v, want %v", mode, got, want)
		}
	}
}

func TestDevicesAreRefused(t *testing.T) {
	cs := connect(t, Config{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		fails(t, cs, "edit_file", map[string]any{"path": "/dev/zero", "old_text": "a", "new_text": "b"}, "character device")
		fails(t, cs, "write_file", map[string]any{"path": "/dev/null", "content": "x"}, "character device")
		fails(t, cs, "write_file", map[string]any{"path": "/dev/null", "content": "x", "append": true}, "character device")
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("a tool read a device without end")
	}
}

func TestWriteFileKeepsMode(t *testing.T) {
	cs := connect(t, Config{})
	dir := t.TempDir()
	// A write by a user other than root clears setuid, and setgid with
	// group execute: they are set again.
	for _, mode := range []fs.FileMode{0o640, 0o755, 0o600 | fs.ModeSetgid, 0o750 | fs.ModeSetuid, 0o750 | fs.ModeSetgid} {
		path := filepath.Join(dir, "f"+mode.String())
		os.WriteFile(path, []byte("old\n"), 0o600)
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		was, _ := os.Stat(path)
		for _, out := range []string{
			ok(t, cs, "write_file", map[string]any{"path": path, "content": "new, longer\n"}),
			ok(t, cs, "edit_file", map[string]any{"path": path, "old_text": "new, longer", "new_text": "edited"}),
		} {
			if strings.Contains(out, "could not be set again") {
				t.Errorf("mode %v: %s", mode, out)
			}
		}
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := st.Mode() & keptModeBits; got != mode {
			t.Errorf("mode %v became %v", mode, got)
		}
		sameFile(t, path, was)
	}
	// An explicit mode applies to the existing file.
	path := filepath.Join(dir, "secret")
	os.WriteFile(path, []byte("old\n"), 0o644)
	ok(t, cs, "write_file", map[string]any{"path": path, "content": "new\n", "mode": "0600"})
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", st.Mode())
	}
}

// A writable file in a directory this user cannot write to is written:
// the write makes no new file next to it.
func TestWriteFileReadOnlyDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to any directory")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "conf")
	os.WriteFile(path, []byte("old\n"), 0o644)
	os.Chmod(dir, 0o555)
	defer os.Chmod(dir, 0o755)
	cs := connect(t, Config{})
	ok(t, cs, "write_file", map[string]any{"path": path, "content": "new\n"})
	ok(t, cs, "edit_file", map[string]any{"path": path, "old_text": "new", "new_text": "edited"})
	if got := readString(t, path); got != "edited\n" {
		t.Errorf("file = %q", got)
	}
}

// Another user's file keeps its owner (and its mode). Making one needs root.
func TestWriteFileKeepsOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to make a file owned by another user")
	}
	path := filepath.Join(t.TempDir(), "owned")
	os.WriteFile(path, []byte("old\n"), 0o640)
	if err := os.Chown(path, 65534, 65534); err != nil {
		t.Skip(err)
	}
	was, _ := os.Stat(path)
	cs := connect(t, Config{})
	ok(t, cs, "write_file", map[string]any{"path": path, "content": "new\n"})
	ok(t, cs, "edit_file", map[string]any{"path": path, "old_text": "new", "new_text": "edited"})
	st, _ := os.Stat(path)
	if s := st.Sys().(*syscall.Stat_t); s.Uid != 65534 || s.Gid != 65534 || st.Mode().Perm() != 0o640 {
		t.Errorf("owner %d:%d, mode %v", s.Uid, s.Gid, st.Mode())
	}
	sameFile(t, path, was)
}

// A write clears setuid and setgid: a requested mode is set again after it,
// also when the file is appended to.
func TestWriteFileSetuidInPlace(t *testing.T) {
	cs := connect(t, Config{})
	path := filepath.Join(t.TempDir(), "tool")
	os.WriteFile(path, []byte("old\n"), 0o755)
	for _, args := range []map[string]any{
		{"path": path, "content": "new\n", "mode": "4755"},
		{"path": path, "content": "more\n", "mode": "2755", "append": true},
	} {
		ok(t, cs, "write_file", args)
		st, _ := os.Stat(path)
		if want := octalMode(map[string]uint64{"4755": 0o4755, "2755": 0o2755}[args["mode"].(string)]); st.Mode()&keptModeBits != want {
			t.Errorf("%v: mode %v, want %v", args, st.Mode(), want)
		}
	}
}

// With a requested mode, the file is written under what both its old mode
// and the requested one allow, and gets the requested mode once the new
// content is in: no one either mode leaves out can open it during the
// write (a program that already had it open can still read it). After a
// failed write the file gets its old mode back if it holds its old
// content, and keeps the narrower one if not.
func TestWriteFileModeWhileWriting(t *testing.T) {
	cs := connect(t, Config{})
	path := filepath.Join(t.TempDir(), "key")
	const old = "old content\n"
	for _, c := range []struct {
		name         string
		old          fs.FileMode
		mode         string
		w            failingWriter
		content      string
		want         string // in the error; "" for none
		while, after fs.FileMode
	}{
		{"wider", 0o600, "0644", failingWriter{allow: unlimited}, "a longer secret\n", "", 0o600, 0o644},
		{"wider, growth fails", 0o600, "0644", failingWriter{allow: 0}, "a longer secret\n", "the file was not changed", 0o600, 0o600},
		{"narrower", 0o644, "0600", failingWriter{allow: unlimited}, "secret\n", "", 0o600, 0o600},
		{"narrower, put back", 0o644, "0600", failingWriter{allow: 3}, "secret\n", "the old content was put back", 0o600, 0o644},
		{"narrower, damaged", 0o644, "0600", failingWriter{allow: 3, again: true}, "TOPSECRET\n", "it was left with mode 0600", 0o600, 0o600},
		{"both", 0o640, "0604", failingWriter{allow: unlimited}, "new\n", "", 0o600, 0o604},
		{"setuid", 0o755, "4750", failingWriter{allow: unlimited}, "#!/bin/sh\n", "", 0o750, 0o750 | fs.ModeSetuid},
	} {
		t.Run(c.name, func(t *testing.T) {
			os.WriteFile(path, []byte(old), 0o600)
			os.Chmod(path, c.old)
			var while []fs.FileMode
			w := c.w
			w.onWrite = func() {
				if st, err := os.Stat(path); err == nil {
					while = append(while, st.Mode()&keptModeBits)
				}
			}
			failWrites(t, w)
			args := map[string]any{"path": path, "content": c.content, "mode": c.mode}
			if c.want == "" {
				ok(t, cs, "write_file", args)
			} else {
				fails(t, cs, "write_file", args, c.want)
			}
			if len(while) == 0 {
				t.Error("nothing was written")
			}
			for _, m := range while {
				if m != c.while {
					t.Errorf("mode %v while writing, want %v", m, c.while)
				}
			}
			if st, _ := os.Stat(path); st.Mode()&keptModeBits != c.after {
				t.Errorf("mode %v after, want %v", st.Mode(), c.after)
			}
		})
	}
}

// Without a requested mode, a write sets the setuid and setgid bits it
// cleared again, and leaves the rest of a mode someone else set meanwhile.
func TestWriteFileKeepsModeChangedMeanwhile(t *testing.T) {
	cs := connect(t, Config{})
	path := filepath.Join(t.TempDir(), "tool")
	os.WriteFile(path, []byte("old\n"), 0o755)
	os.Chmod(path, 0o755|fs.ModeSetuid)
	failWrites(t, failingWriter{allow: unlimited, onWrite: func() { os.Chmod(path, 0o700|fs.ModeSetuid) }})
	ok(t, cs, "write_file", map[string]any{"path": path, "content": "new\n"})
	if st, _ := os.Stat(path); st.Mode()&keptModeBits != 0o700|fs.ModeSetuid {
		t.Errorf("mode %v, want %v", st.Mode(), 0o700|fs.ModeSetuid)
	}
}

// A file this user may write but not read is written too, opened write
// only. Its old content cannot be kept, so a failure after part of it was
// overwritten says the file may be damaged.
func TestWriteFileWriteOnly(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "drop")
	os.WriteFile(path, []byte("old content\n"), 0o600)
	os.Chmod(path, 0o200)
	st, _ := os.Stat(path)
	read := func() string {
		t.Helper()
		os.Chmod(path, 0o600)
		defer os.Chmod(path, 0o200)
		return readString(t, path)
	}
	cs := connect(t, Config{})
	for _, content := range []string{"new and longer content\n", "short\n", "same\n", "five\n", ""} {
		ok(t, cs, "write_file", map[string]any{"path": path, "content": content})
		if got := read(); got != content {
			t.Errorf("file = %q, want %q", got, content)
		}
	}
	ok(t, cs, "write_file", map[string]any{"path": path, "content": "old content\n"})
	failWrites(t, failingWriter{allow: 0})
	fails(t, cs, "write_file", map[string]any{"path": path, "content": "new and longer content\n"}, "the file was not changed")
	if got := read(); got != "old content\n" {
		t.Errorf("file = %q", got)
	}
	failWrites(t, failingWriter{allow: 2})
	fails(t, cs, "write_file", map[string]any{"path": path, "content": "new\n"}, "could not be read beforehand")
	if now, _ := os.Stat(path); now.Mode() != st.Mode() {
		t.Errorf("mode %v became %v", st.Mode(), now.Mode())
	}
	sameFile(t, path, st)
	onlyFiles(t, dir, "drop")
}

// On a server without bash, a dangling symlink does not lead a write into
// gomcp's private state: the file a write would create is checked where
// the kernel creates it, with a .. taken after the links before it.
func TestWritePrivateStateThroughDotDot(t *testing.T) {
	l := newStateLayout(t)
	a, c := filepath.Join(l.base, "a"), filepath.Join(l.data, "c")
	os.Mkdir(a, 0o755)
	os.Mkdir(c, 0o700)
	os.Symlink(c, filepath.Join(a, "sub"))
	link := filepath.Join(a, "l")
	if err := os.Symlink("sub/../planted", link); err != nil {
		t.Skip(err)
	}
	planted := filepath.Join(l.data, "planted")
	cs := connect(t, Config{DataDir: l.data, PrivatePaths: l.dbFiles(), Disabled: []string{"bash"}})
	fails(t, cs, "write_file", map[string]any{"path": link, "content": "x\n"}, "private state")
	fails(t, cs, "write_file", map[string]any{"path": link, "content": "x\n", "append": true}, "private state")
	fails(t, cs, "edit_file", map[string]any{"path": link, "old_text": "x", "new_text": "y"}, "private state")
	if _, err := os.Lstat(planted); err == nil {
		t.Fatal("a file was created in the data directory")
	}
	// With bash the same write is let through: it does lead there.
	cs = connect(t, Config{DataDir: l.data, PrivatePaths: l.dbFiles()})
	ok(t, cs, "write_file", map[string]any{"path": link, "content": "x\n"})
	if got := readString(t, planted); got != "x\n" {
		t.Errorf("planted = %q", got)
	}
}

// A dangling symlink is written through where the kernel creates its
// target: a .. in the link's target is taken on disk, after the links
// before it, not as text.
func TestWriteFileDanglingSymlinkDotDot(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	os.Mkdir(a, 0o755)
	os.MkdirAll(filepath.Join(b, "c"), 0o755)
	os.Symlink("../b/c", filepath.Join(a, "sub"))
	link := filepath.Join(a, "l")
	if err := os.Symlink("sub/../new", link); err != nil {
		t.Skip(err)
	}
	cs := connect(t, Config{})
	ok(t, cs, "write_file", map[string]any{"path": link, "content": "x\n"})
	if got := readString(t, filepath.Join(b, "new")); got != "x\n" {
		t.Errorf("b/new = %q", got)
	}
	through, err := os.Stat(link)
	if real, _ := os.Stat(filepath.Join(b, "new")); err != nil || !os.SameFile(through, real) {
		t.Errorf("the link does not lead to b/new (%v)", err)
	}
	// The kernel finds no directory for this one: nothing is created.
	os.Symlink("../b/gone", filepath.Join(a, "sub2"))
	os.Symlink("sub2/../new2", filepath.Join(a, "l2"))
	fails(t, cs, "write_file", map[string]any{"path": filepath.Join(a, "l2"), "content": "x\n"}, "no such file or directory")
	onlyFiles(t, a, "l", "l2", "sub", "sub2")
	onlyFiles(t, b, "c", "new")
}

// file_info shows what the file it opened is: a named pipe that takes the
// place of a file between the Lstat and the open is shown as a pipe, not
// as a file that cannot be read. Another goroutine swaps the two.
func TestFileInfoShowsOpenFile(t *testing.T) {
	dir := t.TempDir()
	path, fifo, file := filepath.Join(dir, "x"), filepath.Join(dir, "fifo"), filepath.Join(dir, "file")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	os.WriteFile(file, []byte("text\n"), 0o644)
	if err := os.Link(fifo, path+".fifo"); err != nil {
		t.Skip(err)
	}
	os.Link(file, path+".file")
	stop := make(chan struct{})
	swapped := make(chan struct{})
	go func() {
		defer close(swapped)
		for {
			select {
			case <-stop:
				return
			default:
			}
			os.Link(fifo, path+".fifo")
			os.Rename(path+".fifo", path)
			os.Link(file, path+".file")
			os.Rename(path+".file", path)
		}
	}()
	defer func() { close(stop); <-swapped }()
	r := newRegistry(nil, Config{DataDir: t.TempDir()})
	raced := 0
	deadline := time.Now().Add(5 * time.Second)
	for i := 0; i < 20000 && time.Now().Before(deadline); i++ {
		out, err := r.fileInfo(context.Background(), infoIn{Path: path})
		if err != nil {
			continue // between the swaps
		}
		if strings.Contains(out, "is a named pipe") {
			raced++
			if !strings.Contains(out, "type:     named pipe") {
				t.Fatalf("the open file is a pipe, but file_info says:\n%s", out)
			}
		}
	}
	t.Logf("%d races seen", raced)
}

// madeByOpen tells the empty mode-0000 file rewriteFile's open makes for a
// file that went away from that file, also when the new file has the old
// one's inode number, as on ext4. Here the same file, emptied and given
// mode 0000, stands in for such a new file.
func TestMadeByOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	was, _ := os.Lstat(path)
	if madeByOpen(was, was) {
		t.Error("the file itself counts as made by the open")
	}
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	now, _ := os.Lstat(path)
	if !madeByOpen(was, now) {
		t.Error("an empty mode-0000 file with the inode number of a file that was not does not count as made by the open")
	}
	if madeByOpen(now, now) {
		t.Error("an empty mode-0000 file that was one before counts as made by the open")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Lstat(path); madeByOpen(was, st) {
		t.Error("an empty file with a mode counts as made by the open")
	}
}

// A file written with O_TRUNC on FUSE (see TestWriteFuseTruncates) keeps
// its setuid and setgid bits too, which the open clears for a user other
// than root.
func TestWriteFuseTruncatesKeepsMode(t *testing.T) {
	wasFuse, wasWriter := onFuse, writerOf
	t.Cleanup(func() { onFuse, writerOf = wasFuse, wasWriter })
	onFuse = func(string, *os.File) bool { return true }
	writerOf = func(f *os.File) fileWriter { return refusingWriter{fileWriter: seekWriter{f}, err: syscall.EBADF} }
	cs := connect(t, Config{})
	for _, mode := range []fs.FileMode{0o755 | fs.ModeSetuid, 0o750 | fs.ModeSetgid} {
		path := filepath.Join(t.TempDir(), "tool")
		os.WriteFile(path, []byte("old\n"), 0o600)
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		for _, out := range []string{
			ok(t, cs, "write_file", map[string]any{"path": path, "content": "new\n"}),
			ok(t, cs, "edit_file", map[string]any{"path": path, "old_text": "new", "new_text": "edited"}),
		} {
			if strings.Contains(out, "could not be set again") {
				t.Errorf("mode %v: %s", mode, out)
			}
		}
		if got := readString(t, path); got != "edited\n" {
			t.Errorf("mode %v: file = %q", mode, got)
		}
		if st, _ := os.Stat(path); st.Mode()&keptModeBits != mode {
			t.Errorf("mode %v became %v", mode, st.Mode()&keptModeBits)
		}
	}
}

// On FUSE, write_file's mode is set before the O_TRUNC open empties the
// file: a file system that refuses chmod (mountpoint-s3) then leaves the
// file whole, and the error names the file by its path. A mode the file
// has already is not set, and a mode without the owner's write bit does
// not keep the owner from writing it.
func TestWriteFuseTruncatesModeFirst(t *testing.T) {
	wasFuse, wasWriter, wasChmod := onFuse, writerOf, chmodName
	t.Cleanup(func() { onFuse, writerOf, chmodName = wasFuse, wasWriter, wasChmod })
	onFuse = func(string, *os.File) bool { return true }
	writerOf = func(f *os.File) fileWriter { return refusingWriter{fileWriter: seekWriter{f}, err: syscall.EBADF} }
	cs := connect(t, Config{})
	path := filepath.Join(t.TempDir(), "f")
	os.WriteFile(path, []byte("old\n"), 0o640)
	os.Chmod(path, 0o640)
	chmodName = func(string, fs.FileMode) error { return syscall.EPERM }
	fails(t, cs, "write_file", map[string]any{"path": path, "content": "new\n", "mode": "0600"}, "chmod "+path+": "+syscall.EPERM.Error())
	if got := readString(t, path); got != "old\n" {
		t.Errorf("a refused chmod left file = %q", got)
	}
	if st, _ := os.Stat(path); st.Mode() != 0o640 {
		t.Errorf("mode %v", st.Mode())
	}
	ok(t, cs, "write_file", map[string]any{"path": path, "content": "same mode\n", "mode": "0640"})
	if got := readString(t, path); got != "same mode\n" {
		t.Errorf("file = %q", got)
	}
	chmodName = wasChmod
	ok(t, cs, "write_file", map[string]any{"path": path, "content": "read-only\n", "mode": "0400"})
	if got := readString(t, path); got != "read-only\n" {
		t.Errorf("file = %q", got)
	}
	if st, _ := os.Stat(path); st.Mode() != 0o400 {
		t.Errorf("mode %v, want 0400", st.Mode())
	}
}
