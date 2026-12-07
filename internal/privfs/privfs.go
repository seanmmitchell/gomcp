// Package privfs creates and opens the directories and files that must be
// private to the user gomcp runs as: the data directory, its jobs
// directory and the SQLite audit database. Another local user who made
// them first (in a shared directory such as /tmp), or who can write them,
// could read the audit log and job output, forge records, plant job state
// or redirect gomcp's writes through symlinks.
//
// On Unix a private directory is a real directory (not a symlink) owned by
// the effective user that group and others cannot write, under directories
// no other user can change (see checkParents); a private file is a regular
// file owned by the effective user with no group or other permissions.
// Elsewhere only the symlink and type checks apply.
package privfs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// MkdirAll creates dir (mode 0700) and any missing parents, then checks
// that dir is private.
func MkdirAll(dir string) error {
	dir = filepath.Clean(dir) // a trailing slash would make Lstat follow a symlink
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return CheckDir(dir)
}

// CheckDir checks that dir is a private directory whose parents no other
// user can change.
func CheckDir(dir string) error {
	dir = filepath.Clean(dir)
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("%s is a symlink: use the real directory", dir)
	case !fi.IsDir():
		return fmt.Errorf("%s is not a directory", dir)
	}
	if err := checkPrivate(dir, fi, 0o022, "chmod go-w"); err != nil {
		return err
	}
	return checkParents(dir)
}

// OpenFile opens the private file at path for reading and writing,
// creating it with mode 0600 if it does not exist. A symlink, another
// kind of file, or (on Unix) a file of another user or one others can
// read or write is refused.
func OpenFile(path string) (*os.File, error) {
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s is a symlink: use the real file", path)
	}
	// O_NOFOLLOW (Unix) refuses a symlink put there after the Lstat.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|oNoFollow, 0o600)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err == nil {
		err = checkFile(path, fi)
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// CheckFile checks that the file at path, if there is one, is private.
func CheckFile(path string) error {
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return checkFile(path, fi)
}

func checkFile(path string, fi fs.FileInfo) error {
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("%s is a symlink: use the real file", path)
	case !fi.Mode().IsRegular():
		return fmt.Errorf("%s is not a regular file", path)
	}
	return checkPrivate(path, fi, 0o077, "chmod 600")
}
