//go:build darwin || freebsd

package tools

import (
	"errors"
	"os"
	"strings"
	"syscall"
)

// isFuse reports whether the open file f, or path if f is nil, is on a
// FUSE file system (fusefs on FreeBSD, macFUSE on macOS).
func isFuse(path string, f *os.File) bool {
	var s syscall.Statfs_t
	err := errors.ErrUnsupported
	if f == nil {
		err = syscall.Statfs(path, &s)
	} else if c, cerr := f.SyscallConn(); cerr == nil {
		if cerr := c.Control(func(fd uintptr) { err = syscall.Fstatfs(int(fd), &s) }); cerr != nil {
			return false
		}
	}
	if err != nil {
		return false
	}
	var name []byte
	for _, c := range s.Fstypename {
		if c == 0 {
			break
		}
		name = append(name, byte(c))
	}
	for _, p := range []string{"fuse", "macfuse", "osxfuse"} {
		if strings.HasPrefix(string(name), p) {
			return true
		}
	}
	return false
}
