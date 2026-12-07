package tools

import (
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"syscall"
)

// openedPath returns the path of the open file f as the kernel has it
// (/proc/self/fd/N), whatever name opened it. It fails without /proc.
func openedPath(f *os.File) (string, bool) {
	c, err := f.SyscallConn()
	if err != nil {
		return "", false
	}
	var path string
	var rerr error
	if err := c.Control(func(fd uintptr) {
		path, rerr = os.Readlink("/proc/self/fd/" + strconv.FormatUint(uint64(fd), 10))
	}); err != nil || rerr != nil {
		return "", false
	}
	return path, true
}

// oPath is O_PATH, the same on every Linux architecture, which the syscall
// package does not have on all of them.
const oPath = 0x200000

// openPseudo is writePseudo's open with private state. O_TRUNC acts as the
// file opens, so the file path leads to is checked first, through an
// O_PATH descriptor, which does not open it, and then that descriptor is
// opened (/proc/self/fd/N): path itself could lead elsewhere by then.
// (fs.protected_regular does not apply to that open, but only mqueue,
// whose files take no write, has sticky directories.)
func (p privateState) openPseudo(path string, was fs.FileInfo) (*os.File, fs.FileInfo, error) {
	o, err := os.OpenFile(path, oPath, 0)
	if err != nil {
		return nil, nil, pathErr(err)
	}
	defer o.Close()
	st, err := o.Stat()
	switch {
	case err != nil:
		return nil, nil, pathErr(err)
	case !isPseudo(o) || !os.SameFile(was, st):
		return nil, nil, movedErr(path)
	}
	if err := p.checkOpen(o); err != nil {
		return nil, nil, err
	}
	f, st, err := openRegular("/proc/self/fd/"+strconv.Itoa(int(o.Fd())), os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("write %s: %w", path, err)
	}
	return f, st, nil
}

// fdDir is a walkDir on Linux: a directory open for reading, whose
// directories and files are opened relative to it (openat), with
// O_NOFOLLOW: a walk follows no link, not even one that took the place of
// a directory or file after the walk listed it.
type fdDir struct{ *os.File }

func openWalkDir(path string) (walkDir, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	return fdDir{f}, nil
}

func (d fdDir) file() *os.File { return d.File }

func (d fdDir) open(name, path string) (walkDir, error) {
	f, err := d.openat(name, path, syscall.O_RDONLY|syscall.O_DIRECTORY)
	if err != nil {
		return nil, err
	}
	return fdDir{f}, nil
}

func (d fdDir) openFile(name, path string) (*os.File, error) {
	// O_NONBLOCK: a named pipe that took the file's place does not block.
	return d.openat(name, path, syscall.O_RDONLY|syscall.O_NONBLOCK)
}

// openat opens name in d with flag, O_NOFOLLOW and O_CLOEXEC.
func (d fdDir) openat(name, path string, flag int) (*os.File, error) {
	c, err := d.SyscallConn()
	if err != nil {
		return nil, err
	}
	fd, oerr := -1, error(nil)
	if err := c.Control(func(dir uintptr) {
		for {
			fd, oerr = syscall.Openat(int(dir), name, flag|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
			if oerr != syscall.EINTR {
				return
			}
		}
	}); err != nil {
		return nil, err
	}
	if oerr != nil {
		return nil, &fs.PathError{Op: "openat", Path: path, Err: oerr}
	}
	return os.NewFile(uintptr(fd), path), nil
}
