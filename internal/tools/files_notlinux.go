//go:build !linux

package tools

import (
	"io/fs"
	"os"
)

// Pseudo file systems and fs.protected_symlinks are Linux's (see
// files_linux.go): elsewhere every file is written alike, and the kernel
// follows any symlink this user may.

func pseudoPath(string) bool { return false }

func isPseudo(*os.File) bool { return false }

func mayFollow(string, fs.FileInfo) error { return nil }
