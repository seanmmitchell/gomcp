//go:build !linux && !darwin && !freebsd

package tools

import "os"

// isFuse: FUSE is told apart on Linux, macOS and FreeBSD only.
func isFuse(string, *os.File) bool { return false }
