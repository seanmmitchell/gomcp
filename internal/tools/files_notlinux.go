//go:build !linux

package tools

import (
	"context"
	"fmt"
	"io/fs"
	"os"
)

// Pseudo file systems and fs.protected_symlinks are Linux's (see
// files_linux.go): elsewhere every file is written alike, and the kernel
// follows any symlink this user may.

func pseudoPath(string) bool { return false }

func isPseudo(*os.File) bool { return false }

func mayFollow(string, fs.FileInfo) error { return nil }

// mayTrunc reports whether truncWrite may write the file path leads to
// with O_TRUNC: whether it is on FUSE, and there is no private state.
// Without O_PATH the file is checked after the open, which O_TRUNC acts
// in, and that could empty a file of private state.
func mayTrunc(path string, private privateState) bool {
	return len(private) == 0 && onFuse(path, nil)
}

// openTrunc opens the file was that path leads to with O_WRONLY|O_TRUNC,
// for truncWrite, if mayTrunc, after giving it a requested mode by path
// (truncMode).
func openTrunc(ctx context.Context, path string, was fs.FileInfo, opts writeOpts) (*os.File, error) {
	if !mayTrunc(path, opts.private) {
		return nil, errNoTrunc
	}
	st, err := os.Stat(path)
	switch {
	case err != nil:
		return nil, pathErr(err)
	case !os.SameFile(was, st):
		return nil, movedErr(path)
	}
	if err := truncMode(path, path, st, opts); err != nil {
		return nil, err
	}
	f, st, err := openRegularCtx(ctx, path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return nil, err
	}
	if !os.SameFile(was, st) || !onFuse(path, f) {
		f.Close()
		return nil, fmt.Errorf("%s was replaced during the write, so nothing was written, but the file it leads to now was opened with O_TRUNC: it may have been emptied", path)
	}
	return f, nil
}
