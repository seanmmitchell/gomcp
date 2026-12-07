package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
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

// keptModeBits are the mode bits a written file keeps.
const keptModeBits = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky

// pathLocks serialise write_file and edit_file calls on one file (picked
// by a hash of its path), so two edits through this server cannot lose one.
// Each is a channel, so that a call waiting for one can be cancelled.
var pathLocks = func() (l [64]chan struct{}) {
	for i := range l {
		l[i] = make(chan struct{}, 1)
	}
	return l
}()

// lockPath waits for the lock of path, or until ctx is done.
func lockPath(ctx context.Context, path string) (unlock func(), err error) {
	h := fnv.New32a()
	h.Write([]byte(strings.ToLower(path)))
	l := pathLocks[h.Sum32()%uint32(len(pathLocks))]
	select {
	case l <- struct{}{}:
		return func() { <-l }, nil
	case <-ctx.Done():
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
		real, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return "", "", pathErr(err)
		}
		target = filepath.Join(real, base)
	}
	return target, raw, checkLocalPath(target)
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
// returns the open file's stat with the error.
func openRegular(path string, flag int, perm fs.FileMode) (*os.File, fs.FileInfo, error) {
	f, err := os.OpenFile(path, flag|openNonblock, perm)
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

// errTooLarge: readRegular found the file over its size limit.
var errTooLarge = errors.New("file too large")

// readRegular reads the regular file at path (opened with flag added to
// O_RDONLY), of at most max bytes. The stat it returns is of the open file
// the content came from.
func readRegular(path string, flag int, max int64) ([]byte, fs.FileInfo, error) {
	f, st, err := openRegular(path, os.O_RDONLY|flag, 0)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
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
	perm    fs.FileMode // the mode of a new file (less the umask)
	setMode bool        // give the file exactly perm, new or not
	expect  fs.FileInfo // edit_file: the version of the file the edit was made on
	orig    []byte      // and its content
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
	f, st, err := openRegular(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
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
	f, st, err := openRegular(path, flag|create, 0)
	if flag == os.O_RDWR && errors.Is(err, fs.ErrPermission) {
		flag = os.O_WRONLY // this user may write the file, not read it
		f, st, err = openRegular(path, flag|create, 0)
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "", movedErr(path)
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
	switch now, err := os.Lstat(target); {
	case err != nil || !os.SameFile(st, now):
		return "", movedErr(path)
	case isPseudo(f):
		return "", movedErr(path) // pseudoPath saw another file
	case o.expect != nil && !sameVersion(o.expect, st):
		return "", changedErr(path)
	}
	s, err := oldContent(f, path, flag == os.O_RDWR, st.Size(), data, o)
	if err != nil {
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
		return "", failedMode(f, st, narrowed, kept, err)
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
			same, err := sameContent(f, o.orig)
			if err != nil {
				return s, fmt.Errorf("read %s: %s", path, errText(err))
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
	if _, err := f.ReadAt(s.old, 0); errors.Is(err, io.EOF) {
		return s, fmt.Errorf("%s changed during the write, so nothing was written: retry", path)
	} else if err != nil {
		return s, fmt.Errorf("read %s: %s", path, errText(err))
	}
	s.known = true
	return s, nil
}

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
		if _, err := w.WriteAt(data[s.size:], s.size); err != nil {
			return notChanged(w, path, s.size, grown, err)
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

// notChanged reports a write that failed before any old byte changed,
// after cutting off what it wrote past the old end (grown).
func notChanged(w fileWriter, path string, size int64, grown bool, err error) (kept bool, _ error) {
	if grown {
		if terr := w.Truncate(size); terr != nil {
			return false, fmt.Errorf("write %s: %s; cutting off what was written past its old end failed (%s): the old content is followed by part of the new", path, errText(err), errText(terr))
		}
	}
	return true, fmt.Errorf("write %s: %s; the file was not changed", path, errText(err))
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

// writePseudo writes data to the file of a pseudo file system such as
// /proc or /sys (was) that a write to path changes, as the tools always
// did: opened by path once, with O_TRUNC, which some act on (ftrace's
// filters, kprobe_events and trace are reset by it, not by a truncate),
// and written at once. There is no content to keep or put back. Nothing
// else opens it for writing: some such files take one writer at a time
// (the IMA policy), and some act when a writer closes them.
func writePseudo(ctx context.Context, path string, was fs.FileInfo, data []byte, o writeOpts) error {
	if o.expect != nil {
		if now, err := os.Stat(path); err != nil || !sameVersion(o.expect, now) {
			return changedErr(path)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	f, st, err := openRegular(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0)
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
func appendFile(path string, data []byte, o writeOpts) error {
	f, _, err := openRegular(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, o.perm)
	if err != nil {
		return err
	}
	defer f.Close()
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
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}
