package tools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// foldCase: names on Windows and macOS file systems ignore case (by
// default), so gomcp's state is compared without it there.
var foldCase = runtime.GOOS == "windows" || runtime.GOOS == "darwin"

// privateState is gomcp's own state, which the file tools and wait_for
// keep out of on a server without bash: the data directory, with the job
// records and terminal logs of every gomcp that shares it, and the SQLite
// audit database. They hold the commands, typed text and output that
// audit_log withholds there (see auditDetails). nil limits nothing.
type privateState []privatePath

type privatePath struct {
	path  string      // absolute, symlinks resolved (see resolve)
	name  string      // its last element
	info  os.FileInfo // nil while it does not exist
	final string      // Windows: the path Windows gives for the directory open (see within)
}

// private returns the state the file tools keep out of: none with bash or
// Config.AuditLogDetails, else Config.DataDir and Config.PrivatePaths.
// They are looked up on each call, so one created since counts too.
func (r *registry) private() privateState {
	if r.auditDetails() {
		return nil
	}
	paths := append([]string{r.cfg.DataDir}, r.cfg.PrivatePaths...)
	if r.cfg.DataDir != "" {
		// The SQLite audit database gomcp keeps there by default is
		// compared by identity too: a hard link, or /dev/fd/N on macOS,
		// is another name for it. The jobs and sessions directories
		// can also appear under other names through bind mounts.
		db := filepath.Join(r.cfg.DataDir, "audit.db")
		paths = append(paths, filepath.Join(r.cfg.DataDir, "jobs"), filepath.Join(r.cfg.DataDir, "sessions"), db, db+"-wal", db+"-shm", db+"-journal")
	}
	var p privateState
	for _, path := range paths {
		if path == "" {
			continue
		}
		// A relative one is relative to the working directory, as gomcp
		// uses it, not to the home directory like the tools' paths.
		abs, err := filepath.Abs(path)
		if err != nil {
			continue
		}
		pp := privatePath{path: resolve(abs)}
		pp.name = filepath.Base(pp.path)
		if st, err := os.Stat(pp.path); err == nil {
			pp.info = st
		}
		if runtime.GOOS == "windows" && pp.info != nil && pp.info.IsDir() {
			if f, err := os.Open(pp.path); err == nil {
				// os.Stat can defer loading the file ID until SameFile.
				// Snapshot the directory identity while its handle is open.
				if info, err := f.Stat(); err == nil {
					pp.info = info
				}
				pp.final, _ = openedPath(f)
				f.Close()
			}
		}
		p = append(p, pp)
	}
	return p
}

// toolPath is filePath for the file tools: on a server without bash it
// also refuses gomcp's private state.
func (r *registry) toolPath(ctx context.Context, p string) (string, error) {
	path, err := filePathIn(r.dir(ctx), p)
	if err != nil {
		return "", err
	}
	if err := r.private().check(path); err != nil {
		return "", err
	}
	return path, nil
}

// check refuses path if it is, or lies in, gomcp's private state, also by
// another name: through a symlink (followed as far as the path exists), a
// Windows junction or a bind mount. It refuses the paths that open a file
// by number (see numbered) as well. A link along path can change before
// the tool opens it, so the tools check the open file too (checkOpen).
func (p privateState) check(path string) error {
	if len(p) == 0 {
		return nil
	}
	q := resolve(path)
	if filepath.Separator == '/' && (numbered(path) || numbered(q)) {
		return fmt.Errorf("%s opens a file by its descriptor or inode number: on a server without bash the file "+
			"tools keep out of such paths, which can lead to gomcp's private state (its data directory or audit "+
			"database) by another name; the operator can allow them with --audit-log-details", path)
	}
	if p.holds(q) {
		return privateErr(path)
	}
	checked(path)
	return nil
}

// checked is called with each path check lets through (a variable for
// tests, which change a symlink along it there).
var checked = func(string) {}

// holds reports whether q, a path with its links resolved, is or lies in
// one of the private paths: by name, or as the same file (a bind mount, or
// another name for a directory above it).
func (p privateState) holds(q string) bool {
	for {
		st, err := os.Stat(q)
		for _, s := range p {
			if samePath(q, s.path) || err == nil && s.info != nil && os.SameFile(st, s.info) {
				return true
			}
		}
		parent := filepath.Dir(q)
		if parent == q {
			return false
		}
		q = parent
	}
}

var errUnverifiedPath = errors.New("cannot verify opened path")

// A variable so tests can simulate a failed FreeBSD lookup on other systems.
var privateOpenedPath = func(f *os.File) (string, error) {
	real, ok := openedPath(f)
	return verifiedOpenedPath(f.Name(), real, ok, runtime.GOOS == "freebsd")
}

func verifiedOpenedPath(name, real string, ok, required bool) (string, error) {
	if ok && filepath.IsAbs(real) {
		return real, nil
	}
	if required {
		return "", fmt.Errorf("%w for %s against private state", errUnverifiedPath, filepath.Clean(name))
	}
	return "", nil
}

// checkOpen refuses f, a file or directory a tool has just opened by the
// name check let through, if it is gomcp's private state or lies in it: a
// symlink along the name can have changed in between. It compares the
// open file with the private paths, and checks the path the system gives
// for it (on Linux, macOS, FreeBSD and Windows), which finds a file inside the data
// directory as well.
func (p privateState) checkOpen(f *os.File) error { return p.checkOpenIn(f, nil) }

// checkOpenIn is checkOpen for a walk, which opens many files in the few
// directories it checked: cleared holds the paths the system gave for those.
// A file or directory in one of them is compared by itself only, as the
// directories above it were checked already. A directory it lets through
// is added.
func (p privateState) checkOpenIn(f *os.File, cleared map[string]bool) error {
	if len(p) == 0 {
		return nil
	}
	st, err := f.Stat()
	if err != nil {
		return err
	}
	name := filepath.Clean(f.Name()) // dir/. for a directory a walk opened
	for _, s := range p {
		if s.info != nil && os.SameFile(st, s.info) {
			return privateErr(name)
		}
	}
	real, err := privateOpenedPath(f)
	if err != nil || real == "" {
		return err
	}
	if cleared[filepath.Dir(real)] {
		for _, s := range p {
			if samePath(real, s.path) {
				return privateErr(name)
			}
		}
	} else if p.within(real) {
		return privateErr(name)
	}
	if cleared != nil && st.IsDir() {
		cleared[real] = true
	}
	return nil
}

// within reports whether real, the path the system gives for an open file,
// is or lies in one of the private paths. On Windows that path is the same
// whatever name the file was opened by (junctions, symlinks and subst drives
// resolved), and NTFS has no hard links to directories, so it is compared
// by name with the path Windows gives for each private directory: this
// spares opening each directory above it, for each file a search opens.
// Elsewhere, where a bind mount shows a directory by another name, it is
// checked as check does (see holds).
func (p privateState) within(real string) bool {
	if runtime.GOOS != "windows" {
		return p.holds(real)
	}
	for _, s := range p {
		if s.info != nil && s.info.IsDir() && s.final == "" {
			return p.holds(real) // no path from Windows to compare with
		}
	}
	for _, s := range p {
		for _, dir := range []string{s.path, s.final} {
			if dir != "" && (samePath(real, dir) || len(real) > len(dir) && samePath(real[:len(dir)], dir) &&
				(os.IsPathSeparator(real[len(dir)]) || os.IsPathSeparator(dir[len(dir)-1]))) {
				return true
			}
		}
	}
	return false
}

// mkdirAll is os.MkdirAll for write_file. On a server without bash it
// makes each missing directory in the one above it, opened and checked
// first (see checkOpen): a symlink along dir that changes after the check
// of the path cannot have it make directories in gomcp's state.
func (p privateState) mkdirAll(dir string, perm fs.FileMode) error {
	have, missing := dir, []string(nil)
	for len(p) > 0 {
		if _, err := os.Stat(have); err == nil {
			break
		}
		parent := filepath.Dir(have)
		if parent == have {
			missing = nil // nothing of it exists: MkdirAll says why
			break
		}
		missing = append([]string{filepath.Base(have)}, missing...)
		have = parent
	}
	if len(missing) == 0 {
		return pathErr(os.MkdirAll(dir, perm))
	}
	r, err := os.OpenRoot(have)
	if err != nil {
		return pathErr(err)
	}
	for _, name := range missing {
		have = filepath.Join(have, name)
		err := p.checkRoot(r)
		if err == nil {
			if err = r.Mkdir(name, perm); errors.Is(err, fs.ErrExist) {
				err = nil // made in the meantime: checked below
			}
		}
		var sub *os.Root
		if err == nil {
			sub, err = rootOpenRoot(r, name)
			if err != nil && filterReparse(err, have) {
				// Checked before a directory is made in it, as above.
				sub, err = os.OpenRoot(have)
			}
		}
		r.Close()
		var pe *fs.PathError
		if errors.As(err, &pe) {
			pe.Op, pe.Path = "mkdir", have
		}
		if err != nil {
			return pathErr(err)
		}
		r = sub
	}
	r.Close()
	return nil
}

// rootOpenRoot is os.Root's OpenRoot (a variable for tests, which make it
// fail as Windows does for a directory a filter driver presents: see
// filterReparse).
var rootOpenRoot = (*os.Root).OpenRoot

// checkRoot is checkOpen for the directory r.
func (p privateState) checkRoot(r *os.Root) error {
	f, err := r.Open(".")
	if err != nil {
		return err
	}
	defer f.Close()
	return p.checkOpen(f)
}

func privateErr(path string) error {
	return fmt.Errorf("%s is gomcp's private state (its data directory or audit database): on a server "+
		"without bash the file tools keep out of it, since it holds the commands, typed text and output "+
		"that audit_log withholds; the operator can allow it with --audit-log-details, or give this "+
		"server a --data-dir (and audit database) of its own", path)
}

// skip reports whether a walk or a listing leaves out the entry d at path:
// one of the private paths itself, or a directory of files by number (see
// numbered). A directory is compared by identity whatever its name: a bind
// mount shows one by another name. Windows has none (a junction is no
// directory to a walk), so there, as for a file, only an entry of the same
// name is compared: the tools check a file they open (checkOpen).
func (p privateState) skip(path string, d fs.DirEntry) bool {
	if len(p) == 0 {
		return false
	}
	name := d.Name()
	numberedDir := samePath(name, "fd") || samePath(name, "map_files") || samePath(name, ".vol")
	if numberedDir && filepath.Separator == '/' && numbered(path) {
		return true
	}
	anyName := d.IsDir() && runtime.GOOS != "windows"
	var st os.FileInfo
	for _, s := range p {
		if s.info == nil || !anyName && !samePath(name, s.name) {
			continue
		}
		if st == nil {
			var err error
			if st, err = os.Lstat(path); err != nil {
				return false
			}
		}
		if os.SameFile(st, s.info) {
			return true
		}
	}
	return false
}

// numbered reports whether path (with / separators) goes through a
// directory whose entries open files by number instead of by name: the
// descriptors of a process in /proc/<pid>/fd, /proc/<pid>/task/<tid>/fd
// and map_files on Linux, /dev/fd, and /.vol/<volume>/<inode> on macOS.
// The path does not name what they open, gomcp's state among it: on macOS
// /dev/fd/N is no symlink to resolve, and on Linux N can lead to another
// file by the time it is opened. A /proc or /dev further along the path is
// one reached through /proc/<pid>/root or cwd. Names are compared as the
// file system does (/Dev/fd on macOS).
func numbered(path string) bool {
	c := strings.Split(path, "/")
	if len(c) > 1 && c[0] == "" && samePath(c[1], ".vol") {
		return true
	}
	fds := func(name string) bool { return samePath(name, "fd") || samePath(name, "map_files") }
	for i := range c {
		switch {
		case samePath(c[i], "dev") && i+1 < len(c) && samePath(c[i+1], "fd"):
			return true
		case !samePath(c[i], "proc"):
		case i+2 < len(c) && fds(c[i+2]):
			return true
		case i+4 < len(c) && samePath(c[i+2], "task") && fds(c[i+4]):
			return true
		}
	}
	return false
}

// samePath compares two paths or names as the file system does.
func samePath(a, b string) bool {
	return a == b || foldCase && strings.EqualFold(a, b)
}

// resolve returns the absolute path with the symlinks along it resolved as
// far as it exists: the longest part that exists is resolved with
// filepath.EvalSymlinks, the rest is kept as it is. A symlink to a path
// that does not exist (yet) is followed too, and so are Windows junctions
// (see junction).
func resolve(path string) string {
	path = filepath.Clean(path)
	for hops := 0; ; hops++ {
		have, rest := path, ""
		for {
			if _, err := os.Lstat(have); err == nil {
				break
			}
			dir := filepath.Dir(have)
			if dir == have {
				return path // none of it exists
			}
			rest = filepath.Join(filepath.Base(have), rest)
			have = dir
		}
		if real, err := filepath.EvalSymlinks(have); err == nil {
			path = filepath.Join(real, rest)
			if t, ok := junction(path); ok && hops < 40 {
				path = t
				continue
			}
			return path
		}
		// have exists, so its directory resolves; have itself does not: a
		// symlink to a path that does not exist, or a name EvalSymlinks
		// cannot take (a Windows stream such as file::$DATA).
		dir, err := filepath.EvalSymlinks(filepath.Dir(have))
		if err != nil {
			return filepath.Join(have, rest)
		}
		t, err := os.Readlink(have)
		if err != nil || hops == 40 {
			path = filepath.Join(dir, filepath.Base(have), rest)
			if t, ok := junction(path); ok && hops < 40 {
				path = t
				continue
			}
			return path
		}
		switch {
		case filepath.IsAbs(t):
		case filepath.VolumeName(t) == "" && t != "" && os.IsPathSeparator(t[0]):
			t = filepath.VolumeName(dir) + t // \dir\file (Windows): on the link's drive
		default:
			t = filepath.Join(dir, t)
		}
		path = filepath.Join(t, rest)
	}
}

// junction returns path with the first Windows junction (mount point)
// along it replaced by the junction's target. filepath.EvalSymlinks does
// not follow junctions: Lstat shows them as irregular files, not as
// symlinks. One that leads off the local drives (to \\?\pipe\, or to a
// volume by its GUID) is not followed.
func junction(path string) (string, bool) {
	if runtime.GOOS != "windows" {
		return "", false
	}
	vol := filepath.VolumeName(path)
	if vol == "" {
		return "", false
	}
	parts := strings.Split(strings.Trim(path[len(vol):], `\`), `\`)
	cur := vol + `\`
	for i, part := range parts {
		if part == "" {
			continue
		}
		cur = filepath.Join(cur, part)
		st, err := os.Lstat(cur)
		if err != nil {
			return "", false
		}
		if st.Mode()&fs.ModeIrregular == 0 {
			continue
		}
		t, err := os.Readlink(cur)
		switch {
		case err != nil:
			continue // another kind of reparse point
		case !filepath.IsAbs(t) || checkLocalPath(t) != nil:
			return "", false
		}
		return filepath.Join(append([]string{t}, parts[i+1:]...)...), true
	}
	return "", false
}
