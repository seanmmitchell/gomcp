//go:build !linux

package tools

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
)

// openPseudo: only Linux has pseudo file systems (see pseudoPath).
func (privateState) openPseudo(path string, _ fs.FileInfo) (*os.File, fs.FileInfo, error) {
	return nil, nil, fmt.Errorf("%s: %w", path, errors.ErrUnsupported)
}

// rootDir is a walkDir where the syscall package has no openat: an
// os.Root, which opens a directory in it without following a link out of
// it, and the directory itself, open for reading.
type rootDir struct {
	root *os.Root
	f    *os.File
}

func openWalkDir(path string) (walkDir, error) {
	r, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	return newRootDir(r)
}

func newRootDir(r *os.Root) (walkDir, error) {
	f, err := r.Open(".")
	if err != nil {
		r.Close()
		return nil, err
	}
	return rootDir{r, f}, nil
}

func (d rootDir) file() *os.File { return d.f }

// rootOpenFile is os.Root's OpenFile (a variable for tests: see
// rootOpenRoot).
var rootOpenFile = (*os.Root).OpenFile

func (d rootDir) open(name, path string) (walkDir, error) {
	r, err := rootOpenRoot(d.root, name)
	if err != nil && filterReparse(err, path) {
		r, err = os.OpenRoot(path) // the walk checks it (checkOpenIn)
	}
	if err != nil {
		return nil, err
	}
	return newRootDir(r)
}

func (d rootDir) openFile(name, path string) (*os.File, error) {
	// openNonblock: a named pipe that took the file's place does not block.
	f, err := rootOpenFile(d.root, name, os.O_RDONLY|openNonblock, 0)
	if err != nil && filterReparse(err, path) {
		f, err = os.OpenFile(path, os.O_RDONLY|openNonblock, 0) // checked by the caller
	}
	return f, err
}

func (d rootDir) Close() error {
	d.f.Close()
	return d.root.Close()
}
