package tools

import (
	"bytes"
	"os"
	"syscall"
	"unsafe"
)

// openedPath returns the path of the open file f as the kernel has it
// (fcntl F_GETPATH), whatever name opened it.
func openedPath(f *os.File) (string, bool) {
	c, err := f.SyscallConn()
	if err != nil {
		return "", false
	}
	buf := make([]byte, 1024) // MAXPATHLEN
	var errno syscall.Errno
	if err := c.Control(func(fd uintptr) {
		_, _, errno = syscall.Syscall(syscall.SYS_FCNTL, fd, syscall.F_GETPATH, uintptr(unsafe.Pointer(&buf[0])))
	}); err != nil || errno != 0 {
		return "", false
	}
	n := bytes.IndexByte(buf, 0)
	if n <= 0 {
		return "", false
	}
	return string(buf[:n]), true
}
