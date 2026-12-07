//go:build linux

package tools

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// fsizeDirEnv names the directory TestFileSizeLimitChild works in; only
// TestFileSizeLimit sets it.
const fsizeDirEnv = "GOMCP_TEST_FSIZE_DIR"

// A write that fails part way (here at the file size limit, as with a full
// disk or quota) must leave the file as it was, and a new file that does
// not fit must not be left behind. The limit binds the whole process, so
// the writes run in a child process: in this one it would also fail the
// writes of go test's own log (-test.testlogfile).
func TestFileSizeLimit(t *testing.T) {
	dir := t.TempDir()
	orig := "HEADER\n" + strings.Repeat("a line of the original file\n", 128) // 3591 bytes
	conf, linked, small, log := filepath.Join(dir, "conf"), filepath.Join(dir, "linked"), filepath.Join(dir, "small"), filepath.Join(dir, "log")
	for _, p := range []string{conf, linked, small, log} {
		if err := os.WriteFile(p, []byte(orig), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(linked, linked+".2"); err != nil {
		t.Fatal(err)
	}
	// Files already over the limit: a write can change the part below it,
	// and fails at the limit.
	large := "HEADER\n" + strings.Repeat("a line of the original file\n", 300) // 8407 bytes
	for _, name := range []string{"large", "large.edit", "large.log", "probe"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(large), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	st, _ := os.Stat(conf)
	exe, err := os.Executable()
	if err != nil {
		t.Skip(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestFileSizeLimitChild$", "-test.v")
	cmd.Env = append(os.Environ(), fsizeDirEnv+"="+dir)
	out, err := cmd.CombinedOutput()
	switch {
	case err != nil:
		t.Fatalf("the child failed: %v\n%s", err, out)
	case strings.Contains(string(out), "--- SKIP: TestFileSizeLimitChild"):
		t.Skipf("the child skipped:\n%s", out)
	case !strings.Contains(string(out), "--- PASS: TestFileSizeLimitChild"):
		t.Fatalf("the child did not run:\n%s", out)
	}
	for _, p := range []string{conf, linked, linked + ".2"} {
		if got := readString(t, p); got != orig {
			t.Errorf("%s now holds %d bytes: %.40q", p, len(got), got)
		}
	}
	for _, name := range []string{"large", "large.edit", "large.log"} {
		if got := readString(t, filepath.Join(dir, name)); got != large {
			t.Errorf("%s now holds %d bytes: %.40q", name, len(got), got)
		}
	}
	if got, want := readString(t, small), strings.Replace(orig, "HEADER\n", "", 1); got != want {
		t.Errorf("small holds %d bytes, want %d", len(got), len(want))
	}
	// An append that fails part way is not undone: what it added stays.
	if got, want := readString(t, log), orig+strings.Repeat("z", 4096-len(orig)); got != want {
		t.Errorf("log holds %d bytes, want %d", len(got), len(want))
	}
	sameFile(t, conf, st)
	onlyFiles(t, dir, "conf", "large", "large.edit", "large.log", "linked", "linked.2", "log", "probe", "small")
}

// TestFileSizeLimitChild is TestFileSizeLimit's child process.
func TestFileSizeLimitChild(t *testing.T) {
	dir := os.Getenv(fsizeDirEnv)
	if dir == "" {
		t.Skip("run by TestFileSizeLimit")
	}
	cs := connect(t, Config{})
	var lim syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &lim); err != nil {
		t.Skip(err)
	}
	// Writes past 4 KiB fail with EFBIG (the Go runtime ignores SIGXFSZ).
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 4096, Max: lim.Max}); err != nil {
		t.Skip(err)
	}
	defer syscall.Setrlimit(syscall.RLIMIT_FSIZE, &lim)
	big := strings.Repeat("x", 6000)
	// A write that fails part way counts what it wrote (os.File's WriteAt
	// would say 0), so rewrite knows what it overwrote.
	f, err := os.OpenFile(filepath.Join(dir, "probe"), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	n, err := seekWriter{f}.WriteAt([]byte(big), 0)
	f.Close()
	if n != 4096 || !errors.Is(err, syscall.EFBIG) {
		t.Errorf("seekWriter wrote %d bytes up to the limit, err %v; want 4096, EFBIG", n, err)
	}
	for _, c := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"write_file", map[string]any{"path": filepath.Join(dir, "conf"), "content": big}, "file too large; the file was not changed"},
		{"edit_file", map[string]any{"path": filepath.Join(dir, "conf"), "old_text": "HEADER", "new_text": big}, "file too large; the file was not changed"},
		{"write_file", map[string]any{"path": filepath.Join(dir, "linked"), "content": big}, "file too large; the file was not changed"},
		{"edit_file", map[string]any{"path": filepath.Join(dir, "linked.2"), "old_text": "HEADER", "new_text": big}, "file too large; the file was not changed"},
		{"write_file", map[string]any{"path": filepath.Join(dir, "new"), "content": big}, "file too large; the new file was removed"},
		// Shorter, but past the limit: the first 4096 bytes were
		// overwritten, and are put back.
		{"write_file", map[string]any{"path": filepath.Join(dir, "large"), "content": big}, "file too large; the old content was put back"},
		{"edit_file", map[string]any{"path": filepath.Join(dir, "large.edit"), "old_text": "HEADER\n" + strings.Repeat("a line of the original file\n", 10), "new_text": "HEADER\n"}, "file too large; the old content was put back"},
		// An append says how much it added.
		{"write_file", map[string]any{"path": filepath.Join(dir, "log"), "content": strings.Repeat("z", 1000), "append": true}, "file too large; the first 505 of the 1000 bytes were appended, and stay"},
		{"write_file", map[string]any{"path": filepath.Join(dir, "large.log"), "content": "z", "append": true}, "file too large; nothing was appended"},
	} {
		fails(t, cs, c.tool, c.args, c.want)
	}
	// Shrinking needs no new space.
	ok(t, cs, "edit_file", map[string]any{"path": filepath.Join(dir, "small"), "old_text": "HEADER\n", "new_text": ""})
}

// On a full file system, an edit that shrinks a file works (it needs no
// new space), one that grows it fails and leaves the file as it was, a
// write that fails part way over a hole puts back what it overwrote, and
// a new file that does not fit is not left behind. Mounting a small tmpfs
// needs root.
func TestWriteFullDisk(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to mount a small tmpfs")
	}
	dir := t.TempDir()
	if err := syscall.Mount("gomcp-test", dir, "tmpfs", 0, "size=64k,mode=0700"); err != nil {
		t.Skipf("mount tmpfs: %v", err)
	}
	t.Cleanup(func() { syscall.Unmount(dir, syscall.MNT_DETACH) })
	line := "a line of the original file\n"
	orig := "HEADER\n" + strings.Repeat(line, 290) // 8127 bytes: two pages
	conf := filepath.Join(dir, "conf")
	if err := os.WriteFile(conf, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(conf)
	// A sparse file: overwriting its hole takes new space.
	sparse := filepath.Join(dir, "sparse")
	if err := os.WriteFile(sparse, []byte("HEADER\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(sparse, 32<<10); err != nil {
		t.Fatal(err)
	}
	fill, err := os.Create(filepath.Join(dir, "fill"))
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := fill.Write(make([]byte, 4096)); err != nil {
			break // full
		}
	}
	fill.Close()
	cs := connect(t, Config{})
	// More than a page more: that needs new space.
	fails(t, cs, "edit_file", map[string]any{"path": conf, "old_text": "HEADER", "new_text": strings.Repeat("x", 6000)}, "no space left on device; the file was not changed")
	fails(t, cs, "write_file", map[string]any{"path": conf, "content": orig + strings.Repeat("y", 6000)}, "no space left on device; the file was not changed")
	if got := readString(t, conf); got != orig {
		t.Errorf("conf now holds %d bytes: %.40q", len(got), got)
	}
	fails(t, cs, "write_file", map[string]any{"path": filepath.Join(dir, "new"), "content": strings.Repeat("y", 8000)}, "the new file was removed")
	// Shorter, but the hole it overwrites takes space: the part written
	// before the disk was full is put back.
	fails(t, cs, "write_file", map[string]any{"path": sparse, "content": strings.Repeat("y", 20000)}, "no space left on device; the old content was put back")
	if got, want := readString(t, sparse), "HEADER\n"+string(make([]byte, 32<<10-7)); got != want {
		t.Errorf("sparse now holds %d bytes: %.40q", len(got), got)
	}
	ok(t, cs, "edit_file", map[string]any{"path": conf, "old_text": "HEADER\n" + strings.Repeat(line, 100), "new_text": "HEADER\n"})
	if got, want := readString(t, conf), "HEADER\n"+strings.Repeat(line, 190); got != want {
		t.Errorf("conf holds %d bytes, want %d", len(got), len(want))
	}
	sameFile(t, conf, st)
	onlyFiles(t, dir, "conf", "fill", "sparse")
}

// inotifyEvents runs fn and returns the masks of the inotify events (of
// those in mask) on path meanwhile; ok is false where inotify cannot watch
// path, and fn runs all the same.
func inotifyEvents(path string, mask uint32, fn func()) (events []uint32, ok bool) {
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		fn()
		return nil, false
	}
	defer syscall.Close(fd)
	if _, err := syscall.InotifyAddWatch(fd, path, mask); err != nil {
		fn()
		return nil, false
	}
	fn()
	buf := make([]byte, 64<<10)
	for {
		n, err := syscall.Read(fd, buf)
		if err != nil || n <= 0 {
			return events, true // EAGAIN: no more
		}
		for b := buf[:n]; len(b) >= syscall.SizeofInotifyEvent; {
			events = append(events, binary.NativeEndian.Uint32(b[4:]))
			b = b[syscall.SizeofInotifyEvent+int(binary.NativeEndian.Uint32(b[12:])):]
		}
	}
}

// Files in /proc are written as the tools always did: opened once, with
// O_TRUNC, and written at once (they cannot be synced, and some refuse
// pwrite). The writes rewrite makes are made to fail here, so the test
// fails if a pseudo file is written as a stored one. Some kernel files
// take one writer at a time, or act when one closes them: each call opens
// the file for writing once.
func TestWriteProcFile(t *testing.T) {
	cs := connect(t, Config{})
	comm := "/proc/" + itoa(uint64(os.Getpid())) + "/comm"
	old := readString(t, comm)
	defer os.WriteFile(comm, []byte(strings.TrimSuffix(old, "\n")), 0)
	failWrites(t, failingWriter{allow: 0})
	for _, c := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"write_file", map[string]any{"path": comm, "content": "gomcp-test"}, "gomcp-test"},
		{"edit_file", map[string]any{"path": comm, "old_text": "test", "new_text": "edit"}, "gomcp-edit"},
	} {
		// IN_MODIFY too, or two IN_CLOSE_WRITE in a row would be merged.
		events, watched := inotifyEvents(comm, syscall.IN_OPEN|syscall.IN_MODIFY|syscall.IN_CLOSE_WRITE, func() {
			ok(t, cs, c.tool, c.args)
		})
		if got := readString(t, comm); strings.TrimSpace(got) != c.want {
			t.Errorf("%s: comm = %q, want %q", c.tool, got, c.want)
		}
		closes := 0
		for _, e := range events {
			if e&syscall.IN_CLOSE_WRITE != 0 {
				closes++
			}
		}
		switch {
		case !watched:
			t.Log("inotify cannot watch comm: the opens are not counted")
		case closes != 1:
			t.Errorf("%s opened comm for writing %d times, want once (events %x)", c.tool, closes, events)
		}
	}
}

// Pseudo files are told apart by the file system of a path and of an
// open file.
func TestPseudoFiles(t *testing.T) {
	if !pseudoPath("/proc/self/comm") {
		t.Error("pseudoPath(/proc/self/comm) = false")
	}
	f, err := os.Open("/proc/self/comm")
	if err != nil {
		t.Fatal(err)
	}
	if !isPseudo(f) {
		t.Error("isPseudo(/proc/self/comm) = false")
	}
	f.Close()
	path := filepath.Join(t.TempDir(), "f")
	os.WriteFile(path, []byte("content\n"), 0o644)
	if pseudoPath(path) {
		t.Errorf("pseudoPath(%s) = true", path)
	}
	f, err = os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if isPseudo(f) {
		t.Errorf("isPseudo(%s) = true", path)
	}
}

// /proc files say they are empty: edit_file must not read one without
// end. (pagemap may also refuse a read that is not 8-byte aligned.)
func TestEditFileEndlessProcFile(t *testing.T) {
	cs := connect(t, Config{})
	if out, isErr := call(t, cs, "edit_file", map[string]any{"path": "/proc/self/pagemap", "old_text": "a", "new_text": "b"}); !isErr {
		t.Errorf("edit_file on pagemap = %q", out)
	}
}

// A file written in place keeps its extended attributes (ACLs and SELinux
// labels are kept the same way).
func TestWriteFileKeepsXattrs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "labelled")
	os.WriteFile(path, []byte("old\n"), 0o644)
	if err := syscall.Setxattr(path, "user.gomcp-test", []byte("kept"), 0); err != nil {
		t.Skipf("no user extended attributes here: %v", err)
	}
	st, _ := os.Stat(path)
	cs := connect(t, Config{})
	ok(t, cs, "write_file", map[string]any{"path": path, "content": "new\n"})
	ok(t, cs, "edit_file", map[string]any{"path": path, "old_text": "new", "new_text": "edited"})
	buf := make([]byte, 16)
	n, err := syscall.Getxattr(path, "user.gomcp-test", buf)
	if err != nil || string(buf[:n]) != "kept" {
		t.Errorf("attribute = %q, %v", buf[:max(n, 0)], err)
	}
	if got := readString(t, path); got != "edited\n" {
		t.Errorf("file = %q", got)
	}
	sameFile(t, path, st)
}

// sysctl reads a number from /proc/sys, or 0.
func sysctl(name string) int {
	b, err := os.ReadFile("/proc/sys/" + name)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}

// The kernel's protections of sticky directories such as /tmp bind root
// too: write_file and edit_file must not follow a link another user
// planted there (fs.protected_symlinks), nor write into another user's
// file there (fs.protected_regular), as open(O_CREAT) never did.
func TestStickyDirectoryProtections(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to make files owned by another user")
	}
	const nobody = 65534
	safe := t.TempDir()
	victim := filepath.Join(safe, "victim")
	os.WriteFile(victim, []byte("victim\n"), 0o644)
	created := filepath.Join(safe, "created")
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o777|fs.ModeSticky); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(dir); st.Mode()&fs.ModeSticky == 0 {
		t.Fatalf("%s is not sticky: %v", dir, st.Mode())
	}
	link, dangling, theirs := filepath.Join(dir, "planted"), filepath.Join(dir, "dangling"), filepath.Join(dir, "theirs")
	os.Symlink(victim, link)
	os.Symlink(created, dangling)
	os.WriteFile(theirs, []byte("theirs\n"), 0o666)
	os.Chmod(theirs, 0o666)
	for _, p := range []string{link, dangling, theirs} {
		if err := os.Lchown(p, nobody, nobody); err != nil {
			t.Skip(err)
		}
	}
	cs := connect(t, Config{})
	denied := func(tool string, args map[string]any) {
		t.Helper()
		if out, isErr := call(t, cs, tool, args); !isErr || !strings.Contains(out, "permission denied") {
			t.Errorf("%s %v = %q (error %v), want permission denied", tool, args, out, isErr)
		}
	}
	if sysctl("fs/protected_symlinks") == 0 {
		t.Log("fs.protected_symlinks is off: links not checked")
	} else {
		denied("write_file", map[string]any{"path": link, "content": "planted\n"})
		denied("write_file", map[string]any{"path": link, "content": "planted\n", "append": true})
		denied("edit_file", map[string]any{"path": link, "old_text": "victim", "new_text": "planted"})
		denied("write_file", map[string]any{"path": dangling, "content": "planted\n"})
		denied("write_file", map[string]any{"path": dangling, "content": "planted\n", "append": true})
	}
	if sysctl("fs/protected_regular") == 0 {
		t.Log("fs.protected_regular is off: other users' files not checked")
	} else {
		denied("write_file", map[string]any{"path": theirs, "content": "secret\n"})
		denied("write_file", map[string]any{"path": theirs, "content": "secret\n", "append": true})
		denied("edit_file", map[string]any{"path": theirs, "old_text": "theirs", "new_text": "secret"})
	}
	if got := readString(t, victim); got != "victim\n" {
		t.Errorf("the victim now holds %q", got)
	}
	if _, err := os.Lstat(created); err == nil {
		t.Error("a file was created through the dangling link")
	}
	if got := readString(t, theirs); got != "theirs\n" {
		t.Errorf("the other user's file now holds %q", got)
	}
	onlyFiles(t, dir, "dangling", "planted", "theirs")
}

// fs.protected_symlinks binds the links writeTarget reads, not only the
// open: another user's dangling link in a sticky directory, gone again by
// the time the kernel would check it, must not lead write_file to create
// the file it points to. Another goroutine plants and removes such links,
// one straight to the file and one through a .. after another link, while
// write_file writes through them; inotify watches for the file.
func TestStickyDirectoryRace(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to make links owned by another user")
	}
	if sysctl("fs/protected_symlinks") == 0 {
		t.Skip("fs.protected_symlinks is off")
	}
	const nobody = 65534
	safe, dir := t.TempDir(), t.TempDir()
	if err := os.Chmod(dir, 0o777|fs.ModeSticky); err != nil {
		t.Fatal(err)
	}
	os.Mkdir(filepath.Join(safe, "sub"), 0o700)
	link, next, evil := filepath.Join(dir, "l"), filepath.Join(dir, "l.next"), filepath.Join(dir, "evil")
	os.Symlink(filepath.Join(safe, "sub"), evil)
	if err := os.Lchown(evil, nobody, nobody); err != nil {
		t.Skip(err)
	}
	targets := []string{filepath.Join(safe, "created"), "evil/../created"}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			os.Symlink(targets[i%2], next)
			os.Lchown(next, nobody, nobody)
			os.Rename(next, link)
			os.Remove(link)
		}
	}()
	r := newRegistry(nil, Config{DataDir: t.TempDir()})
	calls, refused, created := 0, 0, 0
	events, watched := inotifyEvents(safe, syscall.IN_CREATE, func() {
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); calls++ {
			_, err := r.writeFile(context.Background(), writeIn{Path: link, Content: "x\n"})
			switch {
			case err == nil:
				// The link was gone: a file was made at the link's own path.
			case strings.Contains(err.Error(), "protected_symlinks"):
				refused++
			case strings.Contains(err.Error(), "new file"):
				created++
			}
		}
	})
	close(stop)
	<-done
	t.Logf("%d calls, %d refused", calls, refused)
	if created > 0 {
		t.Errorf("%d calls created the file a planted link points to (and removed it)", created)
	}
	switch {
	case !watched:
		t.Log("inotify cannot watch the directory: only the end state is checked")
	case len(events) > 0:
		t.Error("files were created in the directory the planted links point to")
	}
	if refused == 0 {
		t.Error("no call saw a planted link")
	}
	onlyFiles(t, safe, "sub")
}

// posixACL encodes a POSIX ACL as the kernel stores it in an extended
// attribute: a version, then tag, permissions and id of each entry.
func posixACL(entries ...[3]uint32) []byte {
	b := binary.LittleEndian.AppendUint32(nil, 2)
	for _, e := range entries {
		b = binary.LittleEndian.AppendUint16(b, uint16(e[0]))
		b = binary.LittleEndian.AppendUint16(b, uint16(e[1]))
		b = binary.LittleEndian.AppendUint32(b, e[2])
	}
	return b
}

// A file with an ACL keeps it, and a requested mode still applies.
func TestWriteFileKeepsACLAndMode(t *testing.T) {
	const userObj, user, groupObj, mask, other, none = 0x01, 0x02, 0x04, 0x10, 0x20, 0xffffffff
	path := filepath.Join(t.TempDir(), "conf")
	os.WriteFile(path, []byte("old\n"), 0o640)
	acl := posixACL([3]uint32{userObj, 6, none}, [3]uint32{user, 4, 65534}, [3]uint32{groupObj, 4, none}, [3]uint32{mask, 4, none}, [3]uint32{other, 0, none})
	if err := syscall.Setxattr(path, "system.posix_acl_access", acl, 0); err != nil {
		t.Skipf("no POSIX ACLs here: %v", err)
	}
	cs := connect(t, Config{})
	ok(t, cs, "write_file", map[string]any{"path": path, "content": "new\n"})
	ok(t, cs, "edit_file", map[string]any{"path": path, "old_text": "new", "new_text": "edited"})
	if _, err := syscall.Getxattr(path, "system.posix_acl_access", nil); err != nil {
		t.Errorf("the ACL was lost: %v", err)
	}
	ok(t, cs, "write_file", map[string]any{"path": path, "content": "newer\n", "mode": "0600"})
	if st, _ := os.Stat(path); st.Mode() != 0o600 {
		t.Errorf("mode %v, want 0600", st.Mode())
	}
}

// holdLease takes a read lease on path (as NFSv4 delegations and Samba's
// oplocks are) and lets go of it 20 ms after a break begins, or after
// never, until the test ends. It reports whether a break began.
func holdLease(t *testing.T, path string, never bool) (broken func() bool) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	fd := f.Fd()
	if _, _, e := syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_SETLEASE, syscall.F_RDLCK); e != 0 {
		f.Close()
		t.Skipf("no lease: %v", e)
	}
	stop, done := make(chan struct{}), make(chan bool, 1)
	go func() {
		defer f.Close()
		seen := false
		for {
			select {
			case <-stop:
				done <- seen
				return
			case <-time.After(time.Millisecond):
			}
			if l, _, _ := syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_GETLEASE, 0); l != syscall.F_RDLCK && !seen {
				seen = true // a break began: F_GETLEASE gives what it breaks to
				if !never {
					time.Sleep(20 * time.Millisecond)
					syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_SETLEASE, syscall.F_UNLCK)
				}
			}
		}
	}()
	var once bool
	stopped := func() bool {
		if !once {
			once = true
			close(stop)
		}
		return <-done
	}
	t.Cleanup(func() {
		if !once {
			stopped()
		}
	})
	return stopped
}

// An open for writing breaks a lease on the file and, with O_NONBLOCK,
// fails until the holder lets go: write_file and edit_file wait for that,
// as an open without O_NONBLOCK does, while their call lasts.
func TestWriteLeasedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "leased")
	cs := connect(t, Config{})
	for _, c := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"write_file", map[string]any{"content": "new\n"}, "new\n"},
		{"write_file", map[string]any{"content": "more\n", "append": true}, "old\nmore\n"},
		{"edit_file", map[string]any{"old_text": "old", "new_text": "new"}, "new\n"},
	} {
		os.WriteFile(path, []byte("old\n"), 0o644)
		broken := holdLease(t, path, false)
		c.args["path"] = path
		ok(t, cs, c.tool, c.args)
		if !broken() {
			t.Errorf("%s %v: the lease was not broken", c.tool, c.args)
		}
		if got := readString(t, path); got != c.want {
			t.Errorf("%s %v: file = %q", c.tool, c.args, got)
		}
	}
	// A holder that does not let go: the error says why, once the call ends.
	os.WriteFile(path, []byte("old\n"), 0o644)
	holdLease(t, path, true)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	was, _ := os.Lstat(path)
	if _, err := rewriteFile(ctx, path, path, was, []byte("new\n"), writeOpts{perm: 0o644}); err == nil || !strings.Contains(err.Error(), "a lease or delegation holder") {
		t.Errorf("err = %v", err)
	}
}

// A symlink with .. in its target, in a directory reached through a magic
// link such as /proc/<pid>/root or cwd (a container's files), is written
// where the kernel leads, which is not where the magic link's text does.
// Here that text names a directory this user cannot search, so only the
// kernel gets there.
func TestWriteThroughMagicLinkDotDot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root searches any directory")
	}
	locked := filepath.Join(t.TempDir(), "locked")
	dir := filepath.Join(locked, "dir")
	os.MkdirAll(filepath.Join(dir, "sub"), 0o755)
	os.WriteFile(filepath.Join(dir, "x"), []byte("old\n"), 0o644)
	os.Symlink("../x", filepath.Join(dir, "sub", "link"))
	os.Symlink("../new", filepath.Join(dir, "sub", "dangling"))
	d, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	t.Chdir(dir)
	cs := connect(t, Config{})
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	for _, via := range []string{"/proc/self/fd/" + strconv.Itoa(int(d.Fd())), "/proc/self/cwd"} {
		ok(t, cs, "write_file", map[string]any{"path": via + "/sub/link", "content": via + "\n"})
		ok(t, cs, "edit_file", map[string]any{"path": via + "/sub/link", "old_text": "\n", "new_text": " edited\n"})
		ok(t, cs, "write_file", map[string]any{"path": via + "/sub/dangling", "content": via + "\n"})
		os.Chmod(locked, 0o755)
		if got := readString(t, filepath.Join(dir, "x")); got != via+" edited\n" {
			t.Errorf("%s: x = %q", via, got)
		}
		if got := readString(t, filepath.Join(dir, "new")); got != via+"\n" {
			t.Errorf("%s: new = %q", via, got)
		}
		os.Remove(filepath.Join(dir, "new"))
		os.Chmod(locked, 0)
	}
}

// A holder that does not let go is waited for at most a little over the
// time after which the kernel ends its lease (leaseWait), not for as long
// as the call lasts, which write_file and edit_file do not limit.
func TestWriteLeaseWaitEnds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "leased")
	os.WriteFile(path, []byte("old\n"), 0o644)
	holdLease(t, path, true)
	was := leaseWait
	t.Cleanup(func() { leaseWait = was })
	leaseWait = func() time.Duration { return 200 * time.Millisecond }
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, _ := os.Lstat(path)
	_, err := rewriteFile(ctx, path, path, st, []byte("new\n"), writeOpts{perm: 0o644})
	if err == nil || !strings.Contains(err.Error(), "a lease or delegation holder") || ctx.Err() != nil {
		t.Errorf("err = %v, with the call's context %v", err, ctx.Err())
	}
}

// Through /proc/<pid>/cwd of a process in another mount namespace (a
// container), a symlink with .. in its target is written where that
// process sees it. The host has the same directories at that path, with
// another file in them, which the magic link's text names.
func TestWriteThroughMagicLinkOtherNamespace(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to make a mount namespace")
	}
	unshare, err := exec.LookPath("unshare")
	if err != nil {
		t.Skip("no unshare")
	}
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "etc"), 0o755)
	os.MkdirAll(filepath.Join(dir, "usr"), 0o755)
	os.WriteFile(filepath.Join(dir, "usr", "x"), []byte("host\n"), 0o644)
	const script = `mount -t tmpfs none "$1" && cd "$1" && mkdir etc usr && echo ns > usr/x &&
ln -s ../usr/x etc/link && ln -s ../usr/new etc/dangling && echo ready && exec sleep 600`
	cmd := exec.Command(unshare, "-m", "--propagation", "private", "sh", "-c", script, "sh", dir)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	if line, _ := bufio.NewReader(out).ReadString('\n'); line != "ready\n" {
		t.Skipf("no mount namespace: %s", stderr.String())
	}
	cwd := "/proc/" + strconv.Itoa(cmd.Process.Pid) + "/cwd"
	cs := connect(t, Config{})
	ok(t, cs, "write_file", map[string]any{"path": cwd + "/etc/link", "content": "new\n"})
	ok(t, cs, "edit_file", map[string]any{"path": cwd + "/etc/link", "old_text": "new", "new_text": "edited"})
	ok(t, cs, "write_file", map[string]any{"path": cwd + "/etc/dangling", "content": "made\n"})
	if got := readString(t, cwd+"/usr/x"); got != "edited\n" {
		t.Errorf("x = %q", got)
	}
	if got := readString(t, cwd+"/usr/new"); got != "made\n" {
		t.Errorf("new = %q", got)
	}
	if got := readString(t, filepath.Join(dir, "usr", "x")); got != "host\n" {
		t.Errorf("the host's x = %q", got)
	}
	if _, err := os.Lstat(filepath.Join(dir, "usr", "new")); err == nil {
		t.Error("the host got a new file")
	}
}

// The opens of one call (leaseCall) share one leaseWait: once it is over,
// a later open a lease holder refuses fails at once instead of waiting as
// long again. Only lower bounds hold on a loaded machine, so the first
// open waits all of leaseWait, and the second not even half of it.
func TestWriteLeaseWaitIsPerCall(t *testing.T) {
	path := filepath.Join(t.TempDir(), "leased")
	os.WriteFile(path, []byte("old\n"), 0o644)
	holdLease(t, path, true)
	was := leaseWait
	t.Cleanup(func() { leaseWait = was })
	const wait = time.Second
	leaseWait = func() time.Duration { return wait }
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ctx = leaseCall(ctx)
	for i := range 2 {
		start := time.Now()
		_, err := openFile(ctx, path, os.O_WRONLY|openNonblock, 0)
		took := time.Since(start)
		if err == nil || !strings.Contains(err.Error(), "a lease or delegation holder") {
			t.Fatalf("open %d: err = %v", i, err)
		}
		if i == 0 && took < wait {
			t.Errorf("the first open waited %v, want %v", took, wait)
		}
		if i == 1 && took >= wait/2 {
			t.Errorf("the second open waited %v: the call's wait was over", took)
		}
	}
}
