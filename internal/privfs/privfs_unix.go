//go:build unix

package privfs

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

const oNoFollow = syscall.O_NOFOLLOW

// checkPrivate refuses a file or directory that the effective user does
// not own, or that has any of the permission bits in deny; fix is the
// chmod that removes them.
func checkPrivate(path string, fi fs.FileInfo, deny fs.FileMode, fix string) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("%s: cannot tell its owner", path)
	}
	if uid := os.Geteuid(); int(st.Uid) != uid {
		return fmt.Errorf("%s is owned by uid %d, not by uid %d that gomcp runs as: run gomcp as uid %d, or use another path",
			path, st.Uid, uid, st.Uid)
	}
	if perm := fi.Mode().Perm(); perm&deny != 0 {
		return fmt.Errorf("%s is open to other users (mode %04o): %s %s", path, perm, fix, path)
	}
	return nil
}

// checkParents refuses dir when a directory above it could be changed by
// another user, who could then rename dir away and put their own in its
// place after the checks: a directory owned by neither root nor the
// effective user, or one that others can write and that has no sticky bit
// (/tmp has one). A group-writable one is fine when its group is the
// user's own (umask 002 with a group per user) and, on Linux, it has no
// ACL, which could let other users write it; else it is refused too. Like
// sshd's StrictModes, the walk stops at the home directory, so the system
// directories above it (on Android, say) do not matter. Both the path as
// given and the one its symlinks resolve to are walked, and so are the
// directories on the way that hold symlinks or that a ".." leaves (see
// resolve), with the directories above them: every directory that the
// resolution passes through is one of these or above one. For one that is
// the home directory or above it, only that directory is checked.
func checkParents(dir string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	var homes []string
	if h, err := os.UserHomeDir(); err == nil && filepath.IsAbs(h) {
		homes = append(homes, filepath.Clean(h))
		if r, err := filepath.EvalSymlinks(h); err == nil {
			homes = append(homes, r)
		}
	}
	uid, gid := os.Geteuid(), os.Getegid()
	r, linkDirs, err := resolve(abs, uid)
	if err != nil {
		return err
	}
	paths := parents(abs, homes)
	if r != abs {
		paths = append(paths, parents(r, homes)...)
	}
	for _, d := range linkDirs {
		paths = append(paths, d)
		if !slices.ContainsFunc(homes, func(h string) bool { return holds(d, h) }) {
			paths = append(paths, parents(d, homes)...)
		}
	}
	for _, p := range paths {
		fi, err := os.Stat(p)
		if err != nil {
			return err
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("%s: cannot tell its owner", p)
		}
		mode := fi.Mode()
		switch {
		case int(st.Uid) != 0 && int(st.Uid) != uid:
			return fmt.Errorf("%s is owned by uid %d, who could replace %s in it: use a path outside %s", p, st.Uid, dir, p)
		case mode&fs.ModeSticky != 0:
		case mode&0o002 != 0, mode&0o020 != 0 && int(st.Gid) != gid:
			return fmt.Errorf("%s can be written by other users (mode %04o), who could replace %s in it: chmod go-w %s, or use a path outside it",
				p, mode.Perm(), dir, p)
		case mode&0o020 != 0:
			acl, err := hasACL(p)
			if err != nil {
				return fmt.Errorf("%s: cannot read its ACL: %w", p, err)
			}
			if acl {
				return fmt.Errorf("%s is group-writable and has an ACL, which may let other users replace %s in it: chmod g-w %s, or use a path outside it",
					p, dir, p)
			}
		}
	}
	return nil
}

// resolve returns path (absolute and clean) with its symlinks resolved,
// as filepath.EvalSymlinks does, but one element at a time, so that it
// sees every symlink on the way, in the path or in a link's target. One
// owned by neither root nor uid is refused: its owner could point it
// elsewhere later, even in a sticky directory. It also returns the
// directories that hold the symlinks and those that a ".." in a link's
// target leaves (whoever could replace one could move where the ".."
// leads), for checkParents.
func resolve(path string, uid int) (string, []string, error) {
	var dirs []string
	done, todo := "/", path
	for links := 0; ; {
		todo = strings.TrimLeft(todo, "/")
		if todo == "" {
			return done, dirs, nil
		}
		var elem string
		elem, todo, _ = strings.Cut(todo, "/")
		switch elem {
		case ".":
			continue
		case "..":
			dirs = append(dirs, done)
			done = filepath.Dir(done)
			continue
		}
		p := filepath.Join(done, elem)
		fi, err := os.Lstat(p)
		if err != nil {
			return "", nil, err
		}
		if fi.Mode()&fs.ModeSymlink == 0 {
			done = p
			continue
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			return "", nil, fmt.Errorf("%s: cannot tell its owner", p)
		}
		if int(st.Uid) != 0 && int(st.Uid) != uid {
			return "", nil, fmt.Errorf("%s is a symlink owned by uid %d, who could point it elsewhere: use a path that does not go through it", p, st.Uid)
		}
		if links++; links > 255 {
			return "", nil, fmt.Errorf("%s: too many levels of symbolic links", path)
		}
		target, err := os.Readlink(p)
		if err != nil {
			return "", nil, err
		}
		dirs = append(dirs, done)
		if filepath.IsAbs(target) {
			done = "/"
		}
		todo = target + "/" + todo
	}
}

// holds reports whether dir is path or one of its parents, comparing by
// identity: dir comes from resolve, with every symlink resolved, while path
// may go through one (macOS's /var is a link to /private/var).
func holds(dir, path string) bool {
	want, err := os.Stat(dir)
	if err != nil {
		return false
	}
	for p := path; ; p = filepath.Dir(p) {
		if fi, err := os.Stat(p); err == nil && os.SameFile(fi, want) {
			return true
		}
		if p == filepath.Dir(p) {
			return false
		}
	}
}

// parents lists the directories above dir, nearest first: up to and
// including the home directory when dir is in it, else up to the root.
func parents(dir string, homes []string) []string {
	var out []string
	for p := filepath.Dir(dir); ; p = filepath.Dir(p) {
		out = append(out, p)
		if slices.Contains(homes, p) || p == filepath.Dir(p) {
			return out
		}
	}
}
