package tools

import (
	"context"
	"fmt"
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
	path string      // absolute, symlinks resolved (see resolve)
	name string      // its last element
	info os.FileInfo // nil while it does not exist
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
		// is another name for it.
		db := filepath.Join(r.cfg.DataDir, "audit.db")
		paths = append(paths, db, db+"-wal", db+"-shm", db+"-journal")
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
// by number (see numbered) as well.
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
	for {
		st, err := os.Stat(q)
		for _, s := range p {
			if samePath(q, s.path) || err == nil && s.info != nil && os.SameFile(st, s.info) {
				return fmt.Errorf("%s is gomcp's private state (its data directory or audit database): on a server "+
					"without bash the file tools keep out of it, since it holds the commands, typed text and output "+
					"that audit_log withholds; the operator can allow it with --audit-log-details, or give this "+
					"server a --data-dir (and audit database) of its own", path)
			}
		}
		parent := filepath.Dir(q)
		if parent == q {
			return nil
		}
		q = parent
	}
}

// skip reports whether a walk or a listing leaves out the entry name at
// path: one of the private paths itself, or a directory of files by number
// (see numbered). Walks do not follow symlinks, so only an entry of the
// same name can be a private path.
func (p privateState) skip(path, name string) bool {
	if len(p) == 0 {
		return false
	}
	numberedDir := samePath(name, "fd") || samePath(name, "map_files") || samePath(name, ".vol")
	if numberedDir && filepath.Separator == '/' && numbered(path) {
		return true
	}
	for _, s := range p {
		if s.info == nil || !samePath(name, s.name) {
			continue
		}
		if st, err := os.Lstat(path); err == nil && os.SameFile(st, s.info) {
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
// that does not exist (yet) is followed too.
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
			return filepath.Join(real, rest)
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
			return filepath.Join(dir, filepath.Base(have), rest)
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
