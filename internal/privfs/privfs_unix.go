//go:build unix

package privfs

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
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
// user's own (umask 002 with a group per user), else refused too. Like
// sshd's StrictModes, the walk stops at the home directory, so the system
// directories above it (on Android, say) do not matter. Both the path as
// given and the one its symlinks resolve to are walked.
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
	paths := parents(abs, homes)
	if r, err := filepath.EvalSymlinks(abs); err == nil && r != abs {
		paths = append(paths, parents(r, homes)...)
	}
	uid, gid := os.Geteuid(), os.Getegid()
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
		}
	}
	return nil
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
