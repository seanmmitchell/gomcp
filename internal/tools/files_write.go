package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// write_file and edit_file write a file in place, as gomcp always did, so
// that it stays the same file: it keeps its inode, owner, mode, ACLs,
// extended attributes and SELinux label, its hard links and bind mounts,
// and programs that have it open see the new content. (The kernel drops
// file capabilities, security.capability, on any write, root's too.)
//
// A failed write (disk full, quota, file size limit) leaves the old
// content. Content longer than the file is first written past its old
// end, which takes the new space before any old byte changes, and is cut
// off again if that fails. Then the file is overwritten from the start,
// cut to the new length and synced; if that fails, the old bytes it
// overwrote, kept in memory, are written back. Where even that fails (an
// I/O error, or a copy-on-write file system that is full), the error says
// the file may be damaged. A crash or kill in the middle of a write can
// still leave a mix of old and new content, and readers can see a partly
// written file.
//
// A requested mode is set in two steps: before the write the file gets
// what both its old mode and the requested one allow, and the requested
// mode once the new content is in. So no one either mode leaves out can
// open the file during the write; but a program that already had it open
// can still read it, the new content too.
//
// The kernel decides what may be written: an existing file is opened by
// the path as given, as the tools always did (on Linux with O_CREAT), so
// that the protections of sticky directories such as /tmp
// (fs.protected_symlinks, fs.protected_regular), which bind root too,
// apply. A new file is created with O_EXCL, which does not follow a
// symlink: through a dangling one it is created at the link's target, so
// writeTarget applies fs.protected_symlinks' rule to each link itself,
// before reading it. A new file is removed if writing it fails.
//
// Files of pseudo file systems such as /proc and /sys hold no content to
// keep: they are written as before, opened once with O_TRUNC (which some
// act on) and written at once.
//
// Some FUSE file systems (mountpoint-s3, rclone mount without a VFS cache)
// take only a file opened with O_TRUNC and written from the start. Where
// one refuses the in-place write before it wrote anything, the file is
// written that way (truncWrite), and a failed write can leave it short.
// There is no such fallback off Linux with private state (see openTrunc).

// keptModeBits are the mode bits a written file keeps.
const keptModeBits = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky

// pathLocks serialise write_file and edit_file calls on one file, so two
// edits through this server cannot lose one. Each file has its own lock,
// while a call holds or waits for it, so a write stuck in the kernel holds
// up only calls on its own file. A lock is a channel, so that a call
// waiting for one can be cancelled.
var pathLocks = struct {
	sync.Mutex
	m map[string]*pathLock
}{m: map[string]*pathLock{}}

type pathLock struct {
	ch   chan struct{}
	refs int // calls that hold or wait for it
}

// lockPath waits for the lock of path, or until ctx is done.
func lockPath(ctx context.Context, path string) (unlock func(), err error) {
	// Names that differ in case only can be one file, on any system (a
	// case-insensitive mount such as SMB or vfat on Linux), so they share a
	// lock.
	key := strings.ToLower(path)
	pathLocks.Lock()
	l := pathLocks.m[key]
	if l == nil {
		l = &pathLock{ch: make(chan struct{}, 1)}
		pathLocks.m[key] = l
	}
	l.refs++
	pathLocks.Unlock()
	release := func() {
		pathLocks.Lock()
		if l.refs--; l.refs == 0 {
			delete(pathLocks.m, key)
		}
		pathLocks.Unlock()
	}
	select {
	case l.ch <- struct{}{}:
		return func() { <-l.ch; release() }, nil
	case <-ctx.Done():
		release()
		return nil, ctx.Err()
	}
}

// writeTarget is the function below for write_file and edit_file: on a
// server without bash it also refuses a target in gomcp's private state.
// toolPath checked path, but takes a .. in a dangling link's target as
// text, where the kernel (and writeTarget) take it after the links before
// it.
func (r *registry) writeTarget(path string) (string, error) {
	target, err := writeTarget(path)
	if err != nil {
		return "", err
	}
	if target != path {
		if err := r.private().check(target); err != nil {
			return "", err
		}
	}
	return target, nil
}

// writeTarget returns the file a write to path changes: path itself or,
// for a symlink, its final target (the link stays a link). That must be a
// regular file, or nothing yet. Each link is checked against
// fs.protected_symlinks (mayFollow) before it is read, and the whole way
// again by the kernel (kernelFollows).
func writeTarget(path string) (string, error) {
	p, raw := path, ""
	for hops := 0; ; hops++ {
		st, err := os.Lstat(p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if err := kernelFollows(path, p, nil); err != nil {
				return "", err
			}
			return p, sameParent(path, raw, p)
		case err != nil:
			return "", pathErr(err)
		case st.Mode()&fs.ModeSymlink == 0:
			if err := checkRegular(p, st.Mode()); err != nil {
				return "", err
			}
			return p, kernelFollows(path, p, st)
		case hops == 40:
			return "", fmt.Errorf("%s: too many levels of symbolic links", path)
		}
		if err := mayFollow(p, st); err != nil {
			return "", err
		}
		t, err := os.Readlink(p)
		if err != nil {
			return "", pathErr(err)
		}
		if p, raw, err = linkTarget(p, t); err != nil {
			return "", err
		}
	}
}

// kernelFollows checks that the kernel, too, follows the symlink path to
// target (st, or nothing). It may refuse: fs.protected_symlinks keeps any
// user, root included, from following a link another user planted in a
// sticky directory such as /tmp.
func kernelFollows(path, target string, st fs.FileInfo) error {
	if path == target {
		return nil
	}
	now, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist) && st == nil:
		return nil
	case err == nil && st != nil && os.SameFile(st, now):
		return nil
	case err == nil || errors.Is(err, fs.ErrNotExist):
		return movedErr(path)
	}
	return pathErr(err)
}

// linkTarget resolves t, the target of the symlink at p. It also returns
// t joined to p's directory as text (raw), for sameParent.
func linkTarget(p, t string) (target, raw string, err error) {
	switch {
	case filepath.IsAbs(t):
		raw = t
	case filepath.VolumeName(t) == "" && t != "" && os.IsPathSeparator(t[0]):
		raw = filepath.VolumeName(p) + t // \dir\file on Windows: on the link's drive
	case runtime.GOOS == "windows" && strings.Contains(t, ".."):
		// .. leaves the directory the link really is in.
		dir := filepath.Dir(p)
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			dir = real
		}
		raw = filepath.Join(dir, t)
	default:
		raw = filepath.Dir(p) + string(filepath.Separator) + t
	}
	target = filepath.Clean(raw)
	if runtime.GOOS != "windows" && strings.Contains(t, "..") {
		// The kernel takes each .. on disk, after following the links
		// before it: with sub a link to x/y, sub/../new is x/new, not new.
		dir, base := splitLast(raw)
		real, err := kernelDir(dir)
		if err != nil {
			return "", "", err
		}
		target = filepath.Join(real, base)
	}
	return target, raw, checkLocalPath(target)
}

// kernelDir returns dir, a directory path with .. in it, with its links
// and .. resolved as the kernel resolves them. filepath.EvalSymlinks does
// that, but follows a magic link such as /proc/<pid>/root or cwd by its
// text, which for a process in a container names a directory of the host:
// then dir is walked again, keeping such a link as it is (walkLinks). The
// result must be the directory dir leads to.
func kernelDir(dir string) (string, error) {
	want, err := os.Stat(dir)
	if err != nil {
		return "", pathErr(err)
	}
	same := func(p string) bool {
		st, err := os.Stat(p)
		return err == nil && os.SameFile(want, st)
	}
	if real, err := filepath.EvalSymlinks(dir); err == nil && same(real) {
		return real, nil
	}
	if real, err := walkLinks(dir); err == nil && same(real) {
		return real, nil
	}
	return "", fmt.Errorf("%s: cannot tell which directory the .. in this path leads to, after a link such as /proc/<pid>/root: write the file by a path without that link", dir)
}

// walkLinks resolves the links and .. in path, an absolute path, one name
// at a time, as the kernel does, but keeps a link that does not lead where
// its text does (a magic link) as it is. A .. after such a link is taken
// by name.
func walkLinks(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%s is not absolute", path)
	}
	cur, rest := "/", strings.Split(path, "/")
	for links := 0; len(rest) > 0; {
		name := rest[0]
		rest = rest[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			cur = filepath.Dir(cur)
			continue
		}
		next := filepath.Join(cur, name)
		st, err := os.Lstat(next)
		if err != nil {
			return "", err
		}
		if st.Mode()&fs.ModeSymlink == 0 {
			cur = next
			continue
		}
		if links++; links > 255 {
			return "", fmt.Errorf("%s: too many levels of symbolic links", path)
		}
		t, err := os.Readlink(next)
		if err != nil {
			return "", err
		}
		via := t
		if !filepath.IsAbs(t) {
			via = cur + "/" + t
		}
		if a, err := os.Stat(next); err != nil {
			return "", err
		} else if b, err := os.Stat(via); err != nil || !os.SameFile(a, b) {
			cur = next // a magic link
			continue
		}
		if filepath.IsAbs(t) {
			cur = "/"
		}
		rest = append(strings.Split(t, "/"), rest...)
	}
	return cur, nil
}

// splitLast splits path after its last separator, without cleaning it.
func splitLast(path string) (dir, base string) {
	i := len(path) - 1
	for i >= 0 && !os.IsPathSeparator(path[i]) {
		i--
	}
	return path[:i+1], path[i+1:]
}

// sameParent checks, for target, a missing file that path leads to through
// a symlink, that the directory it is to be created in is the one the
// kernel reaches through raw, the last link's target joined to its
// directory. Windows takes .. in a path by name, so it has no such check:
// there createFile's check that path leads to the new file counts.
func sameParent(path, raw, target string) error {
	if raw == "" || runtime.GOOS == "windows" {
		return nil
	}
	dir, _ := splitLast(raw)
	want, err := os.Stat(dir)
	if err != nil {
		return pathErr(err)
	}
	got, err := os.Stat(filepath.Dir(target))
	if err != nil {
		return pathErr(err)
	}
	if !os.SameFile(want, got) {
		return movedErr(path)
	}
	return nil
}

// checkRegular refuses to write anything but a regular file: opening a
// named pipe waits for a reader, and a device never ends.
func checkRegular(path string, m fs.FileMode) error {
	switch {
	case m.IsRegular():
		return nil
	case m.IsDir():
		return fmt.Errorf("%s is a directory", path)
	}
	return fmt.Errorf("%s is a %s, not a regular file: use bash to write to it", path, fileType(m))
}

// openRegular opens path and checks on the open file that it is a regular
// file. The open does not wait on a named pipe that took the place of a
// checked file (O_NONBLOCK), and on Windows, where Stat calls a pipe a
// file, only the open handle tells. For a file that is not regular it
// returns the open file's stat with the error. An open that a lease holder
// refuses (see openFile) fails at once: openRegularCtx waits.
func openRegular(path string, flag int, perm fs.FileMode) (*os.File, fs.FileInfo, error) {
	return openRegularCtx(noWait, path, flag, perm)
}

// openRegularCtx is openRegular, but waits for a lease holder to let go of
// the file while ctx is live.
func openRegularCtx(ctx context.Context, path string, flag int, perm fs.FileMode) (*os.File, fs.FileInfo, error) {
	f, err := openFile(ctx, path, flag|openNonblock, perm)
	if err != nil {
		return nil, nil, pathErr(err)
	}
	st, err := f.Stat()
	if err == nil && !st.Mode().IsRegular() {
		err = fmt.Errorf("%s is a %s, not a regular file", path, fileType(st.Mode()))
	}
	if err != nil {
		f.Close()
		return nil, st, err
	}
	return f, st, nil
}

// noWait is a context that is done: openRegular's.
var noWait = func() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}()

// openFile opens path. With O_NONBLOCK, an open that conflicts with a
// lease on the file (Linux leases, which NFSv4 delegations and Samba's
// oplocks are) fails with EAGAIN instead of waiting while the holder lets
// go. That open has begun the lease break, and the kernel ends the lease
// after fs.lease-break-time if the holder does not let go, so the open is
// tried again, at growing intervals, while ctx is live and for at most
// leaseWait, counted from the first such wait of the call (see leaseCall).
func openFile(ctx context.Context, path string, flag int, perm fs.FileMode) (*os.File, error) {
	end, ok := ctx.Value(leaseEndKey{}).(*time.Time)
	if !ok {
		end = new(time.Time)
	}
	for wait := 10 * time.Millisecond; ; wait = min(2*wait, 200*time.Millisecond) {
		f, err := os.OpenFile(path, flag, perm)
		if flag&openNonblock == 0 || !errors.Is(err, syscall.EAGAIN) {
			return f, err
		}
		if ctx.Err() == nil && end.IsZero() {
			*end = time.Now().Add(leaseWait())
		}
		if ctx.Err() != nil || !time.Now().Before(*end) {
			return nil, leaseErr(path)
		}
		t := time.NewTimer(min(wait, time.Until(*end)))
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, leaseErr(path)
		case <-t.C:
		}
	}
}

type leaseEndKey struct{}

// leaseCall returns ctx for one write_file or edit_file call, whose opens
// (edit_file reads the file, then opens it to write) then share one
// leaseWait instead of each waiting that long.
func leaseCall(ctx context.Context) context.Context {
	return context.WithValue(ctx, leaseEndKey{}, new(time.Time))
}

// leaseErr is openFile's error for an open a lease holder refused.
func leaseErr(path string) error {
	return fmt.Errorf("open %s: %w: a lease or delegation holder (an NFS or SMB client) has the file open; a retry may work", path, syscall.EAGAIN)
}

// leaseWait is how long openFile waits at most for a lease holder to let
// go: a little over fs.lease-break-time (45 seconds by default), after
// which the kernel ends the lease (a variable for tests).
var leaseWait = func() time.Duration {
	s := 45
	if b, err := os.ReadFile("/proc/sys/fs/lease-break-time"); err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && n >= 0 {
			s = n
		}
	}
	return time.Duration(s)*time.Second + 15*time.Second
}

// errTooLarge: readRegular found the file over its size limit.
var errTooLarge = errors.New("file too large")

// readRegular reads the regular file at path (opened with flag added to
// O_RDONLY), of at most max bytes, unless it is in private. The stat it
// returns is of the open file the content came from.
func readRegular(ctx context.Context, path string, flag int, max int64, private privateState) ([]byte, fs.FileInfo, error) {
	f, st, err := openRegularCtx(ctx, path, os.O_RDONLY|flag, 0)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	if err := private.checkOpen(f); err != nil {
		return nil, nil, err
	}
	if st.Size() > max {
		return nil, st, errTooLarge
	}
	// Through a limit: files in /proc say they are empty.
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	switch {
	case err != nil:
		return nil, st, pathErr(err)
	case int64(len(data)) > max:
		return nil, st, errTooLarge
	}
	return data, st, nil
}

// writeOpts says how saveFile and appendFile write.
type writeOpts struct {
	perm    fs.FileMode  // the mode of a new file (less the umask)
	setMode bool         // give the file exactly perm, new or not
	expect  fs.FileInfo  // edit_file: the version of the file the edit was made on
	orig    []byte       // and its content
	private privateState // gomcp's state, which the open file must not be (see checkOpen)
}

// saveFile makes data the content of target, the file a write to path
// changes (see writeTarget): an existing regular file, written in place,
// or a new one. It returns a note on what the write could not keep.
func saveFile(ctx context.Context, path, target string, data []byte, o writeOpts) (string, error) {
	was, err := os.Lstat(target)
	if errors.Is(err, fs.ErrNotExist) {
		if o.expect != nil {
			return "", changedErr(path)
		}
		return "", createFile(ctx, path, target, data, o)
	}
	return rewriteFile(ctx, path, target, was, data, o)
}

// createFile writes data to target, a new file: path itself, or the
// target of the dangling symlink path (O_EXCL does not follow a link, so
// path is checked to lead to the new file). If the write fails, the new
// file is removed.
func createFile(ctx context.Context, path, target string, data []byte, o writeOpts) error {
	perm := o.perm
	if runtime.GOOS == "windows" {
		perm |= 0o200 // a read-only file could not be removed; setModeAfter sets the mode
	}
	f, st, err := openRegularCtx(ctx, target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	switch {
	case errors.Is(err, fs.ErrExist):
		return movedErr(path)
	case err != nil:
		return err
	}
	// undo closes and removes the new file, if target is still that file,
	// and says what became of it.
	undo := func() string {
		f.Close()
		if now, err := os.Lstat(target); err != nil || !os.SameFile(st, now) {
			return ""
		}
		if err := os.Remove(target); err != nil {
			return "; removing the new file failed (" + errText(err) + ")"
		}
		return "; the new file was removed"
	}
	if err := o.private.checkOpen(f); err != nil {
		return fmt.Errorf("%w%s", err, undo())
	}
	if target != path {
		if now, err := os.Stat(path); err != nil || !os.SameFile(st, now) {
			return fmt.Errorf("%w%s", movedErr(path), undo())
		}
	}
	if err := ctx.Err(); err != nil {
		undo()
		return err
	}
	if err := setModeBefore(f, o); err != nil {
		return fmt.Errorf("%w%s", err, undo())
	}
	w := writerOf(f)
	if _, err := w.WriteAt(data, 0); err != nil {
		return fmt.Errorf("write %s: %s%s", path, errText(err), undo())
	}
	if err := syncFile(w); err != nil {
		return fmt.Errorf("write %s: %s%s", path, errText(err), undo())
	}
	if err := setModeAfter(f, o); err != nil {
		return fmt.Errorf("%w%s", err, undo())
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("write %s: %s%s", path, errText(err), undo())
	}
	return nil
}

// rewriteFile writes data over target, the existing regular file (was) a
// write to path changes, in place. It returns a note on what it could not
// keep.
func rewriteFile(ctx context.Context, path, target string, was fs.FileInfo, data []byte, o writeOpts) (string, error) {
	if pseudoPath(path) {
		return "", writePseudo(ctx, path, was, data, o)
	}
	// Opened by path, as the old open(O_CREAT|O_TRUNC) did, less the
	// truncation: the kernel checks that this user may write the file and,
	// on Linux, that it is not another user's in a sticky directory
	// (fs.protected_regular, which only an open with O_CREAT gets). For
	// reading too, if this user may, to keep what the write overwrites.
	flag, create := os.O_RDWR, 0
	if runtime.GOOS == "linux" || runtime.GOOS == "android" {
		create = os.O_CREATE
	}
	// Mode 0: should the file go away before the open, the empty file the
	// open makes in its place is told apart by that (madeByOpen), and
	// removed.
	f, st, err := openInPlace(ctx, path, flag|create, 0)
	if flag == os.O_RDWR && errors.Is(err, fs.ErrPermission) {
		flag = os.O_WRONLY // this user may write the file, not read it
		f, st, err = openInPlace(ctx, path, flag|create, 0)
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", movedErr(path)
	case err != nil && !errors.Is(err, syscall.EACCES) && (refusedInPlace(err) || errors.Is(err, syscall.EIO)):
		// (EACCES: this user may not write it, or fs.protected_regular
		// refused, which an open with O_TRUNC must not get around. EIO,
		// which a FUSE daemon gives for an error it does not map, only
		// here: a failed open changed nothing.)
		return truncWrite(ctx, path, was, data, o, err)
	case err != nil:
		return "", err
	}
	defer f.Close()
	if create != 0 && madeByOpen(was, st) {
		if now, err := os.Lstat(target); err == nil && os.SameFile(st, now) {
			os.Remove(target)
		}
		return "", movedErr(path)
	}
	if err := o.private.checkOpen(f); err != nil {
		return "", err
	}
	switch now, err := os.Lstat(target); {
	case err != nil || !os.SameFile(st, now):
		return "", movedErr(path)
	case isPseudo(f):
		return "", movedErr(path) // pseudoPath saw another file
	case o.expect != nil && !sameVersion(o.expect, st):
		return "", changedErr(path)
	}
	s, err := oldContent(f, path, flag == os.O_RDWR, st.Size(), data, o)
	if err != nil && refusedInPlace(err) {
		f.Close()
		return truncWrite(ctx, path, st, data, o, err)
	} else if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	narrowed, err := narrowMode(f, st, o)
	if err != nil {
		return "", err
	}
	if kept, err := rewrite(writerOf(f), path, data, s); err != nil {
		err = failedMode(f, st, narrowed, kept, err)
		if errors.Is(err, errUntouched) && refusedInPlace(err) {
			f.Close()
			return truncWrite(ctx, path, st, data, o, err)
		}
		return "", err
	}
	note := ""
	if o.setMode {
		if err := giveMode(f, o.perm); err != nil {
			return "", fmt.Errorf("wrote %s, but could not give it mode %s: %s", path, octal(o.perm), errText(err))
		}
	} else if err := keepMode(f, st); err != nil {
		note = "the write cleared its setuid or setgid bit, which could not be set again: " + errText(err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("write %s: %s", path, errText(err))
	}
	return note, nil
}

// openInPlace is rewriteFile's open (a variable for tests, which make it
// fail).
var openInPlace = openRegularCtx

// madeByOpen reports whether st, what rewriteFile's open (with O_CREAT and
// mode 0) returned for the existing file was, is instead an empty file the
// open made because was went away just before. os.SameFile cannot tell:
// file systems such as ext4 give a new file the inode number of one just
// removed. An empty file of mode 0000 stands in for was unless was was one
// too, and then either is as good as the other.
func madeByOpen(was, st fs.FileInfo) bool {
	empty := func(fi fs.FileInfo) bool { return fi.Size() == 0 && fi.Mode()&keptModeBits == 0 }
	return empty(st) && !(os.SameFile(was, st) && empty(was))
}

// refusedInPlace reports whether err, from opening a file to write it in
// place, reading its old content or the first write, is one with which a
// FUSE file system that only takes a file opened with O_TRUNC and written
// from the start refuses that (mountpoint-s3: EPERM, EBADF, EINVAL; rclone
// mount without a VFS cache: EPERM, ESPIPE). Not EIO, which they do not
// use for that: on a FUSE file system that writes in place (sshfs,
// gocryptfs, ntfs-3g) it is a failure, which O_TRUNC could leave short.
func refusedInPlace(err error) bool {
	for _, e := range []syscall.Errno{syscall.EPERM, syscall.EACCES, syscall.EBADF, syscall.ESPIPE, syscall.EINVAL, syscall.ENOTSUP, syscall.EOPNOTSUPP} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

// errNoTrunc: openTrunc does not open a file that is not on FUSE.
var errNoTrunc = errors.New("not on FUSE")

// truncWrite writes data to the file was that a write to path changes,
// which refused to be written in place (err) before any of it changed, if
// it is on FUSE: as the tools did before, opened with O_TRUNC (openTrunc)
// and written from the start at once. A failed write there can leave the
// file short. Elsewhere it returns err, before any check below could put
// another error in its place.
func truncWrite(ctx context.Context, path string, was fs.FileInfo, data []byte, o writeOpts, err error) (string, error) {
	if !mayTrunc(path, o.private) {
		return "", err
	}
	if o.expect != nil {
		if now, err := os.Stat(path); err != nil || !sameVersion(o.expect, now) {
			return "", changedErr(path)
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	// openTrunc gives the file a requested mode before O_TRUNC empties it
	// (truncMode), so that a file system that refuses the chmod refuses it
	// while the file is whole.
	f, terr := openTrunc(ctx, path, was, o)
	switch {
	case errors.Is(terr, errNoTrunc):
		return "", err
	case terr != nil:
		return "", terr
	}
	defer f.Close()
	cut := "; it was opened with O_TRUNC, as its file system takes no other write, so it may be left short"
	if _, err := f.Write(data); err != nil {
		return "", fmt.Errorf("write %s: %s%s", path, errText(err), cut)
	}
	note := ""
	if o.setMode {
		// Again: a write clears setuid and setgid, and truncMode may have
		// left the owner the write bit.
		if err := giveMode(f, o.perm); err != nil {
			return "", fmt.Errorf("wrote %s, but could not give it mode %s: %s", path, octal(o.perm), errText(err))
		}
	} else if err := keepMode(f, was); err != nil {
		// was: O_TRUNC cleared the bits as the file opened.
		note = "the write cleared its setuid or setgid bit, which could not be set again: " + errText(err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("write %s: %s%s", path, errText(err), cut)
	}
	return note, nil
}

// onFuse reports whether the open file f, or path if f is nil, is on a
// FUSE file system (a variable for tests).
var onFuse = isFuse

// truncMode gives the file st, which name leads to, a requested mode before
// openTrunc opens it with O_TRUNC, unless it has it: a file system that
// refuses the chmod (mountpoint-s3 does) refuses it before the file is
// emptied. A user other than root keeps the owner's write bit until the
// write is done (truncWrite), to be let open the file for it. Errors name
// path, not name.
func truncMode(path, name string, st fs.FileInfo, o writeOpts) error {
	if !o.setMode || runtime.GOOS == "windows" || st.Mode()&keptModeBits == o.perm {
		return nil
	}
	m := o.perm
	if os.Geteuid() != 0 {
		m |= 0o200
	}
	if st.Mode()&keptModeBits == m {
		return nil
	}
	if err := chmodName(name, m); err != nil {
		return pathErr(&fs.PathError{Op: "chmod", Path: path, Err: errCause(err)})
	}
	return nil
}

// chmodName is truncMode's chmod (a variable for tests, which make it fail).
var chmodName = os.Chmod

// saved is what rewrite needs to put a file's old content back: its old
// size, and its old content from the start, as far as the write overwrites
// it and, unless that is too much, what the write cuts off.
type saved struct {
	size  int64
	old   []byte
	known bool // old was read (a file this user may only write has none)
}

// oldContent keeps what writing data over f, whose old size is size, will
// overwrite, to put it back if the write fails. For edit_file that is the
// content the edit was made on, once f is seen to still hold it.
func oldContent(f *os.File, path string, readable bool, size int64, data []byte, o writeOpts) (saved, error) {
	s := saved{size: size}
	if o.expect != nil {
		if readable {
			same, err := sameContent(readerOf(f), o.orig)
			if err != nil {
				return s, fmt.Errorf("read %s: %w", path, errCause(err))
			}
			if !same {
				return s, changedErr(path)
			}
		}
		s.old, s.known = o.orig, true
		return s, nil
	}
	if !readable {
		return s, nil
	}
	n := min(size, int64(len(data)))
	if size-n <= maxEditSize {
		n = size // what shorter content cuts off too, unless that is too much
	}
	s.old = make([]byte, n)
	if _, err := readerOf(f).ReadAt(s.old, 0); errors.Is(err, io.EOF) {
		return s, fmt.Errorf("%s changed during the write, so nothing was written: retry", path)
	} else if err != nil {
		return s, fmt.Errorf("read %s: %w", path, errCause(err))
	}
	s.known = true
	return s, nil
}

// readerOf returns what oldContent reads f with (a variable for tests,
// which make reads fail).
var readerOf = func(f *os.File) io.ReaderAt { return f }

// sameContent reports whether f holds exactly want.
func sameContent(f io.ReaderAt, want []byte) (bool, error) {
	buf := make([]byte, 64<<10)
	for off := 0; ; {
		n, err := f.ReadAt(buf, int64(off))
		if off+n > len(want) || !bytes.Equal(buf[:n], want[off:off+n]) {
			return false, nil
		}
		off += n
		switch {
		case errors.Is(err, io.EOF):
			return off == len(want), nil
		case err != nil:
			return false, err
		}
	}
}

// fileWriter is what rewrite needs of an open file. Its WriteAt counts
// what a write that fails part way wrote, which rewrite needs to know how
// much old content it overwrote: os.File's WriteAt returns 0 then.
type fileWriter interface {
	WriteAt(b []byte, off int64) (int, error)
	Truncate(size int64) error
	Sync() error
}

// seekWriter is the fileWriter of an open file: WriteAt seeks and writes,
// and os.File's Write counts what a failed write wrote.
type seekWriter struct{ *os.File }

func (w seekWriter) WriteAt(b []byte, off int64) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	if _, err := w.Seek(off, io.SeekStart); err != nil {
		return 0, err
	}
	return w.Write(b)
}

// writerOf returns the fileWriter that writes f (a variable for tests,
// which make writes fail).
var writerOf = func(f *os.File) fileWriter { return seekWriter{f} }

// rewrite makes data the content of w, a file whose old content s
// describes, and syncs it. A failed write says what became of the old
// content: not changed, put back, or possibly damaged; kept reports that
// the file holds its old content.
func rewrite(w fileWriter, path string, data []byte, s saved) (kept bool, err error) {
	n := int64(len(data))
	grown := n > s.size
	if grown {
		// Past the old end first: this takes the new space, so a full
		// disk, quota or file size limit fails here, before any old byte
		// changes.
		if k, err := w.WriteAt(data[s.size:], s.size); err != nil {
			return notChanged(w, path, s.size, k > 0, err)
		}
	}
	// done is how much of the old content, from the start, the write
	// changed: what it overwrote, or all of it once the file is cut.
	var done int64
	err = func() error {
		k, err := w.WriteAt(data[:min(n, s.size)], 0)
		done = int64(k)
		if err != nil {
			return err
		}
		if n < s.size {
			if err := w.Truncate(n); err != nil {
				return err
			}
			done = s.size
		}
		return syncFile(w)
	}()
	switch {
	case err == nil:
		return false, nil
	case done == 0:
		return notChanged(w, path, s.size, grown, err)
	}
	why := ""
	switch {
	case !s.known:
		why = "it could not be read beforehand"
	case int64(len(s.old)) < done:
		why = "the part cut off was too large to keep"
	default:
		perr := putBack(w, s, done)
		if perr == nil {
			return true, fmt.Errorf("write %s: %s; the old content was put back", path, errText(err))
		}
		why = errText(perr)
	}
	return false, fmt.Errorf("write %s: %s; the old content could not be put back (%s): the file may be damaged", path, errText(err), why)
}

// errUnchanged is in the error of a write that failed before any old byte
// changed; errUntouched, which is errUnchanged too, if it wrote nothing at
// all, not even past the old end. Only a write that wrote nothing is one a
// file system refused to make in place (see rewriteFile).
var (
	errUnchanged = errors.New("the file was not changed")
	errUntouched = fmt.Errorf("%w", errUnchanged)
)

// notChanged reports a write that failed before any old byte changed,
// after cutting off what it wrote past the old end (grown).
func notChanged(w fileWriter, path string, size int64, grown bool, err error) (kept bool, _ error) {
	why := errUntouched
	if grown {
		if terr := w.Truncate(size); terr != nil {
			return false, fmt.Errorf("write %s: %s; cutting off what was written past its old end failed (%s): the old content is followed by part of the new", path, errText(err), errText(terr))
		}
		why = errUnchanged
	}
	return true, fmt.Errorf("write %s: %w; %w", path, errCause(err), why)
}

// putBack writes the first done bytes of the old content s back over w,
// and cuts w to its old size.
func putBack(w fileWriter, s saved, done int64) error {
	if _, err := w.WriteAt(s.old[:done], 0); err != nil {
		return err
	}
	if err := w.Truncate(s.size); err != nil {
		return err
	}
	return syncFile(w)
}

// syncFile syncs w. A file system that cannot sync (EINVAL) has nothing to
// do.
func syncFile(w fileWriter) error {
	if err := w.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) {
		return err
	}
	return nil
}

// keepMode sets the setuid and setgid bits the open file f had (was)
// again, if a write cleared them: a write by a user other than root does.
// The other bits stay as they are now.
func keepMode(f *os.File, was fs.FileInfo) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	now, err := f.Stat()
	if err != nil {
		return err
	}
	lost := was.Mode() &^ now.Mode() & (fs.ModeSetuid | fs.ModeSetgid)
	if lost == 0 {
		return nil
	}
	return f.Chmod(now.Mode()&keptModeBits | lost)
}

// narrowMode gives f, the file st about to be written with a requested
// mode, what both its mode and the requested one allow, less setuid and
// setgid, so that while the content changes no one either mode leaves out
// can open it (one who has it open already still reads it). It reports
// whether it changed the mode. On Windows a mode is only the read-only
// flag, set afterwards.
func narrowMode(f *os.File, st fs.FileInfo, o writeOpts) (bool, error) {
	if !o.setMode || runtime.GOOS == "windows" || st.Mode()&keptModeBits == o.perm {
		return false, nil
	}
	if err := f.Chmod(st.Mode().Perm() & o.perm.Perm()); err != nil {
		return false, pathErr(err)
	}
	return true, nil
}

// giveMode gives f the mode m, unless it has it.
func giveMode(f *os.File, m fs.FileMode) error {
	if now, err := f.Stat(); err == nil && now.Mode()&keptModeBits == m && runtime.GOOS != "windows" {
		return nil
	}
	return f.Chmod(m)
}

// failedMode sets the mode of f, the file st, after the write err failed:
// its old mode again if it holds its old content (kept), else the
// narrower one it was written with (narrowed) stays. It adds that to err.
func failedMode(f *os.File, st fs.FileInfo, narrowed, kept bool, err error) error {
	switch {
	case kept && narrowed:
		if cerr := f.Chmod(st.Mode() & keptModeBits); cerr != nil {
			return fmt.Errorf("%w; setting its mode back to %s failed (%s)", err, octal(st.Mode()), errText(cerr))
		}
	case kept:
		if cerr := keepMode(f, st); cerr != nil {
			return fmt.Errorf("%w; the write cleared its setuid or setgid bit, which could not be set again (%s)", err, errText(cerr))
		}
	case narrowed:
		if now, serr := f.Stat(); serr == nil {
			return fmt.Errorf("%w; it was left with mode %s", err, octal(now.Mode()))
		}
	}
	return err
}

// octal writes a mode as chmod takes it, such as 0644 or 4755.
func octal(m fs.FileMode) string {
	return fmt.Sprintf("%04o", m.Perm()|setBits(m))
}

// pseudoOpening is called before writePseudo opens path (a variable for
// tests, which change a symlink along it there).
var pseudoOpening = func(string) {}

// writePseudo writes data to the file of a pseudo file system such as
// /proc or /sys (was) that a write to path changes, as the tools always
// did: opened by path once, with O_TRUNC, which some act on (ftrace's
// filters, kprobe_events and trace are reset by it, not by a truncate),
// and written at once. There is no content to keep or put back. Nothing
// else opens it for writing: some such files take one writer at a time
// (the IMA policy), and some act when a writer closes them. With private
// state the file is checked before that open (see openPseudo).
func writePseudo(ctx context.Context, path string, was fs.FileInfo, data []byte, o writeOpts) error {
	if o.expect != nil {
		if now, err := os.Stat(path); err != nil || !sameVersion(o.expect, now) {
			return changedErr(path)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	pseudoOpening(path)
	var f *os.File
	var st fs.FileInfo
	var err error
	if len(o.private) > 0 {
		// O_TRUNC acts as the file opens, before checkOpen below.
		f, st, err = o.private.openPseudo(path, was)
	} else {
		f, st, err = openRegularCtx(ctx, path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	switch {
	case !isPseudo(f):
		// path changed after pseudoPath looked, and O_TRUNC hit the
		// file it leads to now.
		return fmt.Errorf("%s was replaced during the write, so nothing was written, but the file it leads to now was opened with O_TRUNC: it may have been emptied", path)
	case !os.SameFile(was, st):
		return movedErr(path)
	}
	if err := o.private.checkOpen(f); err != nil {
		return err
	}
	if err := setModeBefore(f, o); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("write %s: %s", path, errText(err))
	}
	if err := setModeAfter(f, o); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("write %s: %s", path, errText(err))
	}
	return nil
}

// appendFile adds data to the end of path, a regular file or a new one.
// It opens path as the tools always did, and the kernel follows a symlink
// there or refuses to. What a failed append added stays, since other
// programs may append to the file too: the error says how much it was.
//
// With private state the file can turn out to be in gomcp's state
// (checkOpen), where no new file may stay: a new one is made as saveFile
// makes one, and the open of one that exists makes none, or one of mode 0
// that it removes (see madeByOpen and rewriteFile).
func appendFile(ctx context.Context, path, target string, data []byte, o writeOpts) error {
	flag, perm := os.O_WRONLY|os.O_CREATE|os.O_APPEND, o.perm
	var was fs.FileInfo
	if len(o.private) > 0 {
		st, err := os.Lstat(target)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return createFile(ctx, path, target, data, o)
		case err == nil:
			was, perm = st, 0
			if runtime.GOOS != "linux" && runtime.GOOS != "android" {
				flag &^= os.O_CREATE
			}
		}
	}
	f, st, err := openRegularCtx(ctx, path, flag, perm)
	switch {
	case was != nil && errors.Is(err, fs.ErrNotExist):
		return movedErr(path)
	case err != nil:
		return err
	}
	defer f.Close()
	if was != nil && madeByOpen(was, st) {
		if now, err := os.Lstat(target); err == nil && os.SameFile(st, now) {
			os.Remove(target)
		}
		return movedErr(path)
	}
	if err := o.private.checkOpen(f); err != nil {
		return err
	}
	if now, err := os.Lstat(target); err != nil || !os.SameFile(st, now) {
		return movedErr(path)
	}
	if err := setModeBefore(f, o); err != nil {
		return err
	}
	if n, err := f.Write(data); err != nil {
		added := "nothing was appended"
		if n > 0 {
			added = fmt.Sprintf("the first %d of the %d bytes were appended, and stay", n, len(data))
		}
		return fmt.Errorf("append to %s: %s; %s", path, errText(err), added)
	}
	if err := setModeAfter(f, o); err != nil {
		return fmt.Errorf("appended %d bytes to %s, but could not give it mode %s: %s", len(data), path, octal(o.perm), errText(err))
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("append to %s: %s, after all %d bytes were written: some may not have been stored", path, errText(err), len(data))
	}
	return nil
}

// setModeBefore gives the open file a requested mode before the new
// content goes in, so that no one the mode leaves out can open it then.
func setModeBefore(f *os.File, o writeOpts) error {
	if !o.setMode || runtime.GOOS == "windows" {
		return nil
	}
	if err := f.Chmod(o.perm); err != nil {
		return pathErr(err)
	}
	return nil
}

// setModeAfter sets a requested mode once the content is written: on
// Windows, where a mode is only the read-only flag, and again for setuid
// and setgid, which a write by a user other than root clears.
func setModeAfter(f *os.File, o writeOpts) error {
	if !o.setMode || (runtime.GOOS != "windows" && o.perm&(fs.ModeSetuid|fs.ModeSetgid) == 0) {
		return nil
	}
	if err := f.Chmod(o.perm); err != nil {
		return pathErr(err)
	}
	return nil
}

// sameVersion reports whether now is still the version of the file that
// was: the same file, with the same size and modification time.
func sameVersion(was, now fs.FileInfo) bool {
	return os.SameFile(was, now) && was.Size() == now.Size() && was.ModTime().Equal(now.ModTime())
}

func changedErr(path string) error {
	return fmt.Errorf("%s changed after it was read, so nothing was written: read it again and retry", path)
}

// movedErr: path no longer leads to the file that was checked.
func movedErr(path string) error {
	return fmt.Errorf("%s was replaced or moved during the write, so nothing was written: retry", path)
}

// errText is err's message without the file name in it, which the
// message around it already has.
func errText(err error) string {
	return errCause(err).Error()
}

// errCause is err without the file name around it (see errText).
func errCause(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}
